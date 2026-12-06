package icloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
)

const (
	defaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3.1 Safari/605.1.15"
	appleWidgetKey   = "d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d"
)

var headerToSessionKey = map[string]string{
	"X-Apple-ID-Account-Country":   "account_country",
	"X-Apple-ID-Session-Id":        "session_id",
	"X-Apple-Auth-Attributes":      "auth_attributes",
	"X-Apple-Session-Token":        "session_token",
	"X-Apple-TwoSV-Trust-Token":    "trust_token",
	"X-Apple-TwoSV-Trust-Eligible": "trust_eligible",
	"X-Apple-OAuth-Grant-Code":     "grant_code",
	"X-Apple-I-Rscd":               "apple_rscd",
	"X-Apple-I-Ercd":               "apple_ercd",
	"scnt":                         "scnt",
}

// StoredCookie is a serializable HTTP cookie persisted to the session file.
type StoredCookie struct {
	Name     string    `json:"name"`
	Value    string    `json:"value"`
	Domain   string    `json:"domain"`
	Path     string    `json:"path"`
	Expires  time.Time `json:"expires,omitempty"`
	Secure   bool      `json:"secure,omitempty"`
	HttpOnly bool      `json:"http_only,omitempty"`
	HostOnly bool      `json:"host_only,omitempty"`
}

// PersistedSession holds saved cookies and Apple auth headers/tokens on disk (0600).
type PersistedSession struct {
	AppleID    string            `json:"apple_id,omitempty"`
	ClientID   string            `json:"client_id"`
	Generation string            `json:"generation,omitempty"`
	Data       map[string]string `json:"data"`
	Cookies    []StoredCookie    `json:"cookies"`
}

// Session wraps a thread-safe http.Client with a persistent domain-aware cookie jar and Apple auth headers.
type Session struct {
	mu             sync.RWMutex
	appleID        string
	sessionDir     string
	sessionPath    string
	clearGen           uint64
	cleared            bool
	hasPersisted       bool
	pendingRotation    bool
	deferPersistence   bool
	generation         string
	homeURL        string
	clientID       string
	data               map[string]string
	cookies            []StoredCookie
	httpClient         *http.Client
	noRedirHTTP        *http.Client
	allowTestEndpoints bool
}

var (
	nonWordRe     = regexp.MustCompile(`[^\w]`)
	sessionGenMu  sync.Mutex
	sessionDirGen = map[string]uint64{}
)

func normalizedSessionDir(sessionDir string) string {
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	if abs, err := filepath.Abs(sessionDir); err == nil {
		return abs
	}
	return filepath.Clean(sessionDir)
}

func getSessionClearGen(dir string) uint64 {
	sessionGenMu.Lock()
	defer sessionGenMu.Unlock()
	return sessionDirGen[dir]
}

func bumpSessionClearGen(dir string) {
	sessionGenMu.Lock()
	defer sessionGenMu.Unlock()
	sessionDirGen[dir]++
}

func sanitizeAccountName(appleID string) string {
	s := nonWordRe.ReplaceAllString(appleID, "")
	if s == "" {
		return "default"
	}
	return s
}

func accountHashPrefix(appleID string) string {
	norm := strings.ToLower(strings.TrimSpace(appleID))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:6])
}

// SessionFilePath returns the collision-resistant persisted session JSON file path for an Apple ID.
func SessionFilePath(sessionDir, appleID string) string {
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	return filepath.Join(sessionDir, fmt.Sprintf("%s-%s.session.json", sanitizeAccountName(appleID), accountHashPrefix(appleID)))
}

// ClearSessionCache removes cached iCloud session files and invalidates any in-flight sessions for sessionDir.
func ClearSessionCache(sessionDir string) error {
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	bumpSessionClearGen(normalizedSessionDir(sessionDir))
	if _, err := os.Stat(sessionDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return os.RemoveAll(sessionDir)
}

// HasCachedSession returns true if any cached Go session files exist in sessionDir.
func HasCachedSession(sessionDir string) bool {
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".session.json") {
			return true
		}
	}
	return false
}

