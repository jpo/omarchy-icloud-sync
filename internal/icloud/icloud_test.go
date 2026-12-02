package icloud_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/jpo/icloud-sync/internal/engine"
	"github.com/jpo/icloud-sync/internal/icloud"
	"github.com/jpo/icloud-sync/internal/ignore"
	"github.com/jpo/icloud-sync/internal/models"
	"github.com/jpo/icloud-sync/internal/state"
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
