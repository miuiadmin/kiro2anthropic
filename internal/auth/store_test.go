package auth

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newKiroSQLite creates the minimal kiro-cli schema used by loadFromKiroCLISQLite.
func newKiroSQLite(t *testing.T, token, registration map[string]any, profileARN string) string {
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
		insert("auth_kv", "kirocli:odic:device-registration", registration)
	}
	if profileARN != "" {
		insert("state", "api.codewhisperer.profile", map[string]string{"arn": profileARN})
	}
	return path
}

// readTestTokenRow reads the stored token JSON with a read-only connection.
func readTestTokenRow(t *testing.T, path string) map[string]any {
	t.Helper()
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro", path))
	if err != nil {
		t.Fatalf("open sqlite for read: %v", err)
	}
	defer db.Close()
	var raw string
	if err := db.QueryRow(`SELECT value FROM auth_kv WHERE key = ?`, kiroTokenKVKey).Scan(&raw); err != nil {
		t.Fatalf("read token row: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("decode token row: %v", err)
	}
	return fields
}

func newIsolatedManager(t *testing.T, sqlitePath string) *Manager {
	t.Helper()
	dir := t.TempDir()
	return NewManager(Options{
		SQLitePath:  sqlitePath,
		SSOCacheDir: filepath.Join(dir, "sso-cache"),
		TokenCache:  filepath.Join(dir, "token.json"),
	})
}

func TestLoadFromKiroCLISQLite(t *testing.T) {
	wantExpiry := time.Date(2031, 2, 3, 4, 5, 6, 789000000, time.UTC)
	cases := []struct {
		name         string
		token        map[string]any
		registration map[string]any
		profileARN   string
		wantRegion   string
		wantExpiry   time.Time
	}{
		{
			name: "token region and profile arn are parsed",
			token: map[string]any{
				"access_token":  "access-token-PLACEHOLDER",
				"refresh_token": "refresh-token-PLACEHOLDER",
				"expires_at":    "2031-02-03T04:05:06.789Z",
				"region":        "us-west-2",
				"start_url":     "https://example.awsapps.com/start",
			},
			registration: map[string]any{"client_id": "client-id-PLACEHOLDER", "client_secret": "client-secret-PLACEHOLDER", "region": "eu-west-1"},
			profileARN:   "arn:aws:codewhisperer:us-west-2:123456789012:profile/TESTPROFILE",
			wantRegion:   "us-west-2",
			wantExpiry:   wantExpiry,
		},
		{
			name: "region falls back to device registration",
			token: map[string]any{
				"access_token":  "access-token-PLACEHOLDER",
				"refresh_token": "refresh-token-PLACEHOLDER",
				"expires_at":    "not-a-timestamp",
			},
			registration: map[string]any{"client_id": "client-id-PLACEHOLDER", "client_secret": "client-secret-PLACEHOLDER", "region": "ap-southeast-1"},
			wantRegion:   "ap-southeast-1",
		},
		{
			name: "region and expiry fall back to defaults",
			token: map[string]any{
				"access_token": "access-token-PLACEHOLDER",
			},
			wantRegion: defaultRegion,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := newKiroSQLite(t, tc.token, tc.registration, tc.profileARN)
			m := newIsolatedManager(t, path)
			cred, err := m.loadFromKiroCLISQLite()
			if err != nil {
				t.Fatalf("loadFromKiroCLISQLite: %v", err)
			}
			if cred.Source != "kiro-cli-sqlite" {
				t.Fatalf("Source = %q, want kiro-cli-sqlite", cred.Source)
			}
			if cred.Region != tc.wantRegion {
				t.Fatalf("Region = %q, want %q", cred.Region, tc.wantRegion)
			}
			if cred.ProfileARN != tc.profileARN {
				t.Fatalf("ProfileARN = %q, want %q", cred.ProfileARN, tc.profileARN)
			}
			if !cred.ExpiresAt.Equal(tc.wantExpiry) {
				t.Fatalf("ExpiresAt = %v, want %v", cred.ExpiresAt, tc.wantExpiry)
			}
			if tc.registration != nil {
				if cred.ClientID != "client-id-PLACEHOLDER" || cred.ClientSecret != "client-secret-PLACEHOLDER" {
					t.Fatalf("client credentials not parsed: id=%q secret-set=%v", cred.ClientID, cred.ClientSecret != "")
				}
			}
		})
	}
}

