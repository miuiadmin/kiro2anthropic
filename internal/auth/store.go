package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	refreshSkew            = 5 * time.Minute
	defaultRegion          = "us-east-1"
	fallbackIDEVersion     = "2.3.0"
	ideVersionMetadataURL  = "https://prod.download.desktop.kiro.dev/stable/metadata-linux-x64-stable.json"
	ideVersionRefreshEvery = 6 * time.Hour
	ideNodeVersion         = "22.22.0"
	ideOSName              = "macos"
	kiroTokenKVKey         = "kirocli:odic:token"
	sqliteWriteBackLimit   = 2 * time.Second
)

var ideVersionState struct {
	sync.Mutex
	value     string
	fetchedAt time.Time
	inFlight  bool
}

// CurrentIDEVersion returns the latest stable Kiro IDE version, refreshing
// asynchronously from the official Kiro release metadata endpoint.
func CurrentIDEVersion() string {
	ideVersionState.Lock()
	defer ideVersionState.Unlock()
	if !ideVersionState.inFlight && time.Since(ideVersionState.fetchedAt) > ideVersionRefreshEvery {
		ideVersionState.inFlight = true
		go refreshIDEVersion()
	}
	if ideVersionState.value != "" {
		return ideVersionState.value
	}
	return fallbackIDEVersion
}

func refreshIDEVersion() {
	version := ""
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, ideVersionMetadataURL, nil); err == nil {
		if resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req); err == nil {
			var meta struct {
				CurrentRelease string `json:"currentRelease"`
			}
			if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta) == nil {
				version = strings.TrimSpace(meta.CurrentRelease)
			}
			resp.Body.Close()
		}
	}
	ideVersionState.Lock()
	if version != "" {
		ideVersionState.value = version
	}
	ideVersionState.fetchedAt = time.Now()
	ideVersionState.inFlight = false
	ideVersionState.Unlock()
}

// Credential holds an active Kiro OAuth credential without ever exposing raw
// secret values in String/logs.
type Credential struct {
	Source       string // "kiro-cli-sqlite" | "aws-sso-cache" | "proxy-cache"
	AccessToken  string
	RefreshToken string
	ClientID     string
	ClientSecret string
	ProfileARN   string
	Region       string
	StartURL     string
	MachineID    string
	ExpiresAt    time.Time
}

func (c Credential) ValidFor(skew time.Duration) bool {
	if strings.TrimSpace(c.AccessToken) == "" {
		return false
	}
	if c.ExpiresAt.IsZero() {
		return true
	}
	return time.Now().Add(skew).Before(c.ExpiresAt)
}

// Manager loads credentials from local kiro-cli SQLite (preferred) or
// ~/.aws/sso/cache/kiro-auth-token.json, and automatically refreshes them
// before expiry or on upstream 401.
type Manager struct {
	mu           sync.Mutex
	sqlitePath   string
	ssoCacheDir  string
	tokenCache   string
	httpClient   *http.Client
	current      Credential
	machineID    string
	lastLoadedAt time.Time
	lastOIDCErr  error

	allowSQLiteWriteBack bool
}

// Options configures credential discovery and optional SQLite write-back.
type Options struct {
	SQLitePath  string
	SSOCacheDir string
	TokenCache  string
	// DisableSQLiteWriteBack opts out of writing refreshed tokens back into the
	// kiro-cli SQLite database. Write-back is enabled by default, so the zero
	// value means "write back" and this flag is the only way to turn it off.
	DisableSQLiteWriteBack bool
}

