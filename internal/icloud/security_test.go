package icloud

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpo/omarchy-icloud-sync/internal/engine"
	"github.com/jpo/omarchy-icloud-sync/internal/ignore"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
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

	// Verify DriveAdapter filters out "..", ".", and traversal via extension
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"drivewsid": "FOLDER::com.apple.CloudDocs::root",
				"type":      "FOLDER",
				"items": []map[string]any{
					{"drivewsid": "FILE::com.apple.CloudDocs::1", "name": "..", "type": "FILE"},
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

	// Plain login (WITHOUT ClearSessionCache) loads existing session, then srpLogin calls PrepareNewGeneration()
	// and CommitLogin() once authentication succeeds.
	sNew, err := NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	AllowTestHTTPForSession(sNew)
	sNew.PrepareNewGeneration()
	r2, _ := sNew.Do(context.Background(), http.MethodGet, srv.URL+"?tok=tok-new", RequestOptions{})
	_ = r2.Body.Close()
	if err := sNew.CommitLogin(); err != nil {
		t.Fatal(err)
	}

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

func TestFailedMidLoginPreservesPreviousCachedToken(t *testing.T) {
	sessDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/seed":
			w.Header().Set("X-Apple-Session-Token", "tok-existing")
			w.WriteHeader(http.StatusOK)
		case "/appleauth/auth/authorize/signin":
			http.SetCookie(w, &http.Cookie{Name: "aasp", Value: "bootstrap-cookie", Path: "/"})
			w.WriteHeader(http.StatusOK)
		case "/appleauth/auth/signin/init":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"reason":"service unavailable"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Seed existing valid session on disk.
	sSeed, err := NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	AllowTestHTTPForSession(sSeed)
	r, err := sSeed.Do(context.Background(), http.MethodGet, srv.URL+"/seed", RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()

	// Start a fresh password login where authorize/signin returns 200 but signin/init fails with 503.
	client, err := NewClient("user@icloud.com", sessDir, false)
	if err != nil {
		t.Fatal(err)
	}
	AllowTestHTTPForSession(client.session)
	client.authEndpoint = srv.URL + "/appleauth/auth"
	if err := client.AuthenticateFresh(context.Background(), "password"); err == nil {
		t.Fatal("expected fresh login to fail on HTTP 503 from signin/init")
	}

	// Reload from disk: previous cached token MUST still be intact!
	sCheck, err := NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := sCheck.GetData("session_token"); got != "tok-existing" {
		t.Fatalf("failed mid-login discarded previous cached token: got %q, want tok-existing", got)
	}
}

func TestCanceledPlainLoginPreservesPreviousCachedToken(t *testing.T) {
	sessDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Apple-Session-Token", "tok-existing")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Seed an existing cached session on disk.
	sSeed, err := NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	AllowTestHTTPForSession(sSeed)
	r, err := sSeed.Do(context.Background(), http.MethodGet, srv.URL, RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()

	// Plain login with an already-canceled context MUST NOT clear tok-existing from disk.
	client, err := NewClient("user@icloud.com", sessDir, false)
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := client.AuthenticateWithPassword(canceledCtx, "secret"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	sCheck, err := NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := sCheck.GetData("session_token"); got != "tok-existing" {
		t.Fatalf("canceled plain login cleared previous cached token: got %q, want tok-existing", got)
	}
}

func TestShortDownloadIsRejected(t *testing.T) {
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
							"name":      "full",
							"extension": "bin",
							"type":      "FILE",
							"size":      100,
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
			// Only 5 bytes returned for a 100-byte remote file!
			_, _ = w.Write([]byte("short"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	dest := filepath.Join(t.TempDir(), "full.bin")
	if err := adapter.DownloadFile(context.Background(), models.RemoteItem{RelPath: "full.bin", ItemType: models.ItemTypeFile}, dest); err == nil {
		t.Fatal("expected error when download returned 5 bytes for 100-byte remote file")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("short download should not have been published to %s", dest)
	}
}

func TestMissingItemTypeFailsListingInsteadOfOmitting(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"drivewsid": "FOLDER::com.apple.CloudDocs::root",
				"type":      "FOLDER",
				"items": []map[string]any{
					{"drivewsid": "FILE::com.apple.CloudDocs::1", "name": "incomplete.txt"}, // missing "type"!
				},
			},
		})
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	if _, err := adapter.ListRootEntries(context.Background(), ignore.New(nil, nil)); err == nil {
		t.Fatal("expected error for item with missing type in ListRootEntries")
	}
	if _, err := adapter.ListTree(context.Background(), ignore.New(nil, nil), engine.ListTreeOptions{}); err == nil {
		t.Fatal("expected error for item with missing type in ListTree")
	}
}

func TestUploadVerificationRejectsUnrelatedSameNameDocID(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			// First call (pre-upload check) returns empty; post-upload listing returns an UNRELATED docwsid!
			if r.Header.Get("X-Test") == "" {
				// Return unrelated item after upload has run
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"drivewsid": "FOLDER::com.apple.CloudDocs::root",
					"docwsid":   "root",
					"zone":      "com.apple.CloudDocs",
					"type":      "FOLDER",
					"items": []map[string]any{
						{
							"drivewsid": "FILE::com.apple.CloudDocs::doc-unrelated",
							"docwsid":   "doc-unrelated",
							"name":      "note",
							"extension": "txt",
							"type":      "FILE",
							"etag":      "e-other",
							"size":      5,
							"zone":      "com.apple.CloudDocs",
						},
					},
				},
			})
		case "/moveItemsToTrash":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"drivewsid": "FILE::com.apple.CloudDocs::doc-unrelated", "etag": "e-trashed", "status": "OK"}},
			})
		case "/ws/com.apple.CloudDocs/upload/web":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"document_id": "doc-committed", "url": srv.URL + "/upload-content"},
			})
		case "/upload-content":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"singleFile": map[string]any{
					"fileChecksum": "sig", "wrappingKey": "wk", "referenceChecksum": "ref", "size": 5, "receipt": "rcpt",
				},
			})
		case "/ws/com.apple.CloudDocs/update/documents":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "OK"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	cookieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "X-APPLE-WEBAUTH-VALIDATE", Value: "t=tok:end", Path: "/"})
		w.WriteHeader(http.StatusOK)
	}))
	defer cookieSrv.Close()
	if r, err := adapter.Client.Session().Do(context.Background(), http.MethodGet, cookieSrv.URL, RequestOptions{}); err == nil {
		_ = r.Body.Close()
	}

	localFile := filepath.Join(t.TempDir(), "note.txt")
	_ = os.WriteFile(localFile, []byte("hello"), 0o644)
	eOther := "e-other"
	_, err := adapter.UploadFile(context.Background(), "note.txt", localFile, &models.RemoteItem{
		RelPath:   "note.txt",
		ItemType:  models.ItemTypeFile,
		DrivewsID: "FILE::com.apple.CloudDocs::doc-unrelated",
		ETag:      &eOther,
	})
	if !errors.Is(err, models.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged when post-upload folder listing returned unrelated docID, got %v", err)
	}
}

