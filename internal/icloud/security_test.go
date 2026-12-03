package icloud

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpo/icloud-sync/internal/engine"
	"github.com/jpo/icloud-sync/internal/ignore"
	"github.com/jpo/icloud-sync/internal/models"
)

func TestSecurityPathSegmentFiltering(t *testing.T) {
	badNames := []string{
		"",
		".",
		"..",
		"a/b",
		`a\b`,
		"bad\x00name",
		"ansi\x1b[31mred",
		"line\nbreak",
	}
	for _, name := range badNames {
		if isSafePathSegment(name) {
			t.Errorf("isSafePathSegment(%q) = true, want false", name)
		}
	}
	goodNames := []string{
		"report.pdf",
		".hidden",
		"..leading-dots",
		"name with spaces (1).txt",
		"résumé-日本語.docx",
	}
	for _, name := range goodNames {
		if !isSafePathSegment(name) {
			t.Errorf("isSafePathSegment(%q) = false, want true", name)
		}
	}

	// Verify DriveAdapter filters out "..", ".", drivewsid fallback "..", and traversal via extension
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"drivewsid": "FOLDER::com.apple.CloudDocs::root",
				"type":      "FOLDER",
				"items": []map[string]any{
					{"drivewsid": "FILE::com.apple.CloudDocs::1", "name": "..", "type": "FILE"},
					{"drivewsid": "..", "name": "", "type": "FILE"},
					{"drivewsid": "FILE::com.apple.CloudDocs::2", "name": ".", "type": "FILE"},
					{"drivewsid": "FILE::com.apple.CloudDocs::3", "name": "evil", "extension": "../pwn", "type": "FILE"},
					{"drivewsid": "FILE::com.apple.CloudDocs::4", "name": "safe", "extension": "txt", "type": "FILE"},
				},
			},
		})
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	items, err := adapter.ListRootEntries(context.Background(), ignore.New(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected only 1 safe entry, got %d: %+v", len(items), items)
	}
	if _, ok := items["safe.txt"]; !ok {
		t.Fatalf("missing safe.txt in %+v", items)
	}
}

func TestSecuritySessionHTTPSRedirectsAndCookies(t *testing.T) {
	sessDir := t.TempDir()
	s, err := NewSession("alice@icloud.com", sessDir, "https://www.icloud.com")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Production Session rejects plain http://
	if _, err := s.Do(context.Background(), http.MethodGet, "http://setup.icloud.com/test", RequestOptions{}); err == nil {
		t.Fatal("expected error for plain http:// request on production Session")
	}

	// 2. HTTPS -> HTTP redirect downgrade is rejected
	origReq, _ := http.NewRequest(http.MethodGet, "https://setup.icloud.com/start", nil)
	downgradeReq, _ := http.NewRequest(http.MethodGet, "http://setup.icloud.com/downgrade", nil)
	if err := s.checkRedirect(downgradeReq, []*http.Request{origReq}); err == nil {
		t.Fatal("expected error on https -> http redirect downgrade")
	}

	// 3. Cross-host redirect strips Apple auth headers and stale Cookie headers
	crossReq, _ := http.NewRequest(http.MethodGet, "https://cvws.icloud-content.com/asset", nil)
	crossReq.Header.Set("Cookie", "X-APPLE-WEBAUTH-TOKEN=secret")
	crossReq.Header.Set("X-Apple-Session-Token", "secret-tok")
	crossReq.Header.Set("scnt", "secret-scnt")
	if err := s.checkRedirect(crossReq, []*http.Request{origReq}); err != nil {
		t.Fatalf("unexpected redirect error: %v", err)
	}
	if crossReq.Header.Get("X-Apple-Session-Token") != "" || crossReq.Header.Get("scnt") != "" || crossReq.Header.Get("Cookie") != "" {
		t.Fatalf("sensitive headers leaked across host redirect: %+v", crossReq.Header)
	}

	// 4. Cookie-tossing from untrusted host is dropped, and auth headers from untrusted host are ignored
	evilURL, _ := url.Parse("https://evil.example.com/dl")
	evilResp := &http.Response{
		Header: http.Header{
			"X-Apple-Session-Token": {"stolen-or-injected"},
			"Set-Cookie": {
				"X-APPLE-WEBAUTH-TOKEN=forged; Domain=.icloud.com; Path=/",
				"LOCAL_ONLY=1; Path=/",
			},
		},
	}
	s.absorbResponse(evilURL, evilResp)
	if s.GetData("session_token") != "" {
		t.Fatalf("untrusted host injected session_token: %q", s.GetData("session_token"))
	}
	if s.GetCookie("X-APPLE-WEBAUTH-TOKEN") != "" {
		t.Fatalf("untrusted host tossed cookie for .icloud.com")
	}

	// 5. Host-only cookie must NOT be sent to subdomains
	idmsaURL, _ := url.Parse("https://idmsa.apple.com/appleauth/auth")
	s.absorbResponse(idmsaURL, &http.Response{
		Header: http.Header{
			"Set-Cookie": {"HOST_ONLY=abc; Path=/; Secure"},
		},
	})
	subReq, _ := http.NewRequest(http.MethodGet, "https://sub.idmsa.apple.com/test", nil)
	s.attachCookies(subReq)
	if subReq.Header.Get("Cookie") != "" {
		t.Fatalf("host-only cookie leaked to subdomain: %q", subReq.Header.Get("Cookie"))
	}
	exactReq, _ := http.NewRequest(http.MethodGet, "https://idmsa.apple.com/test", nil)
	s.attachCookies(exactReq)
	if !strings.Contains(exactReq.Header.Get("Cookie"), "HOST_ONLY=abc") {
		t.Fatalf("host-only cookie not sent to exact host: %q", exactReq.Header.Get("Cookie"))
	}
}

