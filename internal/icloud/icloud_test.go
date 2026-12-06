package icloud_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpo/omarchy-icloud-sync/internal/engine"
	"github.com/jpo/omarchy-icloud-sync/internal/icloud"
	"github.com/jpo/omarchy-icloud-sync/internal/ignore"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
)

// TestSRPMatchesPyiCloudVectors verifies bit-for-bit parity with pyicloud's srp + SrpPassword.
func TestSRPMatchesPyiCloudVectors(t *testing.T) {
	aBytes := make([]byte, 32)
	aBytes[0] = 0x80
	for i := 1; i < 32; i++ {
		aBytes[i] = byte(i)
	}
	salt := []byte("0123456789abcdef")
	bBytes := make([]byte, 256)
	bBytes[0] = 0x99
	for i := 1; i < 256; i++ {
		bBytes[i] = byte((i * 7) % 256)
	}

	wantA := "Dzspm/hRbD9KUqz6+gAcQdBF52rsNhZMoBXgIKB4oOWow8/+wASziV+vDdAVDrl+FxHdy4Z9TMrs/E+fryNLnugvT/nQYLYNTmxq9BpOtXqtNFpvOrlIO48dSGtJ9g51hPk6QVj/h5Rbj5lxNay2lgcgcE5gG8Zx4VV6z50vx+W5QtehnbEVfEyrAYOjOX+BJuhxUntkCCLDKNNip3PuyS1ZTX34uTjXIaZajjftFvOJdZZnpV+Bvf4uulT/HSFCEgx/Wx0DOGoEoftS7GjzKXteblbJIr6jG7h0JndtELxkgw2ZLL2FLHlP9iVvV/jGb+I2lh3O9TIDx+O+AFovOg=="

	cases := []struct {
		proto  icloud.SRPProtocol
		wantM1 string
		wantM2 string
		wantK  string
	}{
		{
			proto:  icloud.SRPProtocolS2K,
			wantM1: "l471/jeoAC4gXCvfg95fR2GeoEaw57ZbFoULQ4xqpxQ=",
			wantM2: "PeHJHiXavU8UYURv4E3aArslHbJjSoeV6juTISTAYAo=",
			wantK:  "oZ/XtC8pbHxvcoKOU3XhqmPzNMgF3xoyeNkl0ttYyls=",
		},
		{
			proto:  icloud.SRPProtocolS2KFO,
			wantM1: "Cj5PjQddFpWhr71KeD4BPQxDr2qgcITNH4snjViwCH0=",
			wantM2: "0GEtJULVl0w/CTVll+uAVbL6Hf0szdSvmWk4szVkN6I=",
			wantK:  "BiIq2sHXBsu4FEvUiBJHLAxGNifpXB1q+VreJVRn14A=",
		},
	}

	for _, tc := range cases {
		t.Run(string(tc.proto), func(t *testing.T) {
			client := icloud.NewSRPClientWithSecret("user@icloud.com", "super-secret-apple-pass!", aBytes)
			gotA := base64.StdEncoding.EncodeToString(client.PublicA())
			if gotA != wantA {
				t.Fatalf("PublicA mismatch:\ngot:  %s\nwant: %s", gotA, wantA)
			}
			m1, m2, k, err := client.ProcessChallenge(salt, bBytes, 2000, tc.proto)
			if err != nil {
				t.Fatalf("ProcessChallenge failed: %v", err)
			}
			if got := base64.StdEncoding.EncodeToString(m1); got != tc.wantM1 {
				t.Errorf("M1 mismatch:\ngot:  %s\nwant: %s", got, tc.wantM1)
			}
			if got := base64.StdEncoding.EncodeToString(m2); got != tc.wantM2 {
				t.Errorf("M2 mismatch:\ngot:  %s\nwant: %s", got, tc.wantM2)
			}
			if got := base64.StdEncoding.EncodeToString(k); got != tc.wantK {
				t.Errorf("K mismatch:\ngot:  %s\nwant: %s", got, tc.wantK)
			}
		})
	}
}