func TestSQLiteWriteBackPreservesOtherKeys(t *testing.T) {
	oldExpiry := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	otherKeys := map[string]string{
		"region":               "us-west-2",
		"start_url":            "https://example.awsapps.com/start",
		"oauth_flow":           "device",
		"scopes":               "[]",
		"telemetry_generation": "3",
	}
	token := map[string]any{
		"access_token":  "old-access-token-PLACEHOLDER",
		"refresh_token": "old-refresh-token-PLACEHOLDER",
		"expires_at":    oldExpiry.Format(time.RFC3339Nano),
	}
	for k, v := range otherKeys {
		token[k] = v
	}
	path := newKiroSQLite(t, token, nil, "")
	m := newIsolatedManager(t, path)
	m.SetSQLiteWriteBack(true)

	newExpiry := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	refreshed := Credential{
		AccessToken:  "new-access-token-PLACEHOLDER",
		RefreshToken: "new-refresh-token-PLACEHOLDER",
		ExpiresAt:    newExpiry,
	}
	if err := m.writeTokenToKiroCLISQLite(refreshed); err != nil {
		t.Fatalf("writeTokenToKiroCLISQLite: %v", err)
	}

	fields := readTestTokenRow(t, path)
	if fields["access_token"] != refreshed.AccessToken {
		t.Fatalf("access_token = %v, want %q", fields["access_token"], refreshed.AccessToken)
	}
	if fields["refresh_token"] != refreshed.RefreshToken {
		t.Fatalf("refresh_token = %v, want %q", fields["refresh_token"], refreshed.RefreshToken)
	}
	if fields["expires_at"] != newExpiry.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("expires_at = %v, want %q", fields["expires_at"], newExpiry.UTC().Format(time.RFC3339Nano))
	}
	for k, want := range otherKeys {
		if fields[k] != want {
			t.Fatalf("preserved key %q = %v, want %q", k, fields[k], want)
		}
	}
}

