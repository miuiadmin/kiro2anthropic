package auth_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kiro-anthropic-proxy/internal/auth"

	_ "modernc.org/sqlite"
)

// The kiro-cli SQLite keys read by the credential loader.
const (
	kiroTokenKVKey              = "kirocli:odic:token"
	kiroDeviceRegistrationKVKey = "kirocli:odic:device-registration"
)

// TestEffectiveProfileARN pins the profile ARN the proxy sends upstream: a real
// ARN always wins, accounts without one fall back to the official IDE
// placeholder of their login type, and unknown login types stay empty.
func TestEffectiveProfileARN(t *testing.T) {
	const realARN = "arn:aws:codewhisperer:eu-central-1:123456789012:profile/REALPROFILE"

	tests := []struct {
		name string
		cred auth.Credential
		want string
	}{
		{
			name: "real profile ARN wins",
			cred: auth.Credential{ProfileARN: realARN, Provider: "BuilderId"},
			want: realARN,
		},
		{
			name: "builder id falls back to the builder id placeholder",
			cred: auth.Credential{Provider: "BuilderId"},
			want: auth.KiroBuilderIDProfileARN,
		},
		{
			name: "idc falls back to the builder id placeholder",
			cred: auth.Credential{Provider: "IdC"},
			want: auth.KiroBuilderIDProfileARN,
		},
		{
			name: "enterprise falls back to the builder id placeholder",
			cred: auth.Credential{Provider: "Enterprise"},
			want: auth.KiroBuilderIDProfileARN,
		},
		{
			name: "social falls back to the social placeholder",
			cred: auth.Credential{AuthMethod: "social"},
			want: auth.KiroSocialProfileARN,
		},
		{
			name: "github login falls back to the social placeholder",
			cred: auth.Credential{Provider: "GitHub"},
			want: auth.KiroSocialProfileARN,
		},
		{
			name: "unknown login type stays empty",
			cred: auth.Credential{Provider: "SomethingElse"},
			want: "",
		},
		{
			name: "no login hints stays empty",
			cred: auth.Credential{},
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cred.EffectiveProfileARN(); got != tc.want {
				t.Fatalf("EffectiveProfileARN() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDataRegion pins the data-plane region: the region embedded in a valid
// enterprise profile ARN wins, otherwise the credential region is used, and
// us-east-1 is the final fallback.
func TestDataRegion(t *testing.T) {
	tests := []struct {
		name string
		cred auth.Credential
		want string
	}{
		{
			name: "profile ARN region wins over credential region",
			cred: auth.Credential{
				ProfileARN: "arn:aws:codewhisperer:eu-central-1:123456789012:profile/x",
				Region:     "us-west-2",
			},
			want: "eu-central-1",
		},
		{
			name: "invalid profile ARN falls back to credential region",
			cred: auth.Credential{ProfileARN: "not-an-arn", Region: "ap-southeast-1"},
			want: "ap-southeast-1",
		},
		{
			name: "profile ARN without a profile id falls back to credential region",
			cred: auth.Credential{
				ProfileARN: "arn:aws:codewhisperer:eu-central-1:123456789012:notprofile/x",
				Region:     "ap-southeast-1",
			},
			want: "ap-southeast-1",
		},
		{
			name: "empty profile ARN uses credential region",
			cred: auth.Credential{Region: "ap-northeast-1"},
			want: "ap-northeast-1",
		},
		{
			name: "empty credential falls back to us-east-1",
			cred: auth.Credential{},
			want: "us-east-1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cred.DataRegion(); got != tc.want {
				t.Fatalf("DataRegion() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestOSName checks the Kiro User-Agent OS fingerprint against an expectation
// derived from runtime.GOOS so the test is portable.
func TestOSName(t *testing.T) {
	want := runtime.GOOS
	switch runtime.GOOS {
	case "darwin":
		want = "macos"
	case "linux":
		want = "linux"
	case "windows":
		want = "windows"
	}
	if got := auth.OSName(); got != want {
		t.Fatalf("OSName() = %q, want %q for GOOS %q", got, want, runtime.GOOS)
	}
}

// TestForceRefreshSingleFlight pins F18: concurrent forced refreshes share one
// OIDC token exchange and every caller observes the same refreshed credential.
func TestForceRefreshSingleFlight(t *testing.T) {
	const refreshedToken = "refreshed-access-token-PLACEHOLDER"
	var tokenCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessToken":  refreshedToken,
			"refreshToken": "rotated-refresh-token-PLACEHOLDER",
			"expiresIn":    3600,
		})
	}))
	defer srv.Close()

	path := newKiroSQLiteFixture(t,
		map[string]any{
			"access_token":  "stale-access-token-PLACEHOLDER",
			"refresh_token": "refresh-token-PLACEHOLDER",
			"expires_at":    time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
			"region":        "us-east-1",
		},
		map[string]any{
			"client_id":     "client-id-PLACEHOLDER",
			"client_secret": "client-secret-PLACEHOLDER",
			"region":        "us-east-1",
		},
		"",
	)
	m := newRefreshManager(t, path, srv)

	const callers = 8
	tokens := make([]string, callers)
	errs := make([]error, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			cred, err := m.ForceRefresh(context.Background())
			tokens[i], errs[i] = cred.AccessToken, err
		}(i)
	}
	close(start)
	wg.Wait()

	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token endpoint called %d times, want exactly 1 for %d concurrent ForceRefresh calls", got, callers)
	}
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d: ForceRefresh: %v", i, errs[i])
		}
		if tokens[i] != refreshedToken {
			t.Fatalf("caller %d: token = %q, want the shared refreshed token %q", i, tokens[i], refreshedToken)
		}
	}
}