func NewManager(opts Options) *Manager {
	home, _ := os.UserHomeDir()
	if opts.SQLitePath == "" {
		opts.SQLitePath = filepath.Join(home, "Library", "Application Support", "kiro-cli", "data.sqlite3")
	}
	if opts.SSOCacheDir == "" {
		opts.SSOCacheDir = filepath.Join(home, ".aws", "sso", "cache")
	}
	if opts.TokenCache == "" {
		opts.TokenCache = filepath.Join(home, ".cache", "kiro-anthropic-proxy", "token.json")
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte("kiro-anthropic-proxy:" + host + ":" + home))
	return &Manager{
		sqlitePath:           opts.SQLitePath,
		ssoCacheDir:          opts.SSOCacheDir,
		tokenCache:           opts.TokenCache,
		httpClient:           &http.Client{Timeout: 20 * time.Second},
		machineID:            hex.EncodeToString(sum[:16]),
		allowSQLiteWriteBack: !opts.DisableSQLiteWriteBack,
	}
}

// SetSQLiteWriteBack enables or disables writing refreshed tokens back into the
// kiro-cli SQLite database at runtime.
func (m *Manager) SetSQLiteWriteBack(allow bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.allowSQLiteWriteBack = allow
}

// Get returns a valid credential, refreshing automatically when needed.
func (m *Manager) Get(ctx context.Context) (Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current.ValidFor(refreshSkew) {
		return m.current, nil
	}
	return m.reloadOrRefreshLocked(ctx, false)
}

// ForceRefresh reloads from disk and refreshes the token (used after upstream 401).
func (m *Manager) ForceRefresh(ctx context.Context) (Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloadOrRefreshLocked(ctx, true)
}

// Metadata returns non-secret credential status for /health.
func (m *Manager) Metadata() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]any{
		"source":      m.current.Source,
		"region":      m.current.Region,
		"profile_arn": m.current.ProfileARN,
		"expires_at":  m.current.ExpiresAt.UTC().Format(time.RFC3339),
		"valid":       m.current.ValidFor(0),
	}
}

func (m *Manager) reloadOrRefreshLocked(ctx context.Context, force bool) (Credential, error) {
	// 1. Read the newest credentials from local kiro-cli SQLite / caches.
	loaded, loadErr := m.loadBestFromDisk()
	if loadErr == nil {
		if m.current.ProfileARN != "" && loaded.ProfileARN == "" {
			loaded.ProfileARN = m.current.ProfileARN
		}
		if !force && loaded.ValidFor(refreshSkew) {
			m.current = loaded
			m.lastLoadedAt = time.Now()
			return m.current, nil
		}
		if loaded.RefreshToken != "" {
			m.current = loaded
		}
	} else if m.current.RefreshToken == "" {
		return Credential{}, fmt.Errorf("load local kiro credentials: %w", loadErr)
	}

	if m.current.ValidFor(0) && !force {
		return m.current, nil
	}

	// 2. Refresh through AWS SSO OIDC directly. This is the fast path (~200ms)
	// and avoids blocking on the kiro-cli binary.
	if m.current.RefreshToken != "" && m.current.ClientID != "" && m.current.ClientSecret != "" {
		if refreshed, err := m.refreshOIDC(ctx, m.current); err == nil {
			m.current = refreshed
			m.lastLoadedAt = time.Now()
			_ = m.saveProxyCache(refreshed)
			m.writeBackToKiroCLISQLite(refreshed)
			return m.current, nil
		} else {
			m.lastOIDCErr = err
		}
	}

	// 3. Fall back to letting kiro-cli refresh its own SQLite state, then reload.
	// Only on the failure path, so the normal request never waits for the CLI.
	if m.tryKiroCLIRefresh(ctx) {
		if reloaded, err := m.loadFromKiroCLISQLite(); err == nil && reloaded.ValidFor(time.Minute) {
			if !force || reloaded.AccessToken != m.current.AccessToken {
				m.current = reloaded
				m.lastLoadedAt = time.Now()
				return m.current, nil
			}
		}
	}

	if m.current.ValidFor(0) {
		return m.current, nil
	}
	if m.lastOIDCErr != nil {
		return Credential{}, fmt.Errorf("refresh kiro token: %w", m.lastOIDCErr)
	}
	return Credential{}, errors.New("kiro token expired and no refresh path succeeded")
}

