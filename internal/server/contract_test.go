package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"kiro-anthropic-proxy/internal/auth"
	"kiro-anthropic-proxy/internal/kiro"
	"kiro-anthropic-proxy/internal/server"
)

const (
	contractAPIKey = "kiro-local-dev"
	contractHost   = "127.0.0.1:18789"

	// contractMaxBodyBytes mirrors the server's unexported maxRequestBodyBytes.
	contractMaxBodyBytes = 32 << 20
)

const (
	contractTextRequest = `{"model":"claude-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	contractStreamBody  = `{"model":"claude-opus-5.5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
)

type contractFrame struct {
	eventType string
	payload   any
}

// contractUpstream is a minimal injectable upstream. It can replay encoded Kiro
// EventStream frames, fail with a canned error, or block until released while
// notifying the test through entered. No sleeps are involved.
type contractUpstream struct {
	mu      sync.Mutex
	frames  []contractFrame
	openErr error
	calls   int

	entered chan struct{}
	release chan struct{}
}

func (f *contractUpstream) ListModels(context.Context, bool) ([]kiro.ModelCatalogItem, error) {
	return []kiro.ModelCatalogItem{{ModelID: "claude-opus-5.5", ModelName: "Claude Opus 5.5"}}, nil
}

func (f *contractUpstream) OpenStream(ctx context.Context, _ kiro.UpstreamRequest) (*http.Response, error) {
	f.mu.Lock()
	f.calls++
	openErr := f.openErr
	frames := append([]contractFrame(nil), f.frames...)
	entered := f.entered
	release := f.release
	f.mu.Unlock()

	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if openErr != nil {
		return nil, openErr
	}

	var buf bytes.Buffer
	enc := eventstream.NewEncoder()
	for _, spec := range frames {
		payload, err := json.Marshal(spec.payload)
		if err != nil {
			return nil, err
		}
		msg := eventstream.Message{
			Headers: eventstream.Headers{
				{Name: ":message-type", Value: eventstream.StringValue("event")},
				{Name: ":event-type", Value: eventstream.StringValue(spec.eventType)},
				{Name: ":content-type", Value: eventstream.StringValue("application/json")},
			},
			Payload: payload,
		}
		if err := enc.Encode(&buf, msg); err != nil {
			return nil, err
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(buf.Bytes())),
		Header:     make(http.Header),
	}, nil
}

func (f *contractUpstream) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func contractTextFrames() []contractFrame {
	return []contractFrame{
		{eventType: "assistantResponseEvent", payload: map[string]string{"content": "hello"}},
		{eventType: "metadataEvent", payload: map[string]any{"stopReason": "end_turn"}},
	}
}

// newContractServer builds a Server whose auth manager only touches temp paths.
// The missing SQLite file is intentional: /health reports it as an auth failure
// and /v1/messages never needs to load credentials.
func newContractServer(t *testing.T, up *contractUpstream, maxConcurrency int, wait time.Duration) *server.Server {
	t.Helper()
	dir := t.TempDir()
	mgr := auth.NewManager(auth.Options{
		SQLitePath:             dir + "/missing.sqlite3",
		SSOCacheDir:            dir + "/sso-cache",
		TokenCache:             dir + "/token.json",
		DisableSQLiteWriteBack: true,
	})
	return server.NewWithUpstream(mgr, up, contractAPIKey, server.Options{
		Version:            "test",
		MaxConcurrency:     maxConcurrency,
		ModelsCached:       1,
		MaxConcurrencyWait: wait,
	})
}

func contractPostReader(srv *server.Server, body io.Reader, apiKey string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", body)
	// httptest defaults to example.com, which the proxy deliberately rejects.
	req.Host = contractHost
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func contractPost(srv *server.Server, body, apiKey string) *httptest.ResponseRecorder {
	return contractPostReader(srv, strings.NewReader(body), apiKey)
}

type contractErrorEvent struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// contractSSEData returns the last data line of the named SSE event. Event data
// is a single JSON line because json.Marshal escapes embedded newlines.
func contractSSEData(t *testing.T, body, event string) string {
	t.Helper()
	current := ""
	found := ""
	for _, line := range strings.Split(body, "\n") {
		switch {
		case strings.HasPrefix(line, "event: "):
			current = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: ") && current == event:
			found = strings.TrimPrefix(line, "data: ")
		}
	}
	if found == "" {
		t.Fatalf("stream has no data for event %q:\n%s", event, body)
	}
	return found
}

func decodeContractErrorEvent(t *testing.T, data string) contractErrorEvent {
	t.Helper()
	var payload contractErrorEvent
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		t.Fatalf("error event data is not valid JSON: %v (data %q)", err, data)
	}
	if payload.Type != "error" {
		t.Fatalf("error event type = %q, want %q", payload.Type, "error")
	}
	return payload
}

// TestContractStreamErrorEventIsValidJSON covers F2: an upstream error body
// containing raw control characters must still produce a well-formed JSON SSE
// error event with a readable message.
func TestContractStreamErrorEventIsValidJSON(t *testing.T) {
	up := &contractUpstream{openErr: &kiro.UpstreamError{
		StatusCode: http.StatusInternalServerError,
		Body:       "bad\x07body\x01end",
	}}
	srv := newContractServer(t, up, 4, 0)

	rec := contractPost(srv, contractStreamBody, contractAPIKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for an already-started stream: %s", rec.Code, rec.Body.String())
	}

	data := contractSSEData(t, rec.Body.String(), "error")
	payload := decodeContractErrorEvent(t, data)
	if payload.Error.Type != "api_error" {
		t.Fatalf("error.type = %q, want api_error", payload.Error.Type)
	}
	if payload.Error.Message == "" {
		t.Fatal("error.message is empty")
	}
	for _, want := range []string{"bad", "body", "end"} {
		if !strings.Contains(payload.Error.Message, want) {
			t.Fatalf("error.message lost %q: %q", want, payload.Error.Message)
		}
	}
}

// TestContractUpstreamErrorTypeMapping covers F3: streaming upstream statuses
// must map to Anthropic error types instead of always reporting api_error.
func TestContractUpstreamErrorTypeMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   string
	}{
		{name: "429 rate limited", status: http.StatusTooManyRequests, want: "rate_limit_error"},
		{name: "401 unauthorized", status: http.StatusUnauthorized, want: "authentication_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &contractUpstream{openErr: &kiro.UpstreamError{
				StatusCode: tc.status,
				Body:       "upstream rejected",
			}}
			srv := newContractServer(t, up, 4, 0)

			rec := contractPost(srv, contractStreamBody, contractAPIKey)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 for an already-started stream: %s", rec.Code, rec.Body.String())
			}

			data := contractSSEData(t, rec.Body.String(), "error")
			payload := decodeContractErrorEvent(t, data)
			if payload.Error.Type != tc.want {
				t.Fatalf("error.type = %q, want %q", payload.Error.Type, tc.want)
			}
		})
	}
}