// TestForceRefreshCooldown pins the minimum refresh interval: a second forced
// refresh issued right after a successful one reuses the credential in hand and
// does not rotate the token again.
func TestForceRefreshCooldown(t *testing.T) {
	var tokenCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessToken":  "refreshed-access-token-PLACEHOLDER",
			"refreshToken": "rotated-refresh-token-PLACEHOLDER",
			"expiresIn":    3600,
		})
	}))
	defer srv.Close()

	path := newKiroSQLiteFixture(t,
		map[string]any{
			"access_token":  "stale-access-token-PLACEHOLDER",
			"refresh_token": "refresh-token-PLACEHOLDER",
			"expires_at":    time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
			"region":        "us-east-1",
		},
		map[string]any{
			"client_id":     "client-id-PLACEHOLDER",
			"client_secret": "client-secret-PLACEHOLDER",
			"region":        "us-east-1",
		},
		"",
	)
	m := newRefreshManager(t, path, srv)

	ctx := context.Background()
	first, err := m.ForceRefresh(ctx)
	if err != nil {
		t.Fatalf("first ForceRefresh: %v", err)
	}
	second, err := m.ForceRefresh(ctx)
	if err != nil {
		t.Fatalf("second ForceRefresh: %v", err)
	}

	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token endpoint called %d times, want 1: the second ForceRefresh must stay inside the cooldown window", got)
	}
	if second.AccessToken != first.AccessToken {
		t.Fatalf("second ForceRefresh token = %q, want the cooldown credential %q", second.AccessToken, first.AccessToken)
	}
}