func TestSQLiteWriteBackDegradesSilently(t *testing.T) {
	t.Run("disabled write-back leaves the row untouched", func(t *testing.T) {
		token := map[string]any{"access_token": "old-access-token-PLACEHOLDER", "expires_at": "2020-01-01T00:00:00Z"}
		path := newKiroSQLite(t, token, nil, "")
		m := newIsolatedManager(t, path)
		m.SetSQLiteWriteBack(false)
		before := readTestTokenRow(t, path)
		m.writeBackToKiroCLISQLite(Credential{AccessToken: "new-access-token-PLACEHOLDER", ExpiresAt: time.Now().Add(time.Hour)})
		after := readTestTokenRow(t, path)
		if after["access_token"] != before["access_token"] {
			t.Fatalf("disabled write-back changed access_token: %v -> %v", before["access_token"], after["access_token"])
		}
	})

	t.Run("read-only database does not fail or mutate", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file permission checks")
		}
		token := map[string]any{"access_token": "old-access-token-PLACEHOLDER", "expires_at": "2020-01-01T00:00:00Z"}
		path := newKiroSQLite(t, token, nil, "")
		if err := os.Chmod(path, 0o444); err != nil {
			t.Fatalf("chmod read-only: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		m := newIsolatedManager(t, path)
		m.SetSQLiteWriteBack(true)
		before := readTestTokenRow(t, path)
		// Write-back reports failures through logs only; it must never panic.
		m.writeBackToKiroCLISQLite(Credential{AccessToken: "new-access-token-PLACEHOLDER", ExpiresAt: time.Now().Add(time.Hour)})
		after := readTestTokenRow(t, path)
		if after["access_token"] != before["access_token"] {
			t.Fatalf("read-only write-back changed access_token: %v -> %v", before["access_token"], after["access_token"])
		}
		if err := m.writeTokenToKiroCLISQLite(Credential{AccessToken: "new-access-token-PLACEHOLDER"}); err == nil {
			t.Fatal("expected an error when writing to a read-only database")
		}
	})

	t.Run("database path that is a directory degrades without panic", func(t *testing.T) {
		m := newIsolatedManager(t, t.TempDir())
		m.SetSQLiteWriteBack(true)
		m.writeBackToKiroCLISQLite(Credential{AccessToken: "new-access-token-PLACEHOLDER", ExpiresAt: time.Now().Add(time.Hour)})
		if err := m.writeTokenToKiroCLISQLite(Credential{AccessToken: "new-access-token-PLACEHOLDER"}); err == nil {
			t.Fatal("expected an error when the sqlite path is a directory")
		}
	})

	t.Run("database without auth_kv schema is a no-op", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "empty.sqlite3")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatalf("open empty sqlite: %v", err)
		}
		if _, err := db.Exec(`CREATE TABLE state (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
			db.Close()
			t.Fatalf("create state table: %v", err)
		}
		db.Close()
		m := newIsolatedManager(t, path)
		m.SetSQLiteWriteBack(true)
		if err := m.writeTokenToKiroCLISQLite(Credential{AccessToken: "new-access-token-PLACEHOLDER"}); err != nil {
			t.Fatalf("writeTokenToKiroCLISQLite without auth_kv: %v", err)
		}
	})
}

func TestManagerMetadataHidesSecrets(t *testing.T) {
	const (
		accessToken  = "ACCESS_TOKEN_PLACEHOLDER"
		refreshToken = "REFRESH_TOKEN_PLACEHOLDER"
		clientSecret = "CLIENT_SECRET_PLACEHOLDER"
		profileARN   = "arn:aws:codewhisperer:us-west-2:123456789012:profile/TESTPROFILE"
	)
	expiry := time.Date(2031, 2, 3, 4, 5, 6, 0, time.UTC)
	cases := []struct {
		name       string
		cred       Credential
		wantRegion string
		wantARN    string
	}{
		{
			name: "populated credential exposes only metadata",
			cred: Credential{
				Source:       "kiro-cli-sqlite",
				AccessToken:  accessToken,
				RefreshToken: refreshToken,
				ClientSecret: clientSecret,
				Region:       "us-west-2",
				ProfileARN:   profileARN,
				ExpiresAt:    expiry,
			},
			wantRegion: "us-west-2",
			wantARN:    profileARN,
		},
		{
			name: "empty credential stays empty",
			cred: Credential{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newIsolatedManager(t, filepath.Join(t.TempDir(), "missing.sqlite3"))
			m.current = tc.cred
			meta := m.Metadata()
			raw, err := json.Marshal(meta)
			if err != nil {
				t.Fatalf("marshal metadata: %v", err)
			}
			for _, secret := range []string{accessToken, refreshToken, clientSecret} {
				if strings.Contains(string(raw), secret) {
					t.Fatalf("metadata leaked credential value %q: %s", secret, raw)
				}
			}
			for _, key := range []string{"access_token", "refresh_token", "client_secret"} {
				if _, ok := meta[key]; ok {
					t.Fatalf("metadata unexpectedly exposes key %q", key)
				}
			}
			if meta["region"] != tc.wantRegion {
				t.Fatalf("region = %v, want %q", meta["region"], tc.wantRegion)
			}
			if meta["profile_arn"] != tc.wantARN {
				t.Fatalf("profile_arn = %v, want %q", meta["profile_arn"], tc.wantARN)
			}
			if _, ok := meta["expires_at"]; !ok {
				t.Fatal("metadata is missing expires_at")
			}
		})
	}
}