// TestContractModelTooLongIsRejectedAndRedacted covers F24: an oversized model
// identifier is rejected with the documented 256-byte bound and never becomes a
// metrics label.
func TestContractModelTooLongIsRejectedAndRedacted(t *testing.T) {
	up := &contractUpstream{frames: contractTextFrames()}
	srv := newContractServer(t, up, 4, 0)

	longModel := strings.Repeat("m", 400)
	body := fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, longModel)
	rec := contractPost(srv, body, contractAPIKey)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	var errBody contractErrorEvent
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode 400 body: %v (%s)", err, rec.Body.String())
	}
	if !strings.Contains(errBody.Error.Message, "256") {
		t.Fatalf("error.message should mention the 256-byte bound: %q", errBody.Error.Message)
	}

	metricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metricsReq.Host = contractHost
	metricsReq.Header.Set("x-api-key", contractAPIKey)
	metricsRec := httptest.NewRecorder()
	srv.ServeHTTP(metricsRec, metricsReq)
	if metricsRec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200: %s", metricsRec.Code, metricsRec.Body.String())
	}
	metricsBody := metricsRec.Body.String()
	if !strings.Contains(metricsBody, "kiro_proxy_requests_total") {
		t.Fatalf("/metrics is missing kiro_proxy_requests_total: %s", metricsBody)
	}
	if strings.Contains(metricsBody, longModel) {
		t.Fatalf("/metrics leaked the oversized model label: %s", metricsBody)
	}
}