// NewSession initializes a Session backed by disk persistence inside sessionDir.
func NewSession(appleID, sessionDir, homeURL string) (*Session, error) {
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	if _, err := config.EnsurePrivateDir(sessionDir); err != nil {
		return nil, err
	}
	normDir := normalizedSessionDir(sessionDir)
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	s := &Session{
		appleID:     strings.ToLower(strings.TrimSpace(appleID)),
		sessionDir:  normDir,
		sessionPath: SessionFilePath(sessionDir, appleID),
		clearGen:    getSessionClearGen(normDir),
		generation:  uuid.New().String(),
		homeURL:     homeURL,
		clientID:    strings.ToLower(uuid.New().String()),
		data:        make(map[string]string),
		noRedirHTTP: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	s.httpClient = &http.Client{
		Transport:     transport,
		CheckRedirect: s.checkRedirect,
	}
	s.load()
	return s, nil
}

func (s *Session) load() {
	raw, err := os.ReadFile(s.sessionPath)
	if err != nil {
		return
	}
	var ps PersistedSession
	if err := json.Unmarshal(raw, &ps); err != nil {
		return
	}
	// Never load a session file belonging to a different Apple ID (or missing attribution).
	if ps.AppleID != "" && !strings.EqualFold(ps.AppleID, s.appleID) {
		return
	}
	s.hasPersisted = true
	if ps.ClientID != "" {
		s.clientID = ps.ClientID
	}
	if ps.Generation != "" {
		s.generation = ps.Generation
	}
	if ps.Data != nil {
		s.data = ps.Data
	}
	if ps.Cookies != nil {
		s.cookies = ps.Cookies
	}
}

func (s *Session) saveLocked() error {
	if s.cleared || getSessionClearGen(s.sessionDir) != s.clearGen {
		s.cleared = true
		return nil
	}
	// Refuse to resurrect if the session directory was externally deleted.
	if _, err := os.Stat(filepath.Dir(s.sessionPath)); errors.Is(err, os.ErrNotExist) {
		s.cleared = true
		return nil
	}
	// Check on-disk session file to detect external logout or re-login by another process.
	// Skip the generation-mismatch check only when this session is explicitly claiming a new
	// rotated generation on its first real auth response.
	if !s.pendingRotation {
		if diskRaw, err := os.ReadFile(s.sessionPath); err == nil {
			var diskPS PersistedSession
			if json.Unmarshal(diskRaw, &diskPS) == nil {
				if diskPS.ClientID != "" && diskPS.ClientID != s.clientID {
					s.cleared = true
					return nil
				}
				if diskPS.Generation != "" && diskPS.Generation != s.generation {
					s.cleared = true
					return nil
				}
			}
		} else if errors.Is(err, os.ErrNotExist) && s.hasPersisted {
			// Our session file previously existed on disk and was removed externally (e.g. logout).
			s.cleared = true
			return nil
		}
	}
	ps := PersistedSession{
		AppleID:    s.appleID,
		ClientID:   s.clientID,
		Generation: s.generation,
		Data:       s.data,
		Cookies:    s.cookies,
	}
	raw, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.sessionPath + ".tmp-" + uuid.New().String()
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.sessionPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(s.sessionPath, 0o600)
	s.hasPersisted = true
	s.pendingRotation = false
	return nil
}

// PrepareNewGeneration stages a fresh session generation in memory and defers disk writes
// until CommitLogin is called after authentication completes. If login fails midway (e.g. HTTP 503
// after an initial bootstrap response), the previous cached session on disk remains untouched.
func (s *Session) PrepareNewGeneration() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.generation = uuid.New().String()
	s.pendingRotation = true
	s.deferPersistence = true
	s.cleared = false
	s.clearGen = getSessionClearGen(s.sessionDir)
	clear(s.data)
	s.cookies = nil
}

// CommitLogin atomically persists the staged login session and rotated generation to disk,
// fencing off any stale daemon holding a previous generation.
func (s *Session) CommitLogin() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.deferPersistence = false
	return s.saveLocked()
}

// ClientID returns the stable session client UUID.
func (s *Session) ClientID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.clientID
}

// GetData returns a stored session metadata value (e.g., session_token, trust_token, scnt).
func (s *Session) GetData(key string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data[key]
}

// GetCookie returns the first matching cookie value by name across stored cookies.
func (s *Session) GetCookie(name string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now()
	for _, c := range s.cookies {
		if c.Name == name && c.Value != "" {
			if !c.Expires.IsZero() && c.Expires.Before(now) {
				continue
			}
			return c.Value
		}
	}
	return ""
}

var (
	trustedAppleAuthSuffixes = []string{
		"apple.com",
		"icloud.com",
		"icloud.com.cn",
	}
	trustedAppleTransferSuffixes = []string{
		"icloud.com",
		"icloud.com.cn",
		"icloud-content.com",
		"icloud-content.com.cn",
		"apple.com",
		"apple-cloudkit.com",
		"apple-cloudkit.com.cn",
		"cdn-apple.com",
		"mzstatic.com",
	}
)

func isAllowedHostSuffix(host string, suffixes []string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || net.ParseIP(h) != nil {
		return false
	}
	for _, sfx := range suffixes {
		if h == sfx || strings.HasSuffix(h, "."+sfx) {
			return true
		}
	}
	return false
}