func (m *Manager) loadBestFromDisk() (Credential, error) {
	var candidates []Credential
	var errs []string

	if c, err := m.loadFromKiroCLISQLite(); err == nil {
		candidates = append(candidates, c)
	} else {
		errs = append(errs, "kiro-cli-sqlite: "+err.Error())
	}
	if c, err := m.loadFromProxyCache(); err == nil {
		candidates = append(candidates, c)
	}
	if c, err := m.loadFromAWSSSOCache(); err == nil {
		candidates = append(candidates, c)
	} else {
		errs = append(errs, "aws-sso-cache: "+err.Error())
	}

	if len(candidates) == 0 {
		return Credential{}, errors.New(strings.Join(errs, "; "))
	}

	// Pick the credential with the latest expiry (inheriting profileArn if missing).
	best := candidates[0]
	var fallbackARN string
	for _, c := range candidates {
		if c.ProfileARN != "" && fallbackARN == "" {
			fallbackARN = c.ProfileARN
		}
		if c.ExpiresAt.After(best.ExpiresAt) {
			best = c
		}
	}
	if best.ProfileARN == "" {
		best.ProfileARN = fallbackARN
	}
	if best.Region == "" {
		best.Region = defaultRegion
	}
	if best.MachineID == "" {
		best.MachineID = m.machineID
	}
	return best, nil
}

func (m *Manager) loadFromKiroCLISQLite() (Credential, error) {
	if _, err := os.Stat(m.sqlitePath); err != nil {
		return Credential{}, err
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(3000)", m.sqlitePath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return Credential{}, err
	}
	defer db.Close()

	var tokRaw, regRaw, profRaw string
	if err := db.QueryRow("SELECT value FROM auth_kv WHERE key = ?", kiroTokenKVKey).Scan(&tokRaw); err != nil {
		return Credential{}, fmt.Errorf("read kirocli:odic:token: %w", err)
	}
	_ = db.QueryRow("SELECT value FROM auth_kv WHERE key = ?", "kirocli:odic:device-registration").Scan(&regRaw)
	_ = db.QueryRow("SELECT value FROM state WHERE key = ?", "api.codewhisperer.profile").Scan(&profRaw)

	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresAt    string `json:"expires_at"`
		Region       string `json:"region"`
		StartURL     string `json:"start_url"`
	}
	if err := json.Unmarshal([]byte(tokRaw), &tok); err != nil {
		return Credential{}, err
	}

	var reg struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Region       string `json:"region"`
	}
	if regRaw != "" {
		_ = json.Unmarshal([]byte(regRaw), &reg)
	}

	var prof struct {
		ARN string `json:"arn"`
	}
	if profRaw != "" {
		_ = json.Unmarshal([]byte(profRaw), &prof)
	}

	exp, _ := time.Parse(time.RFC3339Nano, tok.ExpiresAt)
	region := tok.Region
	if region == "" {
		region = reg.Region
	}
	if region == "" {
		region = defaultRegion
	}
	return Credential{
		Source:       "kiro-cli-sqlite",
		AccessToken:  strings.TrimSpace(tok.AccessToken),
		RefreshToken: strings.TrimSpace(tok.RefreshToken),
		ClientID:     strings.TrimSpace(reg.ClientID),
		ClientSecret: strings.TrimSpace(reg.ClientSecret),
		ProfileARN:   strings.TrimSpace(prof.ARN),
		Region:       region,
		StartURL:     strings.TrimSpace(tok.StartURL),
		MachineID:    m.machineID,
		ExpiresAt:    exp,
	}, nil
}

