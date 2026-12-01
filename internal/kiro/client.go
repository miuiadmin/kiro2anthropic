package kiro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"kiro-anthropic-proxy/internal/auth"
)

const (
	modelsCacheTTL   = 10 * time.Minute
	maxErrorBodyRead = 64 << 10

	// maxUpstreamAttempts bounds every upstream call, including the single
	// forced-refresh retry after a 401 and the single retryable-error retry.
	maxUpstreamAttempts = 3
	retryBackoff        = 300 * time.Millisecond
	circuitFailures     = 5
	circuitOpenFor      = 30 * time.Second
)

// CredentialSource supplies the Kiro credential used for upstream requests.
type CredentialSource = auth.CredentialSource

// Options configures the Kiro upstream client. Every field is optional: the
// zero value keeps the production endpoints and credential manager behaviour,
// while Source/HTTPClient/UpstreamBaseURL let tests inject fakes and an httptest
// base URL.
type Options struct {
	// Source supplies credentials; NewClient passes the auth manager here.
	Source CredentialSource
	// HTTPClient overrides the client used for both streaming and REST calls.
	HTTPClient *http.Client
	// UpstreamBaseURL replaces the scheme://host part of the real Kiro data
	// plane endpoint (https://q.<region>.amazonaws.com), keeping the path and
	// query. It is intended for httptest servers.
	UpstreamBaseURL string
}

// Client talks to the Kiro CodeWhisperer upstream. Failed calls are retried
// once when nothing has been written to the client yet, and per-model circuit
// breakers stop hammering a persistently failing model.
type Client struct {
	authMgr    *auth.Manager
	source     CredentialSource
	streamHTTP *http.Client
	restHTTP   *http.Client
	breaker    *circuitBreaker

	upstreamBaseURL string

	modelsMu      sync.Mutex
	cachedModels  []ModelCatalogItem
	modelsFetched time.Time
}

// NewClient builds a Kiro upstream client bound to the given credential manager.
func NewClient(authMgr *auth.Manager) *Client {
	return NewClientWithOptions(Options{Source: authMgr})
}

// NewClientWithOptions builds a Kiro upstream client from explicit options.
// When no credential source or HTTP client is given, the production defaults are
// used so the zero value stays usable.
func NewClientWithOptions(opts Options) *Client {
	source := opts.Source
	var mgr *auth.Manager
	if manager, ok := source.(*auth.Manager); ok {
		mgr = manager
	}
	client := &Client{
		authMgr:         mgr,
		source:          source,
		breaker:         newCircuitBreaker(),
		upstreamBaseURL: strings.TrimSpace(opts.UpstreamBaseURL),
	}
	if opts.HTTPClient != nil {
		client.streamHTTP = opts.HTTPClient
		client.restHTTP = opts.HTTPClient
		return client
	}
	client.streamHTTP = &http.Client{Timeout: 10 * time.Minute}
	client.restHTTP = &http.Client{Timeout: 30 * time.Second}
	return client
}

// credentialSource returns the configured credential source, falling back to the
// auth manager for clients built through the legacy NewClient field.
func (c *Client) credentialSource() (CredentialSource, error) {
	if c.source != nil {
		return c.source, nil
	}
	if c.authMgr != nil {
		return c.authMgr, nil
	}
	return nil, errors.New("kiro client has no credential source")
}

// upstreamURL builds a Kiro data-plane endpoint. An injected base URL replaces
// the scheme://host part of the production endpoint, preserving the path and
// query so tests only swap the network destination.
func (c *Client) upstreamURL(region, pathAndQuery string) string {
	if override := c.upstreamBaseURL; override != "" {
		if parsed, err := url.Parse(override); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			return parsed.Scheme + "://" + parsed.Host + pathAndQuery
		}
	}
	return fmt.Sprintf("https://q.%s.amazonaws.com%s", region, pathAndQuery)
}