func TestSecurityTransferURLValidation(t *testing.T) {
	client, err := NewClient("alice@icloud.com", t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	adapter := &DriveAdapter{Client: client}

	allowed := []string{
		"https://cvws.icloud-content.com/B/abc/file.bin",
		"https://p62-content.icloud.com/upload",
		"https://p62-docws.icloud.com.cn/ws/test",
		"https://gateway.icloud.com/file",
	}
	for _, u := range allowed {
		if err := adapter.validateTransferURL(u); err != nil {
			t.Errorf("validateTransferURL(%q) failed unexpectedly: %v", u, err)
		}
	}

	rejected := []string{
		"http://cvws.icloud-content.com/B/abc",
		"https://evil.com/steal",
		"https://icloud.com.evil.com/steal",
		"https://127.0.0.1/ssrf",
		"http://169.254.169.254/latest/meta-data/",
		"file:///etc/passwd",
	}
	for _, u := range rejected {
		if err := adapter.validateTransferURL(u); err == nil {
			t.Errorf("validateTransferURL(%q) succeeded, want error", u)
		}
	}
}

func TestSecuritySRPBounds(t *testing.T) {
	salt := []byte("0123456789abcdef")
	if _, err := EncodeSRPPassword("pw", []byte("short"), 20000, SRPProtocolS2K); err == nil {
		t.Error("expected error for short salt")
	}
	if _, err := EncodeSRPPassword("pw", salt, 0, SRPProtocolS2K); err == nil {
		t.Error("expected error for 0 iterations")
	}
	if _, err := EncodeSRPPassword("pw", salt, 500, SRPProtocolS2K); err == nil {
		t.Error("expected error for iterations < 1000")
	}
	if _, err := EncodeSRPPassword("pw", salt, 2_000_000, SRPProtocolS2K); err == nil {
		t.Error("expected error for iterations > 1_000_000")
	}
}

func TestSecurityDownloadStreamEnforcesMaxBytes(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"drivewsid": "FOLDER::com.apple.CloudDocs::root",
					"type":      "FOLDER",
					"items": []map[string]any{
						{
							"drivewsid": "FILE::com.apple.CloudDocs::f1",
							"docwsid":   "f1",
							"name":      "lying",
							"extension": "bin",
							"type":      "FILE",
							"size":      5, // claims 5 bytes in metadata
							"zone":      "com.apple.CloudDocs",
						},
					},
				},
			})
		case "/ws/com.apple.CloudDocs/download/by_id":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data_token": map[string]any{"url": srv.URL + "/blob"},
			})
		case "/blob":
			// Streams 100 bytes despite metadata claiming 5!
			_, _ = w.Write([]byte(strings.Repeat("A", 100)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	destDir := t.TempDir()
	dest := filepath.Join(destDir, "lying.bin")
	limit := int64(20)
	ctx := engine.WithMaxDownloadBytes(context.Background(), &limit)

	err := adapter.DownloadFile(ctx, models.RemoteItem{RelPath: "lying.bin", ItemType: models.ItemTypeFile}, dest)
	if err == nil {
		t.Fatal("expected error when downloaded stream exceeded max_file_size_mb limit")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("oversized file should not exist at dest: %v", statErr)
	}
	entries, _ := os.ReadDir(destDir)
	if len(entries) != 0 {
		t.Fatalf("expected temp file to be cleaned up, found %d entries", len(entries))
	}
}

func TestRecoverFromTrashDetectsHTTP200ItemRejection(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{{"drivewsid": "FILE::com.apple.CloudDocs::f1", "status": "CONFLICT"}},
		})
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	if err := adapter.recoverFromTrash(context.Background(), "FILE::com.apple.CloudDocs::f1", "e1-trashed"); err == nil {
		t.Fatal("expected recoverFromTrash to fail on HTTP 200 item-level CONFLICT status")
	}
}

func TestPlainLoginGenerationRotationBlocksStaleDaemon(t *testing.T) {
	sessDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Apple-Session-Token", r.URL.Query().Get("tok"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Daemon loads/saves initial session (gen1).
	sOld, err := NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	AllowTestHTTPForSession(sOld)
	r1, _ := sOld.Do(context.Background(), http.MethodGet, srv.URL+"?tok=tok-old", RequestOptions{})
	_ = r1.Body.Close()

	// Plain login (WITHOUT ClearSessionCache) loads existing session, then srpLogin calls RotateGeneration().
	sNew, err := NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	AllowTestHTTPForSession(sNew)
	if err := sNew.RotateGeneration(); err != nil {
		t.Fatal(err)
	}
	r2, _ := sNew.Do(context.Background(), http.MethodGet, srv.URL+"?tok=tok-new", RequestOptions{})
	_ = r2.Body.Close()

	// Delayed response on stale daemon attempts to save tok-stale — MUST NOT overwrite tok-new!
	r3, _ := sOld.Do(context.Background(), http.MethodGet, srv.URL+"?tok=tok-stale", RequestOptions{})
	_ = r3.Body.Close()

	sCheck, err := NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := sCheck.GetData("session_token"); got != "tok-new" {
		t.Fatalf("stale daemon overwrote plain login session: got %q, want tok-new", got)
	}
}
