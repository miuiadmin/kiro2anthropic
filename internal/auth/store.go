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
	"runtime"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	refreshSkew            = 5 * time.Minute
	minForceRefreshEvery   = 5 * time.Second
	defaultRegion          = "us-east-1"
	fallbackIDEVersion     = "2.3.0"
	ideVersionRefreshEvery = 6 * time.Hour
	ideNodeVersion         = "22.22.0"
	kiroTokenKVKey         = "kirocli:odic:token"
	sqliteWriteBackLimit   = 2 * time.Second

	// Profile ARN placeholders the official Kiro IDE sends for accounts that
	// have no Enterprise profile of their own.
	KiroBuilderIDProfileARN = "arn:aws:codewhisperer:us-east-1:638616132270:profile/AAAACCCCXXXX"
	KiroSocialProfileARN    = "arn:aws:codewhisperer:us-east-1:699475941385:profile/EHGA3GRVQMUK"

	// Kiro release metadata mirrors the IDE download tree; the Linux build is
	// always published, the platform-specific builds are probed first.
	ideVersionMetadataLinuxURL = "https://prod.download.desktop.kiro.dev/stable/metadata-linux-x64-stable.json"
	ideVersionMetadataMacURL   = "https://prod.download.desktop.kiro.dev/stable/metadata-darwin-arm64-stable.json"
)

// ideOSName is the OS fingerprint the official Kiro IDE reports in its
// User-Agent headers.
var ideOSName = OSName()

// OSName maps runtime.GOOS onto the OS names used by Kiro/CodeWhisperer
// User-Agent fingerprints (darwin -> macos, linux -> linux, windows ->
// windows). Any other platform is passed through unchanged.
func OSName() string {
	switch runtime.GOOS {
	case "darwin":
		return "macos"
	case "linux":
		return "linux"
	case "windows":
		return "windows"
	default:
		return runtime.GOOS
	}
}

// ideVersionMetadataURLs returns the release metadata endpoints to try for this
// platform, most specific first. A platform-specific endpoint that is missing or
// unreachable falls back to the Linux build rather than failing the lookup.
func ideVersionMetadataURLs() []string {
	if runtime.GOOS == "darwin" {
		return []string{ideVersionMetadataMacURL, ideVersionMetadataLinuxURL}
	}
	return []string{ideVersionMetadataLinuxURL}
}

var ideVersionState struct {
	sync.Mutex
	value     string
	fetchedAt time.Time
	inFlight  bool
}