// ListModels returns the Kiro model catalog, cached for a short period.
func (c *Client) ListModels(ctx context.Context, force bool) ([]ModelCatalogItem, error) {
	c.modelsMu.Lock()
	if !force && len(c.cachedModels) > 0 && time.Since(c.modelsFetched) < modelsCacheTTL {
		out := append([]ModelCatalogItem(nil), c.cachedModels...)
		c.modelsMu.Unlock()
		return out, nil
	}
	c.modelsMu.Unlock()

	resp, err := c.sendWithRetry(ctx, "", c.restHTTP, func(cred auth.Credential, attempt int) (*http.Request, error) {
		pathAndQuery := "/ListAvailableModels?origin=AI_EDITOR&maxResults=50"
		if arn := cred.EffectiveProfileARN(); arn != "" {
			pathAndQuery += "&profileArn=" + url.QueryEscape(arn)
		}
		endpoint := c.upstreamURL(cred.DataRegion(), pathAndQuery)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		auth.ApplyRuntimeHeaders(req, cred, false)
		req.Header.Set("amz-sdk-invocation-id", uuid.NewString())
		req.Header.Set("amz-sdk-request", fmt.Sprintf("attempt=%d; max=%d", attempt, maxUpstreamAttempts))
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ListAvailableModels HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Models []ModelCatalogItem `json:"models"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	models := parsed.Models

	c.modelsMu.Lock()
	c.cachedModels = models
	c.modelsFetched = time.Now()
	c.modelsMu.Unlock()
	return append([]ModelCatalogItem(nil), models...), nil
}

// OpenStream opens a streaming generateAssistantResponse connection to Kiro.
// On HTTP 401, it automatically refreshes credentials once and retries;
// connection errors, HTTP 5xx and 429 are retried once with a short backoff.
// A model whose breaker is open fails fast with an UpstreamError{503} before
// any upstream request is made.
func (c *Client) OpenStream(ctx context.Context, upReq UpstreamRequest) (*http.Response, error) {
	model := strings.TrimSpace(upReq.ConversationState.CurrentMessage.UserInputMessage.ModelID)
	if model == "" {
		model = "unknown"
	}
	if c.breaker != nil && c.breaker.isOpen(model, time.Now()) {
		return nil, &UpstreamError{
			StatusCode: http.StatusServiceUnavailable,
			Body:       fmt.Sprintf("circuit open for model %s; upstream retry suppressed for %s", model, circuitOpenFor),
		}
	}

	resp, err := c.sendWithRetry(ctx, model, c.streamHTTP, func(cred auth.Credential, attempt int) (*http.Request, error) {
		bodyCopy := upReq
		bodyCopy.ProfileARN = cred.EffectiveProfileARN()

		payload, err := json.Marshal(bodyCopy)
		if err != nil {
			return nil, err
		}
		endpoint := c.upstreamURL(cred.DataRegion(), "/generateAssistantResponse")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("amz-sdk-invocation-id", uuid.NewString())
		req.Header.Set("amz-sdk-request", fmt.Sprintf("attempt=%d; max=%d", attempt, maxUpstreamAttempts))
		auth.ApplyRuntimeHeaders(req, cred, true)
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyRead))
		resp.Body.Close()
		return nil, &UpstreamError{
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(errBody)),
		}
	}
	return resp, nil
}

// sendWithRetry performs one upstream call with a bounded retry policy. Only
// failures that happen before a response body reaches the caller are retried:
// transport errors, HTTP 5xx and HTTP 429. Other 4xx responses are returned
// as-is so the caller can report them without retrying. A 401 consumes one
// attempt for a single forced credential refresh, and retryable failures are
// retried at most once, so a request never exceeds maxUpstreamAttempts tries.
// The empty model key disables circuit-breaker accounting (catalog calls).
func (c *Client) sendWithRetry(
	ctx context.Context,
	model string,
	httpClient *http.Client,
	build func(auth.Credential, int) (*http.Request, error),
) (*http.Response, error) {
	refreshed := false
	forceRefresh := false
	retried := false
	var lastErr error

	for attempt := 1; attempt <= maxUpstreamAttempts; attempt++ {
		source, err := c.credentialSource()
		if err != nil {
			return nil, err
		}
		var cred auth.Credential
		if forceRefresh {
			forceRefresh = false
			cred, err = source.ForceRefresh(ctx)
		} else {
			cred, err = source.Get(ctx)
		}
		if err != nil {
			return nil, err
		}

		req, err := build(cred, attempt)
		if err != nil {
			return nil, err
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			lastErr = err
			if retried || attempt == maxUpstreamAttempts {
				c.recordFailure(model)
				return nil, lastErr
			}
			retried = true
			if !sleepBeforeRetry(ctx) {
				return nil, ctx.Err()
			}
			continue
		}

		if resp.StatusCode == http.StatusUnauthorized && !refreshed && attempt < maxUpstreamAttempts {
			drainAndClose(resp.Body)
			refreshed = true
			forceRefresh = true
			lastErr = &UpstreamError{StatusCode: resp.StatusCode, Body: "unauthorized"}
			continue
		}

		if retryableStatus(resp.StatusCode) {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyRead))
			resp.Body.Close()
			lastErr = &UpstreamError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(errBody))}
			if retried || attempt == maxUpstreamAttempts {
				c.recordFailure(model)
				return nil, lastErr
			}
			retried = true
			if !sleepBeforeRetry(ctx) {
				return nil, ctx.Err()
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			c.recordSuccess(model)
		}
		return resp, nil
	}
	return nil, lastErr
}

// CircuitState reports the current per-model upstream circuit breaker state.
// It is safe for concurrent use and intended for status endpoints such as
// /statusz. Each model maps to failures/open/open_until/retry_in_seconds.
func (c *Client) CircuitState() map[string]any {
	if c.breaker == nil {
		return map[string]any{}
	}
	return c.breaker.snapshot(time.Now())
}

func (c *Client) recordFailure(model string) {
	if c.breaker != nil {
		c.breaker.recordFailure(model, time.Now())
	}
}

func (c *Client) recordSuccess(model string) {
	if c.breaker != nil {
		c.breaker.recordSuccess(model)
	}
}

func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || (code >= 500 && code <= 599)
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxErrorBodyRead))
	_ = body.Close()
}

// sleepBeforeRetry waits for the retry backoff, returning false when the
// request context is done first.
func sleepBeforeRetry(ctx context.Context) bool {
	timer := time.NewTimer(retryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// UpstreamError describes a non-2xx response from the Kiro upstream.
type UpstreamError struct {
	StatusCode int
	Body       string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("kiro upstream HTTP %d: %s", e.StatusCode, e.Body)
}

// circuitBreaker tracks consecutive retryable failures per model. The empty
// model key is ignored so catalog calls never affect breaker state.
type circuitBreaker struct {
	mu        sync.Mutex
	states    map[string]*circuitState
	threshold int
	openFor   time.Duration
}

type circuitState struct {
	failures  int
	openUntil time.Time
}

func newCircuitBreaker() *circuitBreaker {
	return &circuitBreaker{
		states:    make(map[string]*circuitState),
		threshold: circuitFailures,
		openFor:   circuitOpenFor,
	}
}

func (b *circuitBreaker) isOpen(model string, now time.Time) bool {
	if model == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.states[model]
	if st == nil || st.openUntil.IsZero() {
		return false
	}
	return now.Before(st.openUntil)
}

func (b *circuitBreaker) recordFailure(model string, now time.Time) {
	if model == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.states[model]
	if st == nil {
		st = &circuitState{}
		b.states[model] = st
	}
	st.failures++
	if st.failures >= b.threshold {
		st.openUntil = now.Add(b.openFor)
	}
}

func (b *circuitBreaker) recordSuccess(model string) {
	if model == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.states, model)
}

func (b *circuitBreaker) snapshot(now time.Time) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]any, len(b.states))
	for model, st := range b.states {
		open := now.Before(st.openUntil)
		item := map[string]any{
			"failures": st.failures,
			"open":     open,
		}
		if !st.openUntil.IsZero() {
			item["open_until"] = st.openUntil.UTC().Format(time.RFC3339)
		}
		if open {
			remaining := st.openUntil.Sub(now)
			item["retry_in_seconds"] = int((remaining + time.Second - 1) / time.Second)
		}
		out[model] = item
	}
	return out
}