func (m *Manager) loadFromAWSSSOCache() (Credential, error) {
	tokFile := filepath.Join(m.ssoCacheDir, "kiro-auth-token.json")
	raw, err := os.ReadFile(tokFile)
	if err != nil {
		return Credential{}, err
	}
	var tok struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    string `json:"expiresAt"`
		ClientIDHash string `json:"clientIdHash"`
		ProfileARN   string `json:"profileArn"`
		Region       string `json:"region"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil {
		return Credential{}, err
	}
	var clientID, clientSecret string
	if tok.ClientIDHash != "" {
		if regRaw, rerr := os.ReadFile(filepath.Join(m.ssoCacheDir, tok.ClientIDHash+".json")); rerr == nil {
			var reg struct {
				ClientID     string `json:"clientId"`
				ClientSecret string `json:"clientSecret"`
			}
			if json.Unmarshal(regRaw, &reg) == nil {
				clientID = reg.ClientID
				clientSecret = reg.ClientSecret
			}
		}
	}
	exp, _ := time.Parse(time.RFC3339Nano, tok.ExpiresAt)
	region := tok.Region
	if region == "" {
		region = defaultRegion
	}
	return Credential{
		Source:       "aws-sso-cache",
		AccessToken:  strings.TrimSpace(tok.AccessToken),
		RefreshToken: strings.TrimSpace(tok.RefreshToken),
		ClientID:     strings.TrimSpace(clientID),
		ClientSecret: strings.TrimSpace(clientSecret),
		ProfileARN:   strings.TrimSpace(tok.ProfileARN),
		Region:       region,
		MachineID:    m.machineID,
		ExpiresAt:    exp,
	}, nil
}

func (m *Manager) loadFromProxyCache() (Credential, error) {
	raw, err := os.ReadFile(m.tokenCache)
	if err != nil {
		return Credential{}, err
	}
	var c Credential
	if err := json.Unmarshal(raw, &c); err != nil {
		return Credential{}, err
	}
	if c.AccessToken == "" {
		return Credential{}, errors.New("empty cached token")
	}
	c.Source = "proxy-cache"
	c.MachineID = m.machineID
	return c, nil
}

func (m *Manager) saveProxyCache(c Credential) error {
	if m.tokenCache == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.tokenCache), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(m.tokenCache, data, 0o600)
}

// writeBackToKiroCLISQLite mirrors a refreshed OIDC credential into the
// kiro-cli SQLite database so the CLI and this proxy keep one rotating refresh
// token instead of invalidating each other. The caller must hold m.mu. All
// failures, including database locks and read-only files, degrade to a warning
// and never fail the credential refresh itself.
func (m *Manager) writeBackToKiroCLISQLite(c Credential) {
	if !m.allowSQLiteWriteBack || m.sqlitePath == "" || strings.TrimSpace(c.AccessToken) == "" {
		return
	}
	if err := m.writeTokenToKiroCLISQLite(c); err != nil {
		log.Printf("[auth] warning: kiro-cli sqlite write-back skipped: %v", err)
	}
}

func (m *Manager) writeTokenToKiroCLISQLite(c Credential) error {
	info, err := os.Stat(m.sqlitePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // no kiro-cli database on this machine
		}
		return fmt.Errorf("stat sqlite path: %w", err)
	}
	if info.IsDir() {
		return errors.New("sqlite path is a directory")
	}
	probe, err := os.OpenFile(m.sqlitePath, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("sqlite file not writable: %w", err)
	}
	_ = probe.Close()

	dsn := fmt.Sprintf("file:%s?mode=rw&_pragma=busy_timeout(2000)", m.sqlitePath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open sqlite: %w", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), sqliteWriteBackLimit)
	defer cancel()

	var hasAuthKV int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'auth_kv'").Scan(&hasAuthKV); err != nil {
		return fmt.Errorf("inspect schema: %w", err)
	}
	if hasAuthKV == 0 {
		return nil // schema without auth_kv: nothing to persist
	}

	var raw string
	if err := db.QueryRowContext(ctx, "SELECT value FROM auth_kv WHERE key = ?", kiroTokenKVKey).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read token row: %w", err)
	}

	// Rewrite only the three token keys so CLI-owned fields (region,
	// start_url, oauth_flow, scopes, telemetry_generation, ...) survive.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return errors.New("decode token row: invalid JSON")
	}
	accessToken, err := json.Marshal(strings.TrimSpace(c.AccessToken))
	if err != nil {
		return err
	}
	fields["access_token"] = accessToken
	if refresh := strings.TrimSpace(c.RefreshToken); refresh != "" {
		refreshToken, err := json.Marshal(refresh)
		if err != nil {
			return err
		}
		fields["refresh_token"] = refreshToken
	}
	if !c.ExpiresAt.IsZero() {
		expiresAt, err := json.Marshal(c.ExpiresAt.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		fields["expires_at"] = expiresAt
	}
	updated, err := json.Marshal(fields)
	if err != nil {
		return err
	}

	res, err := db.ExecContext(ctx, "UPDATE auth_kv SET value = ? WHERE key = ?", string(updated), kiroTokenKVKey)
	if err != nil {
		return fmt.Errorf("update token row: %w", err)
	}
	if n, rerr := res.RowsAffected(); rerr == nil && n == 0 {
		return nil // row was removed between SELECT and UPDATE
	}
	return nil
}

func (m *Manager) tryKiroCLIRefresh(ctx context.Context) bool {
	cliPath, err := exec.LookPath("kiro-cli")
	if err != nil {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, cliPath, "whoami")
	return cmd.Run() == nil
}

func (m *Manager) refreshOIDC(ctx context.Context, base Credential) (Credential, error) {
	region := base.Region
	if region == "" {
		region = defaultRegion
	}
	payload := map[string]string{
		"clientId":     base.ClientID,
		"clientSecret": base.ClientSecret,
		"refreshToken": base.RefreshToken,
		"grantType":    "refresh_token",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Credential{}, err
	}
	url := fmt.Sprintf("https://oidc.%s.amazonaws.com/token", region)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Credential{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return Credential{}, fmt.Errorf("oidc refresh request: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return Credential{}, fmt.Errorf("oidc refresh HTTP %d", resp.StatusCode)
	}

	var result struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int    `json:"expiresIn"`
		ProfileARN   string `json:"profileArn"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return Credential{}, fmt.Errorf("decode oidc refresh response: %w", err)
	}
	if strings.TrimSpace(result.AccessToken) == "" {
		return Credential{}, errors.New("oidc refresh returned empty accessToken")
	}

	next := base
	next.Source = "proxy-cache"
	next.AccessToken = strings.TrimSpace(result.AccessToken)
	if strings.TrimSpace(result.RefreshToken) != "" {
		next.RefreshToken = strings.TrimSpace(result.RefreshToken)
	}
	if strings.TrimSpace(result.ProfileARN) != "" {
		next.ProfileARN = strings.TrimSpace(result.ProfileARN)
	}
	if result.ExpiresIn <= 0 {
		result.ExpiresIn = 3600
	}
	next.ExpiresAt = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	return next, nil
}