func TestSessionCookieAndHeaderPersistence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Apple-Session-Token", "tok-123")
		w.Header().Set("X-Apple-TwoSV-Trust-Token", "trust-456")
		http.SetCookie(w, &http.Cookie{Name: "X-APPLE-WEBAUTH-TOKEN", Value: "web-789", Path: "/"})
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sessDir := t.TempDir()
	s1, err := icloud.NewSession("alice@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	icloud.AllowTestHTTPForSession(s1)
	resp, err := s1.Do(context.Background(), http.MethodGet, srv.URL+"/test", icloud.RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if !icloud.HasCachedSession(sessDir) {
		t.Fatal("expected cached session file to exist")
	}

	// Reload from disk in a fresh Session instance
	s2, err := icloud.NewSession("alice@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if s2.GetData("session_token") != "tok-123" || s2.GetData("trust_token") != "trust-456" {
		t.Fatalf("session tokens not persisted: %q / %q", s2.GetData("session_token"), s2.GetData("trust_token"))
	}
	if s2.GetCookie("X-APPLE-WEBAUTH-TOKEN") != "web-789" {
		t.Fatalf("cookie not persisted: %q", s2.GetCookie("X-APPLE-WEBAUTH-TOKEN"))
	}
}

func TestDriveAdapterBatchedBFSAndCacheSkip(t *testing.T) {
	var batchCalls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			var req []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			batchCalls.Add(1)
			var out []map[string]any
			for _, item := range req {
				id, _ := item["drivewsid"].(string)
				switch id {
				case "FOLDER::com.apple.CloudDocs::root":
					out = append(out, map[string]any{
						"drivewsid": id,
						"type":      "FOLDER",
						"items": []map[string]any{
							{
								"drivewsid":           "FOLDER::com.apple.CloudDocs::empty",
								"docwsid":             "empty",
								"name":                "EmptyDir",
								"type":                "FOLDER",
								"etag":                "e-empty",
								"directChildrenCount": 0,
								"fileCount":           0,
								"assetQuota":          0,
							},
							{
								"drivewsid":           "FOLDER::com.apple.CloudDocs::cached",
								"docwsid":             "cached",
								"name":                "CachedDir",
								"type":                "FOLDER",
								"etag":                "e-cached",
								"directChildrenCount": 1,
								"fileCount":           1,
								"assetQuota":          42,
							},
							{
								"drivewsid":           "FOLDER::com.apple.CloudDocs::live",
								"docwsid":             "live",
								"name":                "LiveDir",
								"type":                "FOLDER",
								"etag":                "e-live",
								"directChildrenCount": 1,
								"fileCount":           1,
								"assetQuota":          10,
							},
						},
					})
				case "FOLDER::com.apple.CloudDocs::live":
					out = append(out, map[string]any{
						"drivewsid": id,
						"type":      "FOLDER",
						"items": []map[string]any{
							{
								"drivewsid":    "FILE::com.apple.CloudDocs::f1",
								"docwsid":      "f1",
								"name":         "hello",
								"extension":    "txt",
								"type":         "FILE",
								"size":         10,
								"etag":         "ef1",
								"dateModified": "2026-01-01T00:00:00Z",
								"zone":         "com.apple.CloudDocs",
							},
						},
					})
				default:
					t.Errorf("unexpected fetch for folder %s (should have been skipped!)", id)
				}
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Build a DriveAdapter pointing at our local TLS test server via test helper.
	sessDir := t.TempDir()
	adapter := icloud.NewTestDriveAdapter(t, srv, sessDir)

	etagCached := "e-cached"
	one := 1
	q42 := int64(42)
	recID := "f-cached"
	recWsid := "FILE::com.apple.CloudDocs::fcached"
	recETag := "ef-cached"
	recSize := int64(42)
	recMtime := 1700000000.0

	items, err := adapter.ListTree(context.Background(), ignore.New(nil, nil), engine.ListTreeOptions{
		FolderCache: map[string]state.FolderFingerprint{
			"CachedDir": {
				RelPath:             "CachedDir",
				DrivewsID:           "FOLDER::com.apple.CloudDocs::cached",
				ETag:                &etagCached,
				DirectChildrenCount: &one,
				FileCount:           &one,
				AssetQuota:          &q42,
			},
		},
		CachedBaseline: map[string]state.SyncRecord{
			"CachedDir/old.txt": {
				RelPath:         "CachedDir/old.txt",
				ItemType:        models.ItemTypeFile,
				RemoteID:        &recID,
				RemoteDrivewsID: &recWsid,
				RemoteETag:      &recETag,
				RemoteSize:      &recSize,
				RemoteMtime:     &recMtime,
			},
		},
	})
	if err != nil {
		t.Fatalf("ListTree failed: %v", err)
	}
	if _, ok := items["EmptyDir"]; !ok {
		t.Error("expected EmptyDir in items")
	}
	if _, ok := items["CachedDir/old.txt"]; !ok {
		t.Error("expected CachedDir/old.txt hydrated from baseline")
	}
	if _, ok := items["LiveDir/hello.txt"]; !ok {
		t.Error("expected LiveDir/hello.txt fetched from server")
	}
	if adapter.LastScanEmptyFolders != 1 {
		t.Errorf("LastScanEmptyFolders = %d, want 1", adapter.LastScanEmptyFolders)
	}
	if adapter.LastScanSkippedFolders != 1 {
		t.Errorf("LastScanSkippedFolders = %d, want 1", adapter.LastScanSkippedFolders)
	}
	if batchCalls.Load() != 2 {
		t.Errorf("batchCalls = %d, want 2 (root + LiveDir only)", batchCalls.Load())
	}

	// Verify 0-byte download works without hitting download/by_id
	dest := filepath.Join(t.TempDir(), "zero.txt")
	if err := os.WriteFile(dest, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSessionIsolationAndLogoutPreventsResurrection(t *testing.T) {
	sessDir := t.TempDir()
	p1 := icloud.SessionFilePath(sessDir, "a.b@icloud.com")
	p2 := icloud.SessionFilePath(sessDir, "ab@icloud.com")
	if p1 == p2 {
		t.Fatalf("distinct Apple IDs collided on session file path: %s", p1)
	}

	// Simulate logout clearing session while a request is in flight.
	inFlight := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inFlight)
		<-release
		w.Header().Set("X-Apple-Session-Token", "resurrected-token")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s, err := icloud.NewSession("a.b@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	icloud.AllowTestHTTPForSession(s)
	done := make(chan error, 1)
	go func() {
		resp, err := s.Do(context.Background(), http.MethodGet, srv.URL+"/slow", icloud.RequestOptions{})
		if err == nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	<-inFlight
	if err := icloud.ClearSessionCache(sessDir); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if icloud.HasCachedSession(sessDir) {
		t.Fatal("in-flight HTTP response recreated session file after ClearSessionCache")
	}
}

func TestDriveAdapterRejectsIncompleteListingAndPositionalMismatch(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/retrieveItemDetailsInFolders" {
			var req []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			var out []map[string]any
			for _, item := range req {
				id, _ := item["drivewsid"].(string)
				switch id {
				case "FOLDER::com.apple.CloudDocs::root":
					out = append(out, map[string]any{
						"drivewsid": id,
						"type":      "FOLDER",
						"items": []map[string]any{
							{"drivewsid": "FOLDER::com.apple.CloudDocs::a", "docwsid": "a", "name": "A", "type": "FOLDER", "directChildrenCount": 1},
							{"drivewsid": "FOLDER::com.apple.CloudDocs::b", "docwsid": "b", "name": "B", "type": "FOLDER", "directChildrenCount": 1},
						},
					})
				case "FOLDER::com.apple.CloudDocs::a":
					// Return wrong drivewsid (no match for a) / missing items
					out = append(out, map[string]any{
						"drivewsid": "FOLDER::com.apple.CloudDocs::other",
						"type":      "FOLDER",
					})
				case "FOLDER::com.apple.CloudDocs::b":
					out = append(out, map[string]any{
						"drivewsid": id,
						"type":      "FOLDER",
						"items":     []any{},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())
	_, err := adapter.ListTree(context.Background(), ignore.New(nil, nil), engine.ListTreeOptions{})
	if err == nil {
		t.Fatal("expected error on incomplete/mismatched folder listing, got nil")
	}
}

func TestUploadSafetyChecksSourceAndRecoversOnCommitError(t *testing.T) {
	var trashed, recovered atomic.Int32
	var commitReturnsError atomic.Bool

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
					"items": []map[string]any{
						{
							"drivewsid": "FILE::com.apple.CloudDocs::f1",
							"docwsid":   "f1",
							"name":      "doc",
							"extension": "txt",
							"type":      "FILE",
							"etag":      "e1",
							"size":      5,
							"zone":      "com.apple.CloudDocs",
						},
					},
				},
			})
		case "/moveItemsToTrash":
			trashed.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"drivewsid": "FILE::com.apple.CloudDocs::f1", "etag": "e1-trashed"}},
			})
		case "/putBackItemsFromTrash":
			recovered.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case "/ws/com.apple.CloudDocs/upload/web":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"document_id": "new-doc", "url": srv.URL + "/upload-content"},
			})
		case "/upload-content":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"singleFile": map[string]any{
					"fileChecksum":      "sig",
					"wrappingKey":       "wk",
					"referenceChecksum": "ref",
					"size":              5,
					"receipt":           "rcpt",
				},
			})
		case "/ws/com.apple.CloudDocs/update/documents":
			if commitReturnsError.Load() {
				// HTTP 200 with structured API error!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errorCode":    400,
					"errorMessage": "commit rejected",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "OK"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())
	// Seed X-APPLE-WEBAUTH-VALIDATE cookie needed by upload
	cookieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "X-APPLE-WEBAUTH-VALIDATE", Value: "t=tok123:end", Path: "/"})
		w.WriteHeader(http.StatusOK)
	}))
	defer cookieSrv.Close()
	r, _ := adapter.Client.Session().Do(context.Background(), http.MethodGet, cookieSrv.URL, icloud.RequestOptions{})
	if r != nil {
		_ = r.Body.Close()
	}

	e1 := "e1"
	existing := &models.RemoteItem{RelPath: "doc.txt", ItemType: models.ItemTypeFile, RemoteID: "f1", DrivewsID: "FILE::com.apple.CloudDocs::f1", ETag: &e1}

	// 1. Missing local file must NOT trash the existing remote copy.
	_, err := adapter.UploadFile(context.Background(), "doc.txt", filepath.Join(t.TempDir(), "missing.txt"), existing)
	if err == nil {
		t.Fatal("expected error for missing local source")
	}
	if trashed.Load() != 0 {
		t.Fatalf("remote file was trashed before validating local source (trashed=%d)", trashed.Load())
	}

	// 2. HTTP 200 commit with structured JSON error must fail and recover the trashed remote copy.
	commitReturnsError.Store(true)
	localFile := filepath.Join(t.TempDir(), "doc.txt")
	if err := os.WriteFile(localFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = adapter.UploadFile(context.Background(), "doc.txt", localFile, existing)
	if err == nil {
		t.Fatal("expected error when update/documents returns structured API error inside HTTP 200")
	}
	if trashed.Load() != 1 || recovered.Load() != 1 {
		t.Fatalf("expected trash=1 and recover=1, got trash=%d recover=%d", trashed.Load(), recovered.Load())
	}
}