func isTrustedAppleAuthHost(host string) bool {
	return isAllowedHostSuffix(host, trustedAppleAuthSuffixes)
}

func isTrustedAppleTransferHost(host string) bool {
	return isAllowedHostSuffix(host, trustedAppleTransferSuffixes)
}

// readBoundedBody reads at most limit bytes from r, failing if the stream exceeds limit.
func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return io.ReadAll(r)
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("HTTP response body exceeded %d byte safety limit", limit)
	}
	return data, nil
}

func cookieDomainAllowed(respHost, cookieDomain string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(respHost), "."))
	cd := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(cookieDomain), "."), "."))
	if h == "" || cd == "" {
		return false
	}
	if h == cd {
		return true
	}
	// Reject bare TLDs (e.g., "com") and IP literals for domain-wide cookies.
	if net.ParseIP(h) != nil || !strings.Contains(cd, ".") {
		return false
	}
	return strings.HasSuffix(h, "."+cd)
}

func domainMatches(host, cookieDomain string, hostOnly bool) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	cd := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(cookieDomain, "."), "."))
	if cd == "" {
		return false
	}
	if host == cd {
		return true
	}
	if hostOnly {
		return false
	}
	return strings.HasSuffix(host, "."+cd)
}

func (s *Session) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if !s.allowTestEndpoints && !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("refusing non-HTTPS redirect to host %q", req.URL.Hostname())
	}
	if !s.allowTestEndpoints && !isTrustedAppleTransferHost(req.URL.Hostname()) {
		return fmt.Errorf("refusing redirect to untrusted host %q", req.URL.Hostname())
	}
	// Always re-evaluate cookies for the redirect target instead of forwarding stale Cookie headers.
	req.Header.Del("Cookie")
	if len(via) > 0 {
		prevHost := via[len(via)-1].URL.Hostname()
		if !strings.EqualFold(req.URL.Hostname(), prevHost) {
			for _, h := range []string{
				"Authorization",
				"Origin",
				"Referer",
				"scnt",
				"X-Apple-ID-Session-Id",
				"X-Apple-Auth-Attributes",
				"X-Apple-Session-Token",
				"X-Apple-TwoSV-Trust-Token",
				"X-Apple-OAuth-Grant-Code",
			} {
				req.Header.Del(h)
			}
		}
	}
	s.attachCookies(req)
	return nil
}

func pathMatches(reqPath, cookiePath string) bool {
	if cookiePath == "" || cookiePath == "/" {
		return true
	}
	if reqPath == "" {
		reqPath = "/"
	}
	if reqPath == cookiePath {
		return true
	}
	if strings.HasPrefix(reqPath, cookiePath) {
		return strings.HasSuffix(cookiePath, "/") || reqPath[len(cookiePath)] == '/'
	}
	return false
}

func (s *Session) attachCookies(req *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	host := req.URL.Hostname()
	reqPath := req.URL.Path
	isHTTPS := strings.EqualFold(req.URL.Scheme, "https")
	now := time.Now()

	for _, c := range s.cookies {
		if !c.Expires.IsZero() && c.Expires.Before(now) {
			continue
		}
		if c.Secure && !isHTTPS {
			continue
		}
		if !domainMatches(host, c.Domain, c.HostOnly) || !pathMatches(reqPath, c.Path) {
			continue
		}
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
}

func (s *Session) absorbResponse(respURL *url.URL, resp *http.Response) {
	s.mu.Lock()
	defer s.mu.Unlock()

	respHost := ""
	if respURL != nil {
		respHost = respURL.Hostname()
	}

	changed := false
	if s.allowTestEndpoints || isTrustedAppleAuthHost(respHost) {
		for headerName, sessionKey := range headerToSessionKey {
			if val := resp.Header.Get(headerName); val != "" {
				if s.data[sessionKey] != val {
					s.data[sessionKey] = val
					changed = true
				}
			}
		}
	}

	now := time.Now()
	for _, rc := range resp.Cookies() {
		hostOnly := strings.TrimSpace(rc.Domain) == ""
		var domain string
		if hostOnly {
			domain = strings.ToLower(strings.TrimSuffix(respHost, "."))
		} else {
			domain = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(rc.Domain), "."), "."))
			if !cookieDomainAllowed(respHost, domain) {
				continue
			}
		}
		if domain == "" {
			continue
		}
		cPath := rc.Path
		if cPath == "" {
			cPath = "/"
		}

		expired := rc.MaxAge < 0 || (!rc.Expires.IsZero() && rc.Expires.Before(now))
		var expires time.Time
		if rc.MaxAge > 0 {
			expires = now.Add(time.Duration(rc.MaxAge) * time.Second)
		} else if !rc.Expires.IsZero() {
			expires = rc.Expires
		}

		idx := -1
		for i, existing := range s.cookies {
			if existing.Name == rc.Name && strings.EqualFold(existing.Domain, domain) && existing.Path == cPath && existing.HostOnly == hostOnly {
				idx = i
				break
			}
		}

		if expired {
			if idx >= 0 {
				s.cookies = append(s.cookies[:idx], s.cookies[idx+1:]...)
				changed = true
			}
			continue
		}

		sc := StoredCookie{
			Name:     rc.Name,
			Value:    rc.Value,
			Domain:   domain,
			Path:     cPath,
			Expires:  expires,
			Secure:   rc.Secure,
			HttpOnly: rc.HttpOnly,
			HostOnly: hostOnly,
		}
		if idx >= 0 {
			s.cookies[idx] = sc
		} else {
			s.cookies = append(s.cookies, sc)
		}
		changed = true
	}

	if changed && !s.deferPersistence {
		_ = s.saveLocked()
	}
}

