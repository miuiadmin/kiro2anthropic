package kiro_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"kiro-anthropic-proxy/internal/auth"
	"kiro-anthropic-proxy/internal/kiro"
)

// testModel is a stable Claude ID so every case exercises the same
// circuit-breaker key.
const testModel = "claude-sonnet-4.6"

// TestMain keeps this test binary offline. The production credential header
// helper starts a background Kiro IDE version metadata refresh through
// http.DefaultTransport the first time it is used, and tests must never reach
// the public network. Loopback stays available so httptest servers work.
func TestMain(m *testing.M) {
	base := http.DefaultTransport
	http.DefaultTransport = offlineTransport{loopback: base}
	os.Exit(m.Run())
}

type offlineTransport struct {
	loopback http.RoundTripper
}

func (t offlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return t.loopback.RoundTrip(req)
	default:
		return nil, fmt.Errorf("test binary is offline: blocked request to %s", req.URL.Host)
	}
}

// fakeSource is an in-memory auth.CredentialSource that counts refreshes and
// lets a test stage the credential ForceRefresh should publish.
type fakeSource struct {
	mu         sync.Mutex
	current    auth.Credential
	refreshed  auth.Credential
	getCalls   int
	forceCalls int
}

func newFakeSource(initial, refreshed auth.Credential) *fakeSource {
	return &fakeSource{current: initial, refreshed: refreshed}
}

func (f *fakeSource) Get(context.Context) (auth.Credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	return f.current, nil
}

func (f *fakeSource) ForceRefresh(context.Context) (auth.Credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forceCalls++
	f.current = f.refreshed
	return f.refreshed, nil
}

func (f *fakeSource) calls() (get, force int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getCalls, f.forceCalls
}

func testCredential(token string) auth.Credential {
	return auth.Credential{
		AccessToken: token,
		Region:      "us-east-1",
		MachineID:   "test-machine",
	}
}

// recordedRequest is the observable shape of one upstream request.
type recordedRequest struct {
	method string
	path   string
	query  string
	host   string
	auth   string
}

type recorder struct {
	mu   sync.Mutex
	reqs []recordedRequest
}

func (r *recorder) record(req *http.Request) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, recordedRequest{
		method: req.Method,
		path:   req.URL.Path,
		query:  req.URL.RawQuery,
		host:   req.Host,
		auth:   req.Header.Get("Authorization"),
	})
	return len(r.reqs)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *recorder) requests() []recordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedRequest, len(r.reqs))
	copy(out, r.reqs)
	return out
}

// newScriptedUpstream serves the given statuses in order and then repeats the
// final one. The returning counter is incremented once per upstream hit.
func newScriptedUpstream(t *testing.T, statuses ...int) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := rec.record(req)
		status := http.StatusOK
		if len(statuses) > 0 {
			i := n - 1
			if i >= len(statuses) {
				i = len(statuses) - 1
			}
			status = statuses[i]
		}
		if status == http.StatusOK {
			_, _ = fmt.Fprint(w, `{"ok":true}`)
			return
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, http.StatusText(status))
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func newTestClient(t *testing.T, srv *httptest.Server, src auth.CredentialSource) *kiro.Client {
	t.Helper()
	return kiro.NewClientWithOptions(kiro.Options{
		Source:          src,
		HTTPClient:      srv.Client(),
		UpstreamBaseURL: srv.URL,
	})
}

func testStreamRequest(model string) kiro.UpstreamRequest {
	return kiro.UpstreamRequest{
		ConversationState: kiro.ConversationState{
			ChatTriggerType: "MANUAL",
			ConversationID:  "test-conversation",
			CurrentMessage: kiro.CurrentMessage{
				UserInputMessage: kiro.UserInputMessage{
					Content: "hello",
					ModelID: model,
					Origin:  "AI_EDITOR",
				},
			},
		},
	}
}

func wantUpstreamError(t *testing.T, err error, status int) *kiro.UpstreamError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a *kiro.UpstreamError with status %d, got nil", status)
	}
	var upErr *kiro.UpstreamError
	if !errors.As(err, &upErr) {
		t.Fatalf("error %v (%T) is not *kiro.UpstreamError", err, err)
	}
	if upErr.StatusCode != status {
		t.Fatalf("UpstreamError.StatusCode = %d, want %d", upErr.StatusCode, status)
	}
	return upErr
}

// TestOpenStreamRefreshesCredentialOnceOn401 covers the 401 contract: exactly
// one forced refresh, then a retry that already carries the new bearer token.
func TestOpenStreamRefreshesCredentialOnceOn401(t *testing.T) {
	srv, rec := newScriptedUpstream(t, http.StatusUnauthorized, http.StatusOK)
	src := newFakeSource(testCredential("old-token"), testCredential("new-token"))
	client := newTestClient(t, srv, src)

	resp, err := client.OpenStream(t.Context(), testStreamRequest(testModel))
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OpenStream status = %d, want 200", resp.StatusCode)
	}

	gets, forces := src.calls()
	if forces != 1 {
		t.Fatalf("ForceRefresh calls = %d, want 1", forces)
	}
	if gets != 1 {
		t.Fatalf("Get calls = %d, want 1 (the retry must use ForceRefresh)", gets)
	}
	if got := rec.count(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2", got)
	}

	reqs := rec.requests()
	if reqs[0].auth != "Bearer old-token" {
		t.Fatalf("first Authorization = %q, want %q", reqs[0].auth, "Bearer old-token")
	}
	if reqs[1].auth != "Bearer new-token" {
		t.Fatalf("retry Authorization = %q, want %q", reqs[1].auth, "Bearer new-token")
	}
}