// decodeCurrentRelease reads the IDE version out of the desktop metadata
// document. The body is capped at 1 MiB: it comes from a public CDN, and a
// misbehaving mirror must not be able to stream unbounded data into this
// process. A malformed or oversized document yields "", leaving the caller's
// fallback in place.
func decodeCurrentRelease(body io.Reader) string {
	var doc struct {
		Version string `json:"currentRelease"`
	}
	if err := json.NewDecoder(io.LimitReader(body, 1<<20)).Decode(&doc); err != nil {
		return ""
	}
	return strings.TrimSpace(doc.Version)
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
	client := &http.Client{Timeout: 10 * time.Second}
	for _, metadataURL := range ideVersionMetadataURLs() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
		if err != nil {
			cancel()
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		if resp.StatusCode == http.StatusOK {
			version = decodeCurrentRelease(resp.Body)
		}
		resp.Body.Close()
		cancel()
		if version != "" {
			break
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
	// Provider and AuthMethod describe how the credential was obtained
	// (for example "BuilderId", "IdC" or "Social"). They are optional hints
	// used to pick the official IDE profile ARN fallback.
	Provider   string `json:",omitempty"`
	AuthMethod string `json:",omitempty"`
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

// EffectiveProfileARN returns the profile ARN sent to the Kiro upstream. A real
// profile ARN always wins; when the account has none, the official IDE
// placeholder ARN of its login type is used instead. Unknown login types keep
// the ARN empty so the caller can omit the field entirely.
func (c Credential) EffectiveProfileARN() string {
	if arn := strings.TrimSpace(c.ProfileARN); arn != "" {
		return arn
	}
	loginKind := strings.ToLower(strings.TrimSpace(c.Provider + " " + c.AuthMethod))
	switch {
	case strings.Contains(loginKind, "social"),
		strings.Contains(loginKind, "github"),
		strings.Contains(loginKind, "google"):
		return KiroSocialProfileARN
	case strings.Contains(loginKind, "builderid"),
		strings.Contains(loginKind, "builder-id"),
		strings.Contains(loginKind, "builder_id"),
		strings.Contains(loginKind, "idc"),
		strings.Contains(loginKind, "iam"),
		strings.Contains(loginKind, "sso"),
		strings.Contains(loginKind, "enterprise"):
		return KiroBuilderIDProfileARN
	default:
		return ""
	}
}

// DataRegion returns the region used for Kiro data-plane endpoints. Enterprise
// profiles only answer on the region embedded in their ARN, so it wins over the
// credential region; us-east-1 is the final fallback. Token refresh keeps using
// Credential.Region.
func (c Credential) DataRegion() string {
	if region := profileARNRegion(c.ProfileARN); region != "" {
		return region
	}
	if region := strings.TrimSpace(c.Region); region != "" {
		return region
	}
	return defaultRegion
}

// profileARNRegion extracts the region from an ARN shaped like
// arn:<partition>:codewhisperer:<region>:<account>:profile/<id>. Anything else,
// including a resource that is not a profile, yields "".
func profileARNRegion(arn string) string {
	fields := strings.Split(strings.TrimSpace(arn), ":")
	const want = 6
	if len(fields) != want || fields[0] != "arn" || fields[2] != "codewhisperer" {
		return ""
	}
	// The partition, region and account segments must each carry a value.
	for _, i := range []int{1, 3, 4} {
		if fields[i] == "" {
			return ""
		}
	}
	if id, ok := strings.CutPrefix(fields[5], "profile/"); !ok || id == "" {
		return ""
	}
	return fields[3]
}

// CredentialSource supplies the Kiro credentials used for upstream requests.
type CredentialSource interface {
	Get(ctx context.Context) (Credential, error)
	ForceRefresh(ctx context.Context) (Credential, error)
}

// Manager loads credentials from local kiro-cli SQLite (preferred) or
// ~/.aws/sso/cache/kiro-auth-token.json, and automatically refreshes them
// before expiry or on upstream 401.
type Manager struct {
	mu           sync.Mutex
	netMu        sync.Mutex
	sqlitePath   string
	ssoCacheDir  string
	tokenCache   string
	httpClient   *http.Client
	oidcEndpoint string
	current      Credential
	machineID    string
	lastLoadedAt time.Time
	lastOIDCErr  error

	// forceRefreshAt is the last successful forced refresh; duplicate forced
	// refreshes inside minForceRefreshEvery reuse the credential we already have.
	forceRefreshAt time.Time
	// inflight is set while a refresh is running and is closed when the result
	// is published, so concurrent callers wait on the same OIDC rotation.
	inflight       chan struct{}
	inflightResult refreshResult

	allowSQLiteWriteBack bool
}

type refreshResult struct {
	cred Credential
	err  error
}

// Options configures credential discovery, OIDC refresh endpoints, and optional
// SQLite write-back.
type Options struct {
	SQLitePath  string
	SSOCacheDir string
	TokenCache  string
	// DisableSQLiteWriteBack opts out of writing refreshed tokens back into the
	// kiro-cli SQLite database. Write-back is enabled by default, so the zero
	// value means "write back" and this flag is the only way to turn it off.
	DisableSQLiteWriteBack bool
	// HTTPClient overrides the client used for OIDC token refreshes.
	HTTPClient *http.Client
	// OIDCEndpoint overrides the full OIDC token endpoint URL, which is handy
	// for tests. Empty keeps https://oidc.<region>.amazonaws.com/token.
	OIDCEndpoint string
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
		opts.TokenCache = filepath.Join(home, ".cache", "kiro2anthropic", "token.json")
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte("kiro2anthropic:" + host + ":" + home))
	return &Manager{
		sqlitePath:           opts.SQLitePath,
		ssoCacheDir:          opts.SSOCacheDir,
		tokenCache:           opts.TokenCache,
		httpClient:           httpClient,
		oidcEndpoint:         strings.TrimSpace(opts.OIDCEndpoint),
		machineID:            hex.EncodeToString(sum[:16]),
		allowSQLiteWriteBack: !opts.DisableSQLiteWriteBack,
	}
}

// SetOIDCEndpoint overrides the OIDC token endpoint used for refreshes. An
// empty value restores the region-derived default.
func (m *Manager) SetOIDCEndpoint(endpoint string) {
	m.netMu.Lock()
	defer m.netMu.Unlock()
	m.oidcEndpoint = strings.TrimSpace(endpoint)
}

// SetHTTPClient overrides the HTTP client used for OIDC token refreshes.
func (m *Manager) SetHTTPClient(client *http.Client) {
	if client == nil {
		return
	}
	m.netMu.Lock()
	defer m.netMu.Unlock()
	m.httpClient = client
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
	return m.credential(ctx, false)
}

// ForceRefresh reloads from disk and refreshes the token (used after upstream
// 401). Concurrent calls share one refresh, and calls within the minimum
// refresh interval reuse the credential already in hand.
func (m *Manager) ForceRefresh(ctx context.Context) (Credential, error) {
	return m.credential(ctx, true)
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

// credential returns a usable credential while coalescing concurrent refreshes.
// Only one caller performs the OIDC network round-trip; everyone else waits on
// the in-flight result channel with the lock released so requests never queue
// behind a slow token endpoint.
func (m *Manager) credential(ctx context.Context, force bool) (Credential, error) {
	m.mu.Lock()

	if force {
		if !m.forceRefreshAt.IsZero() && time.Since(m.forceRefreshAt) < minForceRefreshEvery {
			cred := m.current
			m.mu.Unlock()
			return cred, nil
		}
	} else if m.current.ValidFor(refreshSkew) {
		cred := m.current
		m.mu.Unlock()
		return cred, nil
	}

	if wait := m.inflight; wait != nil {
		startToken, startExpiry := m.current.AccessToken, m.current.ExpiresAt
		m.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return Credential{}, ctx.Err()
		}
		m.mu.Lock()
		current := m.current
		result := m.inflightResult
		m.mu.Unlock()
		// The credential changed while we waited, so the in-flight refresh
		// already did the work: reuse it instead of rotating the token again.
		if current.AccessToken != startToken || !current.ExpiresAt.Equal(startExpiry) {
			return current, nil
		}
		if result.err != nil {
			return Credential{}, result.err
		}
		return result.cred, nil
	}

	done := make(chan struct{})
	m.inflight = done
	m.mu.Unlock()

	result := m.performRefresh(ctx, force)

	m.mu.Lock()
	m.inflightResult = result
	if result.err == nil {
		m.current = result.cred
		m.lastLoadedAt = time.Now()
		if force {
			m.forceRefreshAt = time.Now()
		}
		_ = m.saveProxyCache(result.cred)
		m.writeBackToKiroCLISQLite(result.cred)
	}
	m.inflight = nil
	close(done)
	m.mu.Unlock()

	if result.err != nil {
		return Credential{}, result.err
	}
	return result.cred, nil
}

// performRefresh does the disk re-read and OIDC round-trip without holding
// m.mu; the caller publishes the result through the in-flight channel.
func (m *Manager) performRefresh(ctx context.Context, force bool) refreshResult {
	m.mu.Lock()
	current := m.current
	m.mu.Unlock()

	// 1. Read the newest credentials from local kiro-cli SQLite / caches.
	loaded, loadErr := m.loadBestFromDisk()
	if loadErr == nil {
		if current.ProfileARN != "" && loaded.ProfileARN == "" {
			loaded.ProfileARN = current.ProfileARN
		}
		if !force && loaded.ValidFor(refreshSkew) {
			return refreshResult{cred: loaded}
		}
		if loaded.RefreshToken != "" {
			current = loaded
		}
	} else if current.RefreshToken == "" {
		return refreshResult{err: fmt.Errorf("load local kiro credentials: %w", loadErr)}
	}

	if current.ValidFor(0) && !force {
		return refreshResult{cred: current}
	}

	// 2. Refresh through AWS SSO OIDC directly. This is the fast path (~200ms)
	// and avoids blocking on the kiro-cli binary.
	if current.RefreshToken != "" && current.ClientID != "" && current.ClientSecret != "" {
		if refreshed, err := m.refreshOIDC(ctx, current); err == nil {
			return refreshResult{cred: refreshed}
		} else {
			m.setLastOIDCError(err)
		}
	}

	// 3. Fall back to letting kiro-cli refresh its own SQLite state, then reload.
	// Only on the failure path, so the normal request never waits for the CLI.
	if m.tryKiroCLIRefresh(ctx) {
		if reloaded, err := m.loadFromKiroCLISQLite(); err == nil && reloaded.ValidFor(time.Minute) {
			if !force || reloaded.AccessToken != current.AccessToken {
				return refreshResult{cred: reloaded}
			}
		}
	}

	if current.ValidFor(0) {
		return refreshResult{cred: current}
	}
	if err := m.lastOIDCError(); err != nil {
		return refreshResult{err: fmt.Errorf("refresh kiro token: %w", err)}
	}
	return refreshResult{err: errors.New("kiro token expired and no refresh path succeeded")}
}

func (m *Manager) setLastOIDCError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastOIDCErr = err
}

func (m *Manager) lastOIDCError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastOIDCErr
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
	var fallbackARN, fallbackProvider, fallbackAuthMethod string
	for _, c := range candidates {
		if c.ProfileARN != "" && fallbackARN == "" {
			fallbackARN = c.ProfileARN
		}
		if c.Provider != "" && fallbackProvider == "" {
			fallbackProvider = c.Provider
		}
		if c.AuthMethod != "" && fallbackAuthMethod == "" {
			fallbackAuthMethod = c.AuthMethod
		}
		if c.ExpiresAt.After(best.ExpiresAt) {
			best = c
		}
	}
	if best.ProfileARN == "" {
		best.ProfileARN = fallbackARN
	}
	if best.Provider == "" {
		best.Provider = fallbackProvider
	}
	if best.AuthMethod == "" {
		best.AuthMethod = fallbackAuthMethod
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
		AccessToken   string `json:"access_token"`
		RefreshToken  string `json:"refresh_token"`
		ExpiresAt     string `json:"expires_at"`
		Region        string `json:"region"`
		StartURL      string `json:"start_url"`
		AuthMethod    string `json:"authMethod"`
		AuthMethodAlt string `json:"auth_method"`
		Provider      string `json:"provider"`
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
		Provider:     strings.TrimSpace(tok.Provider),
		AuthMethod:   firstNonEmpty(tok.AuthMethod, tok.AuthMethodAlt),
	}, nil
}