// ApplyRuntimeHeaders sets standard Kiro CodeWhisperer headers on an outgoing request.
func ApplyRuntimeHeaders(req *http.Request, cred Credential, streaming bool) {
	ver := CurrentIDEVersion()
	req.Header.Set("Authorization", "Bearer "+cred.AccessToken)
	req.Header.Set("x-amzn-codewhisperer-optout", "true")
	if streaming {
		req.Header.Set("x-amzn-kiro-agent-mode", "vibe")
		req.Header.Set("x-amz-user-agent", fmt.Sprintf("aws-sdk-js/1.0.34 KiroIDE-%s-%s", ver, cred.MachineID))
		req.Header.Set("User-Agent", fmt.Sprintf("aws-sdk-js/1.0.34 ua/2.1 os/%s lang/js md/nodejs#%s api/codewhispererstreaming#1.0.34 m/E KiroIDE-%s-%s", ideOSName, ideNodeVersion, ver, cred.MachineID))
		return
	}
	req.Header.Set("x-amz-user-agent", fmt.Sprintf("aws-sdk-js/1.0.0 KiroIDE-%s-%s", ver, cred.MachineID))
	req.Header.Set("User-Agent", fmt.Sprintf("aws-sdk-js/1.0.0 ua/2.1 os/%s lang/js md/nodejs#%s api/codewhispererruntime#1.0.0 m/N,E KiroIDE-%s-%s", ideOSName, ideNodeVersion, ver, cred.MachineID))
}