// TestSlowRefreshDoesNotBlockMetadataOrGet pins that the OIDC round-trip runs
// without the manager-wide lock: while a forced refresh waits on a slow token
// endpoint, Metadata and Get still answer immediately from the current
// credential. The endpoint is released by the test instead of sleeping, so the
// timing is deterministic.
func TestSlowRefreshDoesNotBlockMetadataOrGet(t *testing.T) {
	const refreshedToken = "refreshed-access-token-PLACEHOLDER"

	endpointEntered := make(chan struct{})
	releaseEndpoint := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseEndpoint) }) }
	defer unblock()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enterOnce.Do(func() { close(endpointEntered) })
		select {
		case <-releaseEndpoint:
		case <-time.After(5 * time.Second): // safety valve: never hang the package
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessToken":  refreshedToken,
			"refreshToken": "rotated-refresh-token-PLACEHOLDER",
			"expiresIn":    3600,
		})
	}))
	defer srv.Close()

	path := newKiroSQLiteFixture(t,
		map[string]any{
			"access_token":  "still-valid-access-token-PLACEHOLDER",
			"refresh_token": "refresh-token-PLACEHOLDER",
			"expires_at":    time.Now().Add(time.Hour).Format(time.RFC3339Nano),
			"region":        "us-east-1",
		},
		map[string]any{
			"client_id":     "client-id-PLACEHOLDER",
			"client_secret": "client-secret-PLACEHOLDER",
			"region":        "us-east-1",
		},
		"",
	)
	m := newRefreshManager(t, path, srv)

	// Prime the manager with the still-valid token; this must not touch the
	// token endpoint.
	primed, err := m.Get(context.Background())
	if err != nil {
		t.Fatalf("priming Get: %v", err)
	}

	refreshDone := make(chan error, 1)
	go func() {
		cred, err := m.ForceRefresh(context.Background())
		if err == nil && cred.AccessToken != refreshedToken {
			err = fmt.Errorf("refreshed token = %q, want %q", cred.AccessToken, refreshedToken)
		}
		refreshDone <- err
	}()

	select {
	case <-endpointEntered:
	case err := <-refreshDone:
		t.Fatalf("refresh completed before reaching the slow token endpoint: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("refresh never reached the token endpoint")
	}

	// assertQuick measures inside the goroutine so only the manager's own
	// blocking counts, not test scheduling latency.
	assertQuick := func(name string, call func() error) {
		t.Helper()
		elapsed := make(chan time.Duration, 1)
		callErr := make(chan error, 1)
		go func() {
			start := time.Now()
			err := call()
			elapsed <- time.Since(start)
			callErr <- err
		}()
		select {
		case took := <-elapsed:
			if err := <-callErr; err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if took > 50*time.Millisecond {
				t.Fatalf("%s blocked for %v while a slow OIDC refresh was in flight; want <= 50ms", name, took)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not return while a slow OIDC refresh was in flight", name)
		}
	}

	assertQuick("Metadata", func() error {
		_ = m.Metadata()
		return nil
	})
	assertQuick("Get", func() error {
		cred, err := m.Get(context.Background())
		if err != nil {
			return err
		}
		if cred.AccessToken != primed.AccessToken {
			return fmt.Errorf("Get served token %q, want the still-valid token %q", cred.AccessToken, primed.AccessToken)
		}
		return nil
	})

	unblock()
	select {
	case err := <-refreshDone:
		if err != nil {
			t.Fatalf("ForceRefresh: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ForceRefresh did not finish after the token endpoint was released")
	}
}

// newKiroSQLiteFixture creates the minimal kiro-cli SQLite schema consumed by
// the credential loader, seeded with the given token, device registration and
// optional profile ARN.
func newKiroSQLiteFixture(t *testing.T, token, registration map[string]any, profileARN string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data.sqlite3")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open test sqlite: %v", err)
	}
	defer db.Close()

	for _, stmt := range []string{
		`CREATE TABLE auth_kv (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE state (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("create schema: %v", err)
		}
	}

	insert := func(table, key string, value any) {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal %s row: %v", key, err)
		}
		if _, err := db.Exec(fmt.Sprintf(`INSERT INTO %s (key, value) VALUES (?, ?)`, table), key, string(raw)); err != nil {
			t.Fatalf("insert %s row: %v", key, err)
		}
	}
	if token != nil {
		insert("auth_kv", kiroTokenKVKey, token)
	}
	if registration != nil {
		insert("auth_kv", kiroDeviceRegistrationKVKey, registration)
	}
	if profileARN != "" {
		insert("state", "api.codewhisperer.profile", map[string]string{"arn": profileARN})
	}
	return path
}

// newRefreshManager returns a Manager isolated to temporary cache paths whose
// OIDC refresh is pointed at the given test server. SQLite write-back is
// disabled so refresh assertions do not depend on database writes.
func newRefreshManager(t *testing.T, sqlitePath string, srv *httptest.Server) *auth.Manager {
	t.Helper()
	dir := t.TempDir()
	return auth.NewManager(auth.Options{
		SQLitePath:             sqlitePath,
		SSOCacheDir:            filepath.Join(dir, "sso-cache"),
		TokenCache:             filepath.Join(dir, "token.json"),
		OIDCEndpoint:           srv.URL,
		HTTPClient:             srv.Client(),
		DisableSQLiteWriteBack: true,
	})
}
