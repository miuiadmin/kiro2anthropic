package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"kiro-anthropic-proxy/internal/auth"
	"kiro-anthropic-proxy/internal/kiro"
	"kiro-anthropic-proxy/internal/server"
)

const testAPIKey = "kiro-local-dev"

// fakeUpstream is an injectable upstreamClient: it replays a canned Kiro
// EventStream (or returns an error) so /v1/messages can be exercised hermetically.
type fakeUpstream struct {
	mu       sync.Mutex
	frames   []frameSpec
	openErr  error
	status   int
	calls    int
	blockFor time.Duration
	release  chan struct{}
}

type frameSpec struct {
	eventType string
	payload   any
}

func (f *fakeUpstream) ListModels(context.Context, bool) ([]kiro.ModelCatalogItem, error) {
	return []kiro.ModelCatalogItem{{ModelID: "claude-opus-5.5", ModelName: "Claude Opus 5.5"}}, nil
}

func (f *fakeUpstream) OpenStream(ctx context.Context, _ kiro.UpstreamRequest) (*http.Response, error) {
	f.mu.Lock()
	f.calls++
	blockFor := f.blockFor
	release := f.release
	openErr := f.openErr
	status := f.status
	frames := append([]frameSpec(nil), f.frames...)
	f.mu.Unlock()

	if blockFor > 0 {
		select {
		case <-time.After(blockFor):
		case <-ctx.Done():
			return nil, ctx.Err()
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
	if status != 0 && status != http.StatusOK {
		return nil, &kiro.UpstreamError{StatusCode: status, Body: "upstream rejected"}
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

func (f *fakeUpstream) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// newTestServer wires a Server around the fake upstream. The auth manager points
// at a non-existent SQLite file: /statusz and /v1/* never load credentials here.
func newTestServer(t *testing.T, upstream *fakeUpstream, maxConcurrency int) *server.Server {
	t.Helper()
	dir := t.TempDir()
	authMgr := auth.NewManager(auth.Options{
		SQLitePath:  dir + "/missing.sqlite3",
		SSOCacheDir: dir,
		TokenCache:  dir + "/token.json",
	})
	return server.NewWithUpstream(authMgr, upstream, testAPIKey, server.Options{
		Version:        "test",
		MaxConcurrency: maxConcurrency,
		ModelsCached:   1,
	})
}

func postMessages(t *testing.T, srv *server.Server, body string, apiKey string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	// The proxy rejects non-loopback Host authorities (httptest defaults to
	// example.com) and requires JSON on every request that carries a body.
	req.Host = "127.0.0.1:18789"
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

const textRequest = `{"model":"claude-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`

func textUpstream() *fakeUpstream {
	return &fakeUpstream{frames: []frameSpec{
		{eventType: "assistantResponseEvent", payload: map[string]string{"content": "hello"}},
		{eventType: "metadataEvent", payload: map[string]any{
			"tokenUsage": map[string]int{"uncachedInputTokens": 42, "outputTokens": 7},
			"stopReason": "end_turn",
		}},
	}}
}

func TestMessagesNonStreaming(t *testing.T) {
	up := textUpstream()
	srv := newTestServer(t, up, 4)

	rec := postMessages(t, srv, textRequest, testAPIKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var msg struct {
		Type    string `json:"type"`
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string         `json:"stop_reason"`
		Usage      map[string]int `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	if msg.Type != "message" || msg.Model != "claude-opus-5.5" {
		t.Fatalf("unexpected envelope: %+v", msg)
	}
	if len(msg.Content) != 1 || msg.Content[0].Type != "text" || msg.Content[0].Text != "hello" {
		t.Fatalf("unexpected content: %+v", msg.Content)
	}
	if msg.StopReason != "end_turn" {
		t.Fatalf("stop_reason = %q, want end_turn", msg.StopReason)
	}
	if msg.Usage["input_tokens"] != 42 || msg.Usage["output_tokens"] != 7 {
		t.Fatalf("usage should come from metadataEvent, got %+v", msg.Usage)
	}
}

func TestMessagesStreaming(t *testing.T) {
	up := &fakeUpstream{frames: []frameSpec{
		{eventType: "assistantResponseEvent", payload: map[string]string{"content": "str"}},
		{eventType: "assistantResponseEvent", payload: map[string]string{"content": "eam"}},
		{eventType: "metadataEvent", payload: map[string]any{"stopReason": "end_turn"}},
	}}
	srv := newTestServer(t, up, 4)

	body := `{"model":"claude-opus-5.5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := postMessages(t, srv, body, testAPIKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if got := rec.Header().Get("X-Request-Id"); len(got) != 16 {
		t.Fatalf("X-Request-Id = %q, want 16 hex chars", got)
	}

	out := rec.Body.String()
	for _, want := range []string{"event: message_start", "event: content_block_start", "event: content_block_delta", "event: content_block_stop", "event: message_delta", "event: message_stop"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in stream:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "str") || !strings.Contains(out, "eam") {
		t.Fatalf("stream lost text deltas:\n%s", out)
	}
	// The protocol requires message_stop to be the final event.
	if idx := strings.LastIndex(out, "event: "); idx >= 0 && !strings.HasPrefix(out[idx:], "event: message_stop") {
		t.Fatalf("last event is not message_stop:\n%s", out[idx:])
	}
}

func TestMessagesAuth(t *testing.T) {
	srv := newTestServer(t, textUpstream(), 4)
	for _, key := range []string{"", "wrong-key"} {
		rec := postMessages(t, srv, textRequest, key)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("key %q: status = %d, want 401", key, rec.Code)
		}
		var payload struct {
			Type  string `json:"type"`
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("key %q: decode: %v", key, err)
		}
		if payload.Type != "error" || payload.Error.Type != "authentication_error" {
			t.Fatalf("key %q: unexpected error envelope %+v", key, payload)
		}
	}
}

func TestMessagesUpstreamErrorMapping(t *testing.T) {
	up := &fakeUpstream{status: http.StatusTooManyRequests}
	srv := newTestServer(t, up, 4)

	rec := postMessages(t, srv, textRequest, testAPIKey)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	errObj, _ := payload["error"].(map[string]any)
	if errObj["type"] != "rate_limit_error" {
		t.Fatalf("error type = %v, want rate_limit_error", errObj["type"])
	}
}

func TestMessagesUpstreamTransportError(t *testing.T) {
	up := &fakeUpstream{openErr: errors.New("dial tcp: connection refused")}
	srv := newTestServer(t, up, 4)

	rec := postMessages(t, srv, textRequest, testAPIKey)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

func TestMessagesConcurrencyGate(t *testing.T) {
	release := make(chan struct{})
	up := textUpstream()
	up.release = release
	srv := newTestServer(t, up, 1) // one permit: the second request must queue then time out

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		postMessages(t, srv, textRequest, testAPIKey)
	}()

	// Wait until the first request holds the permit.
	deadline := time.Now().Add(5 * time.Second)
	for up.callCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if up.callCount() == 0 {
		t.Fatal("first request never reached upstream")
	}

	// Second request cannot acquire within the wait budget: expect 429 + Retry-After.
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(textRequest))
	req.Host = "127.0.0.1:18789"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", testAPIKey)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req.WithContext(ctx))
	close(release)
	wg.Wait()

	// Either the context cut the wait short or the 30s gate did; both surface as a
	// non-200 rejection rather than a panic or a second upstream call.
	if rec.Code == http.StatusOK {
		t.Fatalf("second request unexpectedly succeeded")
	}
	if up.callCount() > 1 {
		t.Fatalf("upstream called %d times, want at most 1 while the permit is held", up.callCount())
	}
}

func TestMessagesInvalidToolChoice(t *testing.T) {
	srv := newTestServer(t, textUpstream(), 4)
	body := `{"model":"claude-opus-5.5","max_tokens":64,"tools":[{"name":"a","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"missing"},"messages":[{"role":"user","content":"hi"}]}`
	rec := postMessages(t, srv, body, testAPIKey)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "tool_choice") {
		t.Fatalf("error should mention tool_choice: %s", rec.Body.String())
	}
}

func TestCountTokensHeuristics(t *testing.T) {
	srv := newTestServer(t, textUpstream(), 4)
	cases := []struct {
		name   string
		body   string
		minTok int
	}{
		{
			name:   "ascii",
			body:   `{"model":"claude-opus-5.5","max_tokens":8,"messages":[{"role":"user","content":"` + strings.Repeat("a", 400) + `"}]}`,
			minTok: 100, // 400/4
		},
		{
			name:   "cjk",
			body:   `{"model":"claude-opus-5.5","max_tokens":8,"messages":[{"role":"user","content":"` + strings.Repeat("中", 150) + `"}]}`,
			minTok: 100, // 150/1.5
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(tc.body))
			req.Host = "127.0.0.1:18789"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", testAPIKey)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			var payload struct {
				InputTokens int `json:"input_tokens"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if payload.InputTokens < tc.minTok {
				t.Fatalf("input_tokens = %d, want >= %d", payload.InputTokens, tc.minTok)
			}
		})
	}
}

func TestModelsEndpoint(t *testing.T) {
	srv := newTestServer(t, textUpstream(), 4)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Host = "127.0.0.1:18789"
	req.Header.Set("x-api-key", testAPIKey)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	// /v1/models uses the Anthropic Models API envelope.
	var anthropic struct {
		Data []struct {
			ID          string `json:"id"`
			Type        string `json:"type"`
			DisplayName string `json:"display_name"`
			CreatedAt   string `json:"created_at"`
		} `json:"data"`
		HasMore bool   `json:"has_more"`
		FirstID string `json:"first_id"`
		LastID  string `json:"last_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &anthropic); err != nil {
		t.Fatalf("decode /v1/models: %v (%s)", err, rec.Body.String())
	}
	if len(anthropic.Data) != 1 || anthropic.Data[0].ID != "claude-opus-5.5" {
		t.Fatalf("unexpected /v1/models data: %s", rec.Body.String())
	}
	if anthropic.Data[0].Type != "model" || anthropic.Data[0].DisplayName == "" || anthropic.Data[0].CreatedAt == "" {
		t.Fatalf("unexpected /v1/models item: %+v", anthropic.Data[0])
	}
	if anthropic.HasMore || anthropic.FirstID != anthropic.Data[0].ID || anthropic.LastID != anthropic.Data[0].ID {
		t.Fatalf("unexpected /v1/models envelope: %s", rec.Body.String())
	}

	// The unprefixed /models alias keeps the OpenAI list shape.
	req = httptest.NewRequest(http.MethodGet, "/models", nil)
	req.Host = "127.0.0.1:18789"
	req.Header.Set("x-api-key", testAPIKey)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/models status = %d: %s", rec.Code, rec.Body.String())
	}
	var openAI struct {
		Object string `json:"object"`
		Data   []struct {
			Object  string `json:"object"`
			Created int64  `json:"created"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &openAI); err != nil {
		t.Fatalf("decode /models: %v (%s)", err, rec.Body.String())
	}
	if openAI.Object != "list" || len(openAI.Data) != 1 || openAI.Data[0].Object != "model" || openAI.Data[0].Created == 0 {
		t.Fatalf("unexpected /models legacy shape: %s", rec.Body.String())
	}
}
