package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"kiro-anthropic-proxy/internal/auth"
)

const testAPIKey = "test-api-key-PLACEHOLDER"

// newIsolatedServer builds a Server whose auth manager touches only temp paths
// and whose upstream client is nil: /statusz and /metrics never need it.
func newIsolatedServer(t *testing.T, apiKey string) *Server {
	t.Helper()
	dir := t.TempDir()
	mgr := auth.NewManager(auth.Options{
		SQLitePath:  filepath.Join(dir, "missing.sqlite3"),
		SSOCacheDir: filepath.Join(dir, "sso-cache"),
		TokenCache:  filepath.Join(dir, "token.json"),
	})
	return NewWithOptions(mgr, nil, apiKey, Options{
		Version:        "test",
		MaxConcurrency: 2,
		ModelsCached:   1,
	})
}

type anthropicErrorBody struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func doRequest(t *testing.T, s *Server, method, target string, headers map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	// The proxy rejects non-loopback Host authorities; httptest defaults to
	// example.com, which is intentionally not accepted.
	req.Host = "127.0.0.1:18789"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestAuthMiddlewareRejectsTable(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		target  string
		headers map[string]string
	}{
		{
			name:   "messages without a key",
			method: http.MethodPost,
			target: "/v1/messages",
		},
		{
			name:    "messages with a wrong x-api-key",
			method:  http.MethodPost,
			target:  "/v1/messages",
			headers: map[string]string{"x-api-key": "wrong-api-key"},
		},
		{
			name:    "messages with a wrong bearer token",
			method:  http.MethodPost,
			target:  "/v1/messages",
			headers: map[string]string{"Authorization": "Bearer wrong-api-key"},
		},
		{
			name:   "models without a key",
			method: http.MethodGet,
			target: "/v1/models",
		},
		{
			name:   "count_tokens without a key",
			method: http.MethodPost,
			target: "/v1/messages/count_tokens",
		},
		{
			name:   "metrics without a key",
			method: http.MethodGet,
			target: "/metrics",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newIsolatedServer(t, testAPIKey)
			rec := doRequest(t, s, tc.method, tc.target, tc.headers, "{}")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, http.StatusUnauthorized, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", ct)
			}
			var body anthropicErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error body: %v (body %s)", err, rec.Body.String())
			}
			if body.Type != "error" {
				t.Fatalf("body type = %q, want error", body.Type)
			}
			if body.Error.Type != "authentication_error" {
				t.Fatalf("error.type = %q, want authentication_error", body.Error.Type)
			}
			if body.Error.Message == "" {
				t.Fatal("error.message is empty")
			}
		})
	}
}

func TestStatuszIsUnauthenticatedAndHidesSecrets(t *testing.T) {
	s := newIsolatedServer(t, testAPIKey)
	rec := doRequest(t, s, http.MethodGet, "/statusz", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	lower := strings.ToLower(rec.Body.String())
	for _, banned := range []string{"access_token", "refresh_token", "client_secret", "bearer "} {
		if strings.Contains(lower, banned) {
			t.Fatalf("/statusz body contains forbidden substring %q: %s", banned, rec.Body.String())
		}
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /statusz body: %v", err)
	}
	if payload["ok"] != true {
		t.Fatalf("/statusz ok = %v, want true", payload["ok"])
	}
	if payload["version"] != "test" {
		t.Fatalf("/statusz version = %v, want test", payload["version"])
	}
}

func TestMetricsRequiresAuthTable(t *testing.T) {
	cases := []struct {
		name       string
		apiKey     string
		headers    map[string]string
		wantStatus int
		wantMetric bool
	}{
		{
			name:       "requires a key when configured",
			apiKey:     testAPIKey,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "accepts x-api-key",
			apiKey:     testAPIKey,
			headers:    map[string]string{"x-api-key": testAPIKey},
			wantStatus: http.StatusOK,
			wantMetric: true,
		},
		{
			name:       "accepts bearer authorization",
			apiKey:     testAPIKey,
			headers:    map[string]string{"Authorization": "Bearer " + testAPIKey},
			wantStatus: http.StatusOK,
			wantMetric: true,
		},
		{
			name:       "is open when no key is configured",
			apiKey:     "",
			wantStatus: http.StatusOK,
			wantMetric: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newIsolatedServer(t, tc.apiKey)
			rec := doRequest(t, s, http.MethodGet, "/metrics", tc.headers, "")
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			body := rec.Body.String()
			if tc.wantMetric {
				if !strings.Contains(body, "kiro_proxy_") {
					t.Fatalf("/metrics body is missing the kiro_proxy_ prefix: %s", body)
				}
				if !strings.Contains(body, "kiro_proxy_requests_total") {
					t.Fatalf("/metrics body is missing kiro_proxy_requests_total: %s", body)
				}
			} else {
				var errBody anthropicErrorBody
				if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
					t.Fatalf("decode 401 body: %v", err)
				}
				if errBody.Error.Type != "authentication_error" {
					t.Fatalf("error.type = %q, want authentication_error", errBody.Error.Type)
				}
			}
		})
	}
}
