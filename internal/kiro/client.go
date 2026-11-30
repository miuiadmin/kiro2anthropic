package kiro

import (
	"bytes"
	"context"
	"encoding/json"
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
)

type Client struct {
	authMgr    *auth.Manager
	streamHTTP *http.Client
	restHTTP   *http.Client

	modelsMu      sync.Mutex
	cachedModels  []ModelCatalogItem
	modelsFetched time.Time
}

func NewClient(authMgr *auth.Manager) *Client {
	return &Client{
		authMgr:    authMgr,
		streamHTTP: &http.Client{Timeout: 10 * time.Minute},
		restHTTP:   &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) ListModels(ctx context.Context, force bool) ([]ModelCatalogItem, error) {
	c.modelsMu.Lock()
	if !force && len(c.cachedModels) > 0 && time.Since(c.modelsFetched) < modelsCacheTTL {
		out := append([]ModelCatalogItem(nil), c.cachedModels...)
		c.modelsMu.Unlock()
		return out, nil
	}
	c.modelsMu.Unlock()

	var models []ModelCatalogItem
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		var cred auth.Credential
		var err error
		if attempt == 0 {
			cred, err = c.authMgr.Get(ctx)
		} else {
			cred, err = c.authMgr.ForceRefresh(ctx)
		}
		if err != nil {
			return nil, err
		}
		region := cred.Region
		if region == "" {
			region = "us-east-1"
		}
		endpoint := fmt.Sprintf("https://q.%s.amazonaws.com/ListAvailableModels?origin=AI_EDITOR&maxResults=50", region)
		if cred.ProfileARN != "" {
			endpoint += "&profileArn=" + url.QueryEscape(cred.ProfileARN)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		auth.ApplyRuntimeHeaders(req, cred, false)
		req.Header.Set("amz-sdk-invocation-id", uuid.NewString())

		resp, err := c.restHTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			lastErr = fmt.Errorf("upstream 401")
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("ListAvailableModels HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var parsed struct {
			Models []ModelCatalogItem `json:"models"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}
		models = parsed.Models
		lastErr = nil
		break
	}
	if lastErr != nil {
		return nil, lastErr
	}

	c.modelsMu.Lock()
	c.cachedModels = models
	c.modelsFetched = time.Now()
	c.modelsMu.Unlock()
	return append([]ModelCatalogItem(nil), models...), nil
}

// OpenStream opens a streaming generateAssistantResponse connection to Kiro.
// On HTTP 401, it automatically refreshes credentials once and retries.
func (c *Client) OpenStream(ctx context.Context, upReq UpstreamRequest) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		var cred auth.Credential
		var err error
		if attempt == 0 {
			cred, err = c.authMgr.Get(ctx)
		} else {
			cred, err = c.authMgr.ForceRefresh(ctx)
		}
		if err != nil {
			return nil, err
		}
		bodyCopy := upReq
		bodyCopy.ProfileARN = cred.ProfileARN

		payload, err := json.Marshal(bodyCopy)
		if err != nil {
			return nil, err
		}
		region := cred.Region
		if region == "" {
			region = "us-east-1"
		}
		endpoint := fmt.Sprintf("https://q.%s.amazonaws.com/generateAssistantResponse", region)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("amz-sdk-invocation-id", uuid.NewString())
		req.Header.Set("amz-sdk-request", "attempt=1; max=3")
		auth.ApplyRuntimeHeaders(req, cred, true)

		resp, err := c.streamHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyRead))
			resp.Body.Close()
			lastErr = fmt.Errorf("upstream 401")
			continue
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
	return nil, lastErr
}

type UpstreamError struct {
	StatusCode int
	Body       string
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("kiro upstream HTTP %d: %s", e.StatusCode, e.Body)
}