// TestContractHostContentTypeAndOrigin covers F27: loopback Host enforcement,
// JSON Content-Type enforcement and the Origin gate used when no API key is set.
func TestContractHostContentTypeAndOrigin(t *testing.T) {
	t.Run("non-loopback host is rejected", func(t *testing.T) {
		srv := newContractServer(t, &contractUpstream{frames: contractTextFrames()}, 4, 0)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(contractTextRequest))
		req.Host = "evil.com"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", contractAPIKey)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("post without content type is rejected", func(t *testing.T) {
		srv := newContractServer(t, &contractUpstream{frames: contractTextFrames()}, 4, 0)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(contractTextRequest))
		req.Host = contractHost
		req.Header.Set("x-api-key", contractAPIKey)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("cross-origin without api key is rejected", func(t *testing.T) {
		dir := t.TempDir()
		mgr := auth.NewManager(auth.Options{
			SQLitePath:  dir + "/missing.sqlite3",
			SSOCacheDir: dir + "/sso-cache",
			TokenCache:  dir + "/token.json",
		})
		srv := server.NewWithUpstream(mgr, &contractUpstream{frames: contractTextFrames()}, "", server.Options{
			Version:        "test",
			MaxConcurrency: 4,
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(contractTextRequest))
		req.Host = contractHost
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %s)", rec.Code, rec.Body.String())
		}
	})

	t.Run("loopback host passes", func(t *testing.T) {
		srv := newContractServer(t, &contractUpstream{frames: contractTextFrames()}, 4, 0)
		rec := contractPost(srv, contractTextRequest, contractAPIKey)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
		}
	})
}

// contractRepeatReader yields the same byte forever so an oversized request can
// be streamed without allocating the whole body up front.
type contractRepeatReader struct{ b byte }

func (r contractRepeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	return len(p), nil
}

// TestContractRequestBodyLimit covers F50: a body over the 32 MiB limit is
// rejected with 413 and a message naming the limit.
func TestContractRequestBodyLimit(t *testing.T) {
	srv := newContractServer(t, &contractUpstream{frames: contractTextFrames()}, 4, 0)

	body := io.LimitReader(contractRepeatReader{b: 'a'}, int64(contractMaxBodyBytes)+1)
	rec := contractPostReader(srv, body, contractAPIKey)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var errBody contractErrorEvent
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode 413 body: %v", err)
	}
	if !strings.Contains(errBody.Error.Message, strconv.Itoa(contractMaxBodyBytes)) {
		t.Fatalf("error.message should name the %d-byte limit: %q", contractMaxBodyBytes, errBody.Error.Message)
	}
}

// TestContractHealthAndStatusz covers F52: /health surfaces an unusable auth
// store as 503, and /statusz tolerates a nil auth manager.
func TestContractHealthAndStatusz(t *testing.T) {
	t.Run("health reports missing auth store", func(t *testing.T) {
		srv := newContractServer(t, &contractUpstream{frames: contractTextFrames()}, 4, 0)
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Host = contractHost
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
		}
		var payload struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode /health body: %v", err)
		}
		if payload.OK {
			t.Fatalf("/health ok = true with a missing auth store: %s", rec.Body.String())
		}
	})

	t.Run("statusz tolerates nil auth manager", func(t *testing.T) {
		srv := server.NewWithUpstream(nil, &contractUpstream{frames: contractTextFrames()}, "", server.Options{
			Version:        "test",
			MaxConcurrency: 4,
		})
		req := httptest.NewRequest(http.MethodGet, "/statusz", nil)
		req.Host = contractHost
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		var payload struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode /statusz body: %v", err)
		}
		if !payload.OK {
			t.Fatalf("/statusz ok = false with a nil auth manager: %s", rec.Body.String())
		}
	})
}

// TestContractConcurrencyGateRejectsWithRetryAfter covers F53: once the single
// permit is held, a second request waits briefly then gets 429 + Retry-After
// without ever reaching the upstream.
func TestContractConcurrencyGateRejectsWithRetryAfter(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	up := &contractUpstream{
		frames:  contractTextFrames(),
		entered: entered,
		release: release,
	}
	srv := newContractServer(t, up, 1, 50*time.Millisecond)

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- contractPost(srv, contractTextRequest, contractAPIKey)
	}()

	// Wait (without polling) until the first request holds the only permit.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first request never reached the upstream")
	}

	second := contractPost(srv, contractTextRequest, contractAPIKey)
	close(release)
	first := <-firstDone

	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429: %s", second.Code, second.Body.String())
	}
	if got := second.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want %q", got, "1")
	}
	var errBody contractErrorEvent
	if err := json.Unmarshal(second.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode 429 body: %v", err)
	}
	if errBody.Error.Type != "rate_limit_error" {
		t.Fatalf("error.type = %q, want rate_limit_error", errBody.Error.Type)
	}

	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200: %s", first.Code, first.Body.String())
	}
	if got := up.callCount(); got != 1 {
		t.Fatalf("upstream called %d times, want exactly 1 while the permit is held", got)
	}
}