func (m *Manager) loadFromAWSSSOCache() (Credential, error) {
	tokFile := filepath.Join(m.ssoCacheDir, "kiro-auth-token.json")
	raw, err := os.ReadFile(tokFile)
	if err != nil {
		return Credential{}, err
	}
	var tok struct {
		AccessToken   string `json:"accessToken"`
		RefreshToken  string `json:"refreshToken"`
		ExpiresAt     string `json:"expiresAt"`
		ClientIDHash  string `json:"clientIdHash"`
		ProfileARN    string `json:"profileArn"`
		Region        string `json:"region"`
		AuthMethod    string `json:"authMethod"`
		AuthMethodAlt string `json:"auth_method"`
		Provider      string `json:"provider"`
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
		Provider:     strings.TrimSpace(tok.Provider),
		AuthMethod:   firstNonEmpty(tok.AuthMethod, tok.AuthMethodAlt),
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

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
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

// oidcURL returns the token endpoint for the given region, honouring an
// injected endpoint override.
func (m *Manager) oidcURL(region string) string {
	m.netMu.Lock()
	endpoint := m.oidcEndpoint
	m.netMu.Unlock()
	if endpoint != "" {
		return endpoint
	}
	return fmt.Sprintf("https://oidc.%s.amazonaws.com/token", region)
}

// oidcClient returns the HTTP client used for token refreshes.
func (m *Manager) oidcClient() *http.Client {
	m.netMu.Lock()
	defer m.netMu.Unlock()
	if m.httpClient != nil {
		return m.httpClient
	}
	return http.DefaultClient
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
	url := m.oidcURL(region)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Credential{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.oidcClient().Do(req)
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