// RequestOptions configures a Session HTTP call.
type RequestOptions struct {
	Params         map[string]string
	Headers        map[string]string
	JSONBody       any
	RawBody        io.Reader
	ContentType    string
	AllowRedirects bool
	Timeout        time.Duration
}

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// Do performs an HTTP request, attaches default iCloud headers and cookies, and persists updated cookies/headers.
func (s *Session) Do(ctx context.Context, method, rawURL string, opts RequestOptions) (*http.Response, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if !s.allowTestEndpoints && !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("refusing non-HTTPS request to host %q", u.Hostname())
	}
	if len(opts.Params) > 0 {
		q := u.Query()
		for k, v := range opts.Params {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
	}

	var body io.Reader = opts.RawBody
	contentType := opts.ContentType
	if opts.JSONBody != nil {
		encoded, err := json.Marshal(opts.JSONBody)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
		if contentType == "" {
			contentType = "application/json"
		}
	}

	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Origin", s.homeURL)
	req.Header.Set("Referer", s.homeURL+"/")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range opts.Headers {
		req.Header.Set(k, v)
	}
	s.attachCookies(req)

	client := s.httpClient
	if !opts.AllowRedirects {
		client = s.noRedirHTTP
	}

	resp, err := client.Do(req)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		// net/http includes the full URL (including upload credentials) in
		// transport errors. Only expose the host in logs and sync history.
		var reqErr *url.Error
		if errors.As(err, &reqErr) {
			return nil, &url.Error{Op: reqErr.Op, URL: u.Hostname(), Err: reqErr.Err}
		}
		return nil, err
	}
	if cancel != nil {
		resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel}
	}
	respURL := u
	if resp.Request != nil && resp.Request.URL != nil {
		respURL = resp.Request.URL
	}
	s.absorbResponse(respURL, resp)
	return resp, nil
}

// DoStream performs a streaming HTTP request (e.g., file download) without canceling the context on return.
func (s *Session) DoStream(ctx context.Context, method, rawURL string, opts RequestOptions) (*http.Response, error) {
	opts.Timeout = 0
	return s.Do(ctx, method, rawURL, opts)
}

// Is1PasswordAvailable returns true if the 1Password CLI (`op`) is installed on PATH.
func Is1PasswordAvailable() bool {
	_, err := exec.LookPath("op")
	return err == nil
}

// ReadPasswordFrom1Password fetches the Apple ID password on-demand via `op read <op://...>`.
func ReadPasswordFrom1Password(ctx context.Context, passwordRef string) (string, error) {
	ref := strings.TrimSpace(passwordRef)
	if !strings.HasPrefix(ref, "op://") {
		return "", fmt.Errorf("%w: password_ref must be a 1Password secret reference starting with 'op://'", models.ErrICloudSync)
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: password_ref contains invalid control characters", models.ErrICloudSync)
		}
	}
	opBin, err := exec.LookPath("op")
	if err != nil {
		return "", fmt.Errorf("%w: 1Password CLI ('op') not found on PATH; install 1Password CLI or use --prompt-password", models.ErrICloudSync)
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, opBin, "read", "--no-newline", "--", ref)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("%w: timed out waiting for 1Password CLI ('op read') authorization", models.ErrICloudSync)
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return "", fmt.Errorf("%w: 1Password CLI failed to read %q: %s", models.ErrICloudSync, ref, errMsg)
	}
	password := strings.TrimRight(stdout.String(), "\r\n")
	if password == "" {
		return "", fmt.Errorf("%w: 1Password secret at %q was empty", models.ErrICloudSync, ref)
	}
	return password, nil
}