func TestConcurrentFolderRefreshesDoNotRace(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"drivewsid": "FOLDER::com.apple.CloudDocs::root",
				"type":      "FOLDER",
				"items": []map[string]any{
					{"drivewsid": "FILE::com.apple.CloudDocs::f1", "name": "a", "extension": "txt", "type": "FILE"},
				},
			},
		})
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	root, err := adapter.getRoot(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if _, err := adapter.getNodeChildren(context.Background(), root, true); err != nil {
					t.Errorf("getNodeChildren failed: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestSizelessDownloadLookupHTTP500FailsInsteadOfPublishingEmptyFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
							"name":      "nosize",
							"extension": "txt",
							"type":      "FILE",
							"zone":      "com.apple.CloudDocs",
						},
					},
				},
			})
		case "/ws/com.apple.CloudDocs/download/by_id":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"reason":"internal error"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	dest := filepath.Join(t.TempDir(), "nosize.txt")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := adapter.DownloadFile(ctx, models.RemoteItem{RelPath: "nosize.txt", ItemType: models.ItemTypeFile}, dest); err == nil {
		t.Fatal("expected error when download/by_id returned HTTP 500 for sizeless item")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("HTTP 500 lookup should not publish an empty file at %s", dest)
	}
}

func TestNamelessRemoteItemFailsListingInsteadOfFallingBackToID(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"drivewsid": "FOLDER::com.apple.CloudDocs::root",
				"type":      "FOLDER",
				"items": []map[string]any{
					{"drivewsid": "FILE::com.apple.CloudDocs::123", "type": "FILE"}, // valid type + ID, missing name!
				},
			},
		})
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	if _, err := adapter.ListRootEntries(context.Background(), ignore.New(nil, nil)); err == nil {
		t.Fatal("expected error for nameless remote item in ListRootEntries")
	}
	if _, err := adapter.ListTree(context.Background(), ignore.New(nil, nil), engine.ListTreeOptions{}); err == nil {
		t.Fatal("expected error for nameless remote item in ListTree")
	}
}