// TestOpenStreamRetryPolicy covers the retryable/non-retryable status matrix:
// 5xx and 429 are retried exactly once, other 4xx are returned immediately.
func TestOpenStreamRetryPolicy(t *testing.T) {
	cases := []struct {
		name       string
		statuses   []int
		wantCalls  int
		wantErr    bool
		wantStatus int
	}{
		{
			name:       "retries 5xx once then succeeds",
			statuses:   []int{http.StatusInternalServerError, http.StatusOK},
			wantCalls:  2,
			wantStatus: http.StatusOK,
		},
		{
			name:       "retries 429 once then reports it",
			statuses:   []int{http.StatusTooManyRequests, http.StatusTooManyRequests},
			wantCalls:  2,
			wantErr:    true,
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name:       "does not retry 400",
			statuses:   []int{http.StatusBadRequest},
			wantCalls:  1,
			wantErr:    true,
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := newScriptedUpstream(t, tc.statuses...)
			src := newFakeSource(testCredential("token"), testCredential("token"))
			client := newTestClient(t, srv, src)

			resp, err := client.OpenStream(t.Context(), testStreamRequest(testModel))
			if resp != nil {
				defer resp.Body.Close()
			}

			if got := rec.count(); got != tc.wantCalls {
				t.Fatalf("upstream calls = %d, want %d", got, tc.wantCalls)
			}
			if _, forces := src.calls(); forces != 0 {
				t.Fatalf("ForceRefresh calls = %d, want 0", forces)
			}

			if tc.wantErr {
				wantUpstreamError(t, err, tc.wantStatus)
				return
			}
			if err != nil {
				t.Fatalf("OpenStream: %v", err)
			}
			if resp == nil || resp.StatusCode != tc.wantStatus {
				t.Fatalf("OpenStream response = %+v, want status %d", resp, tc.wantStatus)
			}
		})
	}
}

// TestOpenStreamCircuitBreakerOpensAfterThreshold covers the breaker contract:
// five consecutive failed streams stop all upstream traffic and fail fast with
// UpstreamError{503}, and the state is visible through CircuitState.
func TestOpenStreamCircuitBreakerOpensAfterThreshold(t *testing.T) {
	srv, rec := newScriptedUpstream(t, http.StatusInternalServerError)
	src := newFakeSource(testCredential("token"), testCredential("token"))
	client := newTestClient(t, srv, src)

	for i := 0; i < 5; i++ {
		resp, err := client.OpenStream(t.Context(), testStreamRequest(testModel))
		if err == nil {
			resp.Body.Close()
			t.Fatalf("call %d unexpectedly succeeded", i+1)
		}
		wantUpstreamError(t, err, http.StatusInternalServerError)
	}
	// Each failed OpenStream retries the 5xx once, so five failed calls make
	// ten upstream requests and record five consecutive failures.
	if got := rec.count(); got != 10 {
		t.Fatalf("upstream calls after five failures = %d, want 10", got)
	}

	before := rec.count()
	resp, err := client.OpenStream(t.Context(), testStreamRequest(testModel))
	if resp != nil {
		resp.Body.Close()
	}
	upErr := wantUpstreamError(t, err, http.StatusServiceUnavailable)
	if !strings.Contains(upErr.Error(), "circuit open") {
		t.Fatalf("error %q does not mention %q", upErr.Error(), "circuit open")
	}
	if got := rec.count(); got != before {
		t.Fatalf("upstream called while circuit open: calls %d -> %d", before, got)
	}

	entry, ok := client.CircuitState()[testModel].(map[string]any)
	if !ok {
		t.Fatalf("CircuitState() has no entry for model %q: %v", testModel, client.CircuitState())
	}
	if open, _ := entry["open"].(bool); !open {
		t.Fatalf("CircuitState()[%q].open = %v, want true", testModel, entry["open"])
	}
	if failures, _ := entry["failures"].(int); failures != 5 {
		t.Fatalf("CircuitState()[%q].failures = %v, want 5", testModel, entry["failures"])
	}
}