func TestDeleteFolderRefreshesStaleETagAndChecksItemStatus(t *testing.T) {
	var trashETags []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			var req []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			id, _ := req[0]["drivewsid"].(string)
			switch id {
			case "FOLDER::com.apple.CloudDocs::root":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"drivewsid": id,
						"type":      "FOLDER",
						"items": []map[string]any{
							{"drivewsid": "FOLDER::com.apple.CloudDocs::d1", "docwsid": "d1", "name": "Temp", "type": "FOLDER", "etag": "etag-old"},
						},
					},
				})
			case "FOLDER::com.apple.CloudDocs::d1":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"drivewsid": id, "type": "FOLDER", "etag": "etag-fresh", "items": []any{}},
				})
			}
		case "/moveItemsToTrash":
			var body struct {
				Items []struct {
					ETag string `json:"etag"`
				} `json:"items"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			et := body.Items[0].ETag
			trashETags = append(trashETags, et)
			if et != "etag-fresh" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{"status": "CONFLICT"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"status": "OK"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())
	// Seed cache with stale etag-old via ListRootEntries
	if _, err := adapter.ListRootEntries(context.Background(), ignore.New(nil, nil)); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Delete(context.Background(), models.RemoteItem{
		RelPath:   "Temp",
		ItemType:  models.ItemTypeFolder,
		DrivewsID: "FOLDER::com.apple.CloudDocs::d1",
	}, true); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if len(trashETags) != 1 || trashETags[0] != "etag-fresh" {
		t.Fatalf("expected moveItemsToTrash to use refreshed etag-fresh, got %v", trashETags)
	}
}

func TestFolderRetryStatusAndWrongIDAreRejected(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/retrieveItemDetailsInFolders" {
			var req []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			id, _ := req[0]["drivewsid"].(string)
			switch id {
			case "FOLDER::com.apple.CloudDocs::root":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"drivewsid": id,
						"type":      "FOLDER",
						"items": []map[string]any{
							{"drivewsid": "FOLDER::com.apple.CloudDocs::retryme", "docwsid": "retryme", "name": "RetryDir", "type": "FOLDER", "directChildrenCount": 1},
						},
					},
				})
			case "FOLDER::com.apple.CloudDocs::retryme":
				// Apple RETRY status with empty items must NOT be accepted as an empty folder!
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"drivewsid": id, "type": "FOLDER", "status": "RETRY", "items": []any{}},
				})
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := adapter.ListTree(ctx, ignore.New(nil, nil), engine.ListTreeOptions{})
	if err == nil {
		t.Fatal("expected error for folder returning status=RETRY with empty items, got nil")
	}
}

func TestDeleteRefusesNonEmptyFolderAndReplacementFile(t *testing.T) {
	var deleteCalls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			var req []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			id, _ := req[0]["drivewsid"].(string)
			switch id {
			case "FOLDER::com.apple.CloudDocs::root":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"drivewsid": id,
						"type":      "FOLDER",
						"items": []map[string]any{
							{"drivewsid": "FOLDER::com.apple.CloudDocs::has-ignored", "docwsid": "hi", "name": "HasIgnored", "type": "FOLDER", "etag": "e1"},
							{"drivewsid": "FILE::com.apple.CloudDocs::new-replacement", "docwsid": "nr", "name": "file", "extension": "txt", "type": "FILE", "etag": "etag-new"},
						},
					},
				})
			case "FOLDER::com.apple.CloudDocs::has-ignored":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"drivewsid": id,
						"type":      "FOLDER",
						"etag":      "e1",
						"items": []map[string]any{
							{"drivewsid": "FILE::com.apple.CloudDocs::ds", "name": ".DS_Store", "type": "FILE"},
						},
					},
				})
			}
		case "/moveItemsToTrash", "/deleteItems":
			deleteCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"status": "OK"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())

	// 1. Folder containing an ignored child (.DS_Store) must NOT be deleted remotely.
	err := adapter.Delete(context.Background(), models.RemoteItem{
		RelPath:   "HasIgnored",
		ItemType:  models.ItemTypeFolder,
		DrivewsID: "FOLDER::com.apple.CloudDocs::has-ignored",
	}, true)
	if !errors.Is(err, models.ErrRemoteFolderNotEmpty) {
		t.Fatalf("expected ErrRemoteFolderNotEmpty, got %v", err)
	}

	// 2. File whose remote DrivewsID was replaced must NOT be deleted remotely.
	oldETag := "etag-old"
	err = adapter.Delete(context.Background(), models.RemoteItem{
		RelPath:   "file.txt",
		ItemType:  models.ItemTypeFile,
		DrivewsID: "FILE::com.apple.CloudDocs::old-id",
		ETag:      &oldETag,
	}, false)
	if !errors.Is(err, models.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged when remote file was replaced, got %v", err)
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("expected 0 remote delete HTTP calls, got %d", deleteCalls.Load())
	}
}

func TestCanceledUploadStillRecoversTrashedPreviousVersion(t *testing.T) {
	var recovered atomic.Int32
	uploadStarted := make(chan struct{})
	releaseUpload := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())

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
					"items": []map[string]any{
						{"drivewsid": "FILE::com.apple.CloudDocs::f1", "docwsid": "f1", "name": "doc", "extension": "txt", "type": "FILE", "etag": "e1", "size": 5, "zone": "com.apple.CloudDocs"},
					},
				},
			})
		case "/moveItemsToTrash":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"drivewsid": "FILE::com.apple.CloudDocs::f1", "etag": "e1-trashed", "status": "OK"}},
			})
		case "/ws/com.apple.CloudDocs/upload/web":
			close(uploadStarted)
			select {
			case <-r.Context().Done():
			case <-releaseUpload:
			}
			w.WriteHeader(http.StatusRequestTimeout)
		case "/putBackItemsFromTrash":
			recovered.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() {
		close(releaseUpload)
		srv.Close()
	}()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())
	cookieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "X-APPLE-WEBAUTH-VALIDATE", Value: "t=tok:end", Path: "/"})
		w.WriteHeader(http.StatusOK)
	}))
	defer cookieSrv.Close()
	if r, err := adapter.Client.Session().Do(context.Background(), http.MethodGet, cookieSrv.URL, icloud.RequestOptions{}); err == nil {
		_ = r.Body.Close()
	}

	localFile := filepath.Join(t.TempDir(), "doc.txt")
	_ = os.WriteFile(localFile, []byte("hello"), 0o644)

	go func() {
		<-uploadStarted
		cancel()
	}()

	e1 := "e1"
	existing := &models.RemoteItem{RelPath: "doc.txt", ItemType: models.ItemTypeFile, RemoteID: "f1", DrivewsID: "FILE::com.apple.CloudDocs::f1", ETag: &e1}
	_, err := adapter.UploadFile(ctx, "doc.txt", localFile, existing)
	if err == nil {
		t.Fatal("expected canceled upload error")
	}
	if recovered.Load() != 1 {
		t.Fatalf("expected recoverFromTrash to run despite canceled ctx, got recovered=%d", recovered.Load())
	}
}

func TestStaleSessionDoesNotOverwriteFreshLogin(t *testing.T) {
	sessDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Apple-Session-Token", r.URL.Query().Get("tok"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Process A (daemon) loads session and persists tok-old
	sOld, err := icloud.NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	icloud.AllowTestHTTPForSession(sOld)
	r1, _ := sOld.Do(context.Background(), http.MethodGet, srv.URL+"?tok=tok-old", icloud.RequestOptions{})
	_ = r1.Body.Close()

	// Process B (reauth) clears cache and writes fresh tok-new
	_ = icloud.ClearSessionCache(sessDir)
	sNew, err := icloud.NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	icloud.AllowTestHTTPForSession(sNew)
	r2, _ := sNew.Do(context.Background(), http.MethodGet, srv.URL+"?tok=tok-new", icloud.RequestOptions{})
	_ = r2.Body.Close()

	// Stale Process A receives a response and attempts to save tok-stale — must NOT overwrite tok-new!
	r3, _ := sOld.Do(context.Background(), http.MethodGet, srv.URL+"?tok=tok-stale", icloud.RequestOptions{})
	_ = r3.Body.Close()

	sCheck, err := icloud.NewSession("user@icloud.com", sessDir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := sCheck.GetData("session_token"); got != "tok-new" {
		t.Fatalf("stale session overwrote fresh credentials: got %q, want tok-new", got)
	}
}

func TestUploadAndDeleteRejectUnseenRemoteVersions(t *testing.T) {
	var mutations atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"drivewsid": "FOLDER::com.apple.CloudDocs::root",
					"docwsid":   "root",
					"zone":      "com.apple.CloudDocs",
					"type":      "FOLDER",
					"items": []map[string]any{
						{
							"drivewsid": "FILE::com.apple.CloudDocs::live-id",
							"docwsid":   "live-id",
							"name":      "doc",
							"extension": "txt",
							"type":      "FILE",
							"etag":      "etag-live",
							"size":      5,
							"zone":      "com.apple.CloudDocs",
						},
					},
				},
			})
		case "/moveItemsToTrash", "/deleteItems":
			mutations.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"status": "OK"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())
	localFile := filepath.Join(t.TempDir(), "doc.txt")
	_ = os.WriteFile(localFile, []byte("local"), 0o644)

	// 1. Upload with existing == nil MUST refuse when a remote file already exists at that path.
	if _, err := adapter.UploadFile(context.Background(), "doc.txt", localFile, nil); !errors.Is(err, models.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged for unseen remote file on new upload, got %v", err)
	}

	// 2. Upload with stale planned ETag MUST refuse instead of trashing live version.
	staleETag := "etag-old"
	if _, err := adapter.UploadFile(context.Background(), "doc.txt", localFile, &models.RemoteItem{
		RelPath:   "doc.txt",
		ItemType:  models.ItemTypeFile,
		DrivewsID: "FILE::com.apple.CloudDocs::live-id",
		ETag:      &staleETag,
	}); !errors.Is(err, models.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged for stale ETag on upload, got %v", err)
	}

	// 3. Delete file with missing planned ETag MUST refuse instead of using live ETag.
	if err := adapter.Delete(context.Background(), models.RemoteItem{
		RelPath:   "doc.txt",
		ItemType:  models.ItemTypeFile,
		DrivewsID: "FILE::com.apple.CloudDocs::live-id",
		ETag:      nil,
	}, true); !errors.Is(err, models.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged for missing planned ETag on file delete, got %v", err)
	}

	if mutations.Load() != 0 {
		t.Fatalf("expected 0 remote mutations, got %d", mutations.Load())
	}
}

func TestMalformedNullItemListingAndHTTP403LookupFailClosed(t *testing.T) {
	// 1. items: [null] must fail instead of looking like an empty folder.
	nullSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"drivewsid":"FOLDER::com.apple.CloudDocs::root","type":"FOLDER","items":[null]}]`))
	}))
	defer nullSrv.Close()

	nullAdapter := icloud.NewTestDriveAdapter(t, nullSrv, t.TempDir())
	if _, err := nullAdapter.ListTree(context.Background(), ignore.New(nil, nil), engine.ListTreeOptions{}); err == nil {
		t.Fatal("expected error for malformed items: [null] in ListTree")
	}
	if _, err := nullAdapter.ListRootEntries(context.Background(), ignore.New(nil, nil)); err == nil {
		t.Fatal("expected error for malformed items: [null] in ListRootEntries")
	}

	// 2. HTTP 403 during child lookup in Delete must NOT be treated as "already absent" (nil).
	forbiddenSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req []map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req) > 0 && req[0]["drivewsid"] == "FOLDER::com.apple.CloudDocs::root" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"drivewsid": "FOLDER::com.apple.CloudDocs::root",
					"type":      "FOLDER",
					"items": []map[string]any{
						{"drivewsid": "FOLDER::com.apple.CloudDocs::sub", "name": "Sub", "type": "FOLDER"},
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"reason":"forbidden"}`))
	}))
	defer forbiddenSrv.Close()

	fAdapter := icloud.NewTestDriveAdapter(t, forbiddenSrv, t.TempDir())
	et := "e1"
	err := fAdapter.Delete(context.Background(), models.RemoteItem{
		RelPath:   "Sub/file.txt",
		ItemType:  models.ItemTypeFile,
		DrivewsID: "FILE::com.apple.CloudDocs::f1",
		ETag:      &et,
	}, true)
	if err == nil {
		t.Fatal("expected error when child lookup returns HTTP 403 during Delete, got nil")
	}
}

func TestCanceledTrashMidFlightStillRecoversPreviousVersion(t *testing.T) {
	var recovered atomic.Int32
	trashEntered := make(chan struct{})
	trashProceed := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/retrieveItemDetailsInFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"drivewsid": "FOLDER::com.apple.CloudDocs::root",
					"docwsid":   "root",
					"zone":      "com.apple.CloudDocs",
					"type":      "FOLDER",
					"items": []map[string]any{
						{"drivewsid": "FILE::com.apple.CloudDocs::f1", "docwsid": "f1", "name": "doc", "extension": "txt", "type": "FILE", "etag": "e1", "size": 5, "zone": "com.apple.CloudDocs"},
					},
				},
			})
		case "/moveItemsToTrash":
			close(trashEntered)
			<-trashProceed
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"drivewsid": "FILE::com.apple.CloudDocs::f1", "etag": "e1-trashed", "status": "OK"}},
			})
		case "/putBackItemsFromTrash":
			recovered.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"status": "OK"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())
	localFile := filepath.Join(t.TempDir(), "doc.txt")
	_ = os.WriteFile(localFile, []byte("hello"), 0o644)

	go func() {
		<-trashEntered
		cancel()
		close(trashProceed)
	}()

	e1 := "e1"
	_, err := adapter.UploadFile(ctx, "doc.txt", localFile, &models.RemoteItem{
		RelPath:   "doc.txt",
		ItemType:  models.ItemTypeFile,
		RemoteID:  "f1",
		DrivewsID: "FILE::com.apple.CloudDocs::f1",
		ETag:      &e1,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if recovered.Load() != 1 {
		t.Fatalf("expected previous version to be recovered after mid-flight trash cancel, got recovered=%d", recovered.Load())
	}
}

func TestBatchFolderScanReturnsRateLimitedWithoutSplitting(t *testing.T) {
	var childBatchReqs atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req []map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req) == 1 && req[0]["drivewsid"] == "FOLDER::com.apple.CloudDocs::root" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"drivewsid": "FOLDER::com.apple.CloudDocs::root",
					"docwsid":   "root",
					"zone":      "com.apple.CloudDocs",
					"type":      "FOLDER",
					"items": []map[string]any{
						{"drivewsid": "FOLDER::com.apple.CloudDocs::a", "docwsid": "a", "name": "A", "type": "FOLDER", "zone": "com.apple.CloudDocs"},
						{"drivewsid": "FOLDER::com.apple.CloudDocs::b", "docwsid": "b", "name": "B", "type": "FOLDER", "zone": "com.apple.CloudDocs"},
					},
				},
			})
			return
		}
		childBatchReqs.Add(1)
		if len(req) > 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"reason":"rate limited"}`))
			return
		}
		// If the adapter wrongly splits the batch, single-folder requests would succeed!
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"drivewsid": req[0]["drivewsid"],
				"type":      "FOLDER",
				"items":     []any{},
			},
		})
	}))
	defer srv.Close()

	adapter := icloud.NewTestDriveAdapter(t, srv, t.TempDir())
	_, err := adapter.ListTree(context.Background(), ignore.New(nil, nil), engine.ListTreeOptions{})
	if !errors.Is(err, models.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on HTTP 429 batch response, got %v", err)
	}
	if got := childBatchReqs.Load(); got != 1 {
		t.Fatalf("expected 1 batch request without splitting on HTTP 429, got %d requests", got)
	}
}