func TestUploadRejectsEmptyDocumentIDAllocation(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"drivewsid": "FOLDER::com.apple.CloudDocs::root",
					"docwsid":   "root",
					"zone":      "com.apple.CloudDocs",
					"type":      "FOLDER",
					"items":     []any{},
				},
			})
		case "/ws/com.apple.CloudDocs/upload/web":
			// Omit document_id!
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"document_id": "", "url": srv.URL + "/upload-content"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	cookieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "X-APPLE-WEBAUTH-VALIDATE", Value: "t=tok:end", Path: "/"})
		w.WriteHeader(http.StatusOK)
	}))
	defer cookieSrv.Close()
	if r, err := adapter.Client.Session().Do(context.Background(), http.MethodGet, cookieSrv.URL, RequestOptions{}); err == nil {
		_ = r.Body.Close()
	}

	localFile := filepath.Join(t.TempDir(), "new.txt")
	_ = os.WriteFile(localFile, []byte("hello"), 0o644)
	if _, err := adapter.UploadFile(context.Background(), "new.txt", localFile, nil); err == nil {
		t.Fatal("expected error when upload/web omitted document_id")
	}
}

func TestCachedAuthenticationClassifiesAccountLogin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"unavailable", 503, "{}", nil},
		{"limited", 429, "{}", models.ErrRateLimited},
		{"expired", 421, "{}", models.ErrAuthRequired},
		{"untrusted", 200, `{"hsaTrustedBrowser":false}`, models.ErrAuthRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			client := NewTestDriveAdapter(t, srv, t.TempDir()).Client
			client.setupEndpoint = srv.URL
			client.session.data["session_token"] = "cached"
			err := client.AuthenticateCached(context.Background())
			if tc.want != nil {
				if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			} else {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
					t.Fatalf("lost server error: %v", err)
				}
			}
		})
	}
}

func TestSessionProtectsTransferDestinationAndQuery(t *testing.T) {
	client, err := NewClient("test@example.com", t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = client.session.Do(ctx, http.MethodGet, "https://setup.icloud.com/", RequestOptions{Params: map[string]string{"token": "private-query-value"}})
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "private-query-value") {
		t.Fatal("transport error must preserve cancellation and redact the query")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://example.org/asset", nil)
	if err := client.session.checkRedirect(req, nil); err == nil {
		t.Fatal("accepted a redirect outside trusted transfer hosts")
	}
}

func TestMkdirRejectsAnExistingRemoteFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"drivewsid": cloudDocsRootDriveID, "items": []any{map[string]any{"name": "occupied", "type": "FILE", "drivewsid": "FILE::test"}}}})
	}))
	defer srv.Close()
	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	if _, err := adapter.Mkdir(context.Background(), "occupied"); !errors.Is(err, models.ErrRemoteChanged) {
		t.Fatalf("expected file/folder collision, got %v", err)
	}
}

func TestAmbiguousRootListingFailsBeforeReconciliation(t *testing.T) {
	children := []map[string]string{
		{"type": "FILE", "name": "report", "extension": "csv", "drivewsid": "first"},
		{"type": "FILE", "name": "report.csv", "drivewsid": "second"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"drivewsid": cloudDocsRootDriveID, "items": children}})
	}))
	defer srv.Close()
	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	if _, err := adapter.ListRootEntries(context.Background(), ignore.New(nil, nil)); err == nil {
		t.Fatal("accepted two cloud items resolving to the same local path")
	}
}

var _ engine.FileDownloadBackend = (*DriveAdapter)(nil)

func TestDriveAdapterDownloadToFileStreamsDirectlyIntoFD(t *testing.T) {
	payload := []byte("hello pinned descriptor")
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "retrieveItemDetailsInFolders"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"drivewsid": cloudDocsRootDriveID,
					"items": []any{
						map[string]any{
							"name":      "pinned",
							"extension": "txt",
							"type":      "FILE",
							"drivewsid": "FILE::pinned",
							"docwsid":   "doc-pinned",
							"zone":      "com.apple.CloudDocs",
							"size":      len(payload),
						},
					},
				},
			})
		case strings.Contains(r.URL.Path, "/download/by_id"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data_token": map[string]any{"url": srvURL + "/asset/pinned.txt"},
			})
		case strings.HasPrefix(r.URL.Path, "/asset/"):
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	adapter := NewTestDriveAdapter(t, srv, t.TempDir())
	f, err := os.CreateTemp(t.TempDir(), "staged-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := adapter.DownloadToFile(context.Background(), models.RemoteItem{RelPath: "pinned.txt", ItemType: models.ItemTypeFile}, f); err != nil {
		t.Fatalf("DownloadToFile failed: %v", err)
	}
	got, err := os.ReadFile(f.Name())
	if err != nil || string(got) != string(payload) {
		t.Fatalf("unexpected DownloadToFile content: got=%q err=%v", string(got), err)
	}
}