// TestCircuitBreakerSuccessResetsFailureCount verifies recovery without moving
// the clock: one success clears the accumulated failure count, so the next
// failure starts again at one instead of continuing toward the threshold.
func TestCircuitBreakerSuccessResetsFailureCount(t *testing.T) {
	var (
		mu     sync.Mutex
		status = http.StatusInternalServerError
	)
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rec.record(req)
		mu.Lock()
		code := status
		mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	setStatus := func(code int) {
		mu.Lock()
		status = code
		mu.Unlock()
	}

	src := newFakeSource(testCredential("token"), testCredential("token"))
	client := newTestClient(t, srv, src)

	if _, err := client.OpenStream(t.Context(), testStreamRequest(testModel)); err == nil {
		t.Fatal("expected the first stream to fail")
	}
	if got := circuitFailureCount(t, client, testModel); got != 1 {
		t.Fatalf("failures after one failed stream = %d, want 1", got)
	}

	setStatus(http.StatusOK)
	resp, err := client.OpenStream(t.Context(), testStreamRequest(testModel))
	if err != nil {
		t.Fatalf("recovery stream: %v", err)
	}
	resp.Body.Close()
	if got := circuitFailureCount(t, client, testModel); got != 0 {
		t.Fatalf("failures after a successful stream = %d, want 0", got)
	}

	setStatus(http.StatusInternalServerError)
	if _, err := client.OpenStream(t.Context(), testStreamRequest(testModel)); err == nil {
		t.Fatal("expected the post-recovery stream to fail")
	}
	if got := circuitFailureCount(t, client, testModel); got != 1 {
		t.Fatalf("failures after post-recovery failure = %d, want 1 (count must restart)", got)
	}
}

func circuitFailureCount(t *testing.T, client *kiro.Client, model string) int {
	t.Helper()
	entry, ok := client.CircuitState()[model].(map[string]any)
	if !ok {
		return 0
	}
	failures, _ := entry["failures"].(int)
	return failures
}

// TestListModelsParsesTokenLimits covers the catalog success path and its
// short-lived cache.
func TestListModelsParsesTokenLimits(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rec.record(req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":[{
			"modelId":"claude-sonnet-4.6",
			"modelName":"Claude Sonnet 4.6",
			"tokenLimits":{"maxInputTokens":1000000,"maxOutputTokens":64000}
		}]}`)
	}))
	t.Cleanup(srv.Close)

	src := newFakeSource(testCredential("catalog-token"), testCredential("catalog-token"))
	client := newTestClient(t, srv, src)

	models, err := client.ListModels(t.Context(), true)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("ListModels returned %d models, want 1", len(models))
	}
	model := models[0]
	if model.ModelID != testModel {
		t.Fatalf("ModelID = %q, want %q", model.ModelID, testModel)
	}
	if model.TokenLimits == nil {
		t.Fatalf("TokenLimits = nil, want parsed limits for %q", model.ModelID)
	}
	if model.TokenLimits.MaxInputTokens != 1_000_000 {
		t.Fatalf("MaxInputTokens = %d, want 1000000", model.TokenLimits.MaxInputTokens)
	}
	if model.TokenLimits.MaxOutputTokens != 64_000 {
		t.Fatalf("MaxOutputTokens = %d, want 64000", model.TokenLimits.MaxOutputTokens)
	}

	// The catalog is cached for a short period, so a non-forced call must not
	// reach the upstream again.
	if _, err := client.ListModels(t.Context(), false); err != nil {
		t.Fatalf("cached ListModels: %v", err)
	}
	if got := rec.count(); got != 1 {
		t.Fatalf("upstream calls after cached ListModels = %d, want 1", got)
	}
}

// TestUpstreamBaseURLRoutesRequestsToInjectedServer proves UpstreamBaseURL
// really redirects both the REST catalog call and the streaming call to the
// httptest server while preserving path and query.
func TestUpstreamBaseURLRoutesRequestsToInjectedServer(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rec.record(req)
		if req.URL.Path == "/ListAvailableModels" {
			_, _ = fmt.Fprint(w, `{"models":[]}`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	src := newFakeSource(testCredential("token"), testCredential("token"))
	client := newTestClient(t, srv, src)

	if _, err := client.ListModels(t.Context(), true); err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	resp, err := client.OpenStream(t.Context(), testStreamRequest(testModel))
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	resp.Body.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse httptest URL: %v", err)
	}

	reqs := rec.requests()
	if len(reqs) != 2 {
		t.Fatalf("upstream calls = %d, want 2", len(reqs))
	}
	for i, req := range reqs {
		if req.host != parsed.Host {
			t.Fatalf("request %d host = %q, want %q (UpstreamBaseURL ignored)", i, req.host, parsed.Host)
		}
		if req.auth != "Bearer token" {
			t.Fatalf("request %d Authorization = %q, want %q", i, req.auth, "Bearer token")
		}
	}
	if reqs[0].method != http.MethodGet || reqs[0].path != "/ListAvailableModels" {
		t.Fatalf("catalog request = %s %s, want GET /ListAvailableModels", reqs[0].method, reqs[0].path)
	}
	if !strings.Contains(reqs[0].query, "origin=AI_EDITOR") {
		t.Fatalf("catalog query = %q, want it to preserve origin=AI_EDITOR", reqs[0].query)
	}
	if reqs[1].method != http.MethodPost || reqs[1].path != "/generateAssistantResponse" {
		t.Fatalf("stream request = %s %s, want POST /generateAssistantResponse", reqs[1].method, reqs[1].path)
	}
}
