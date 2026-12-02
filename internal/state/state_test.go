package state_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jpo/icloud-sync/internal/models"
	"github.com/jpo/icloud-sync/internal/state"
)

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }
func i64Ptr(i int64) *int64   { return &i }

func TestStateStoreOperations(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	if err := st.Upsert(state.SyncRecord{
		RelPath:         "Docs",
		ItemType:        models.ItemTypeFolder,
		RemoteID:        strPtr("doc-1"),
		RemoteDrivewsID: strPtr("FOLDER::com.apple.CloudDocs::1"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(state.SyncRecord{
		RelPath:  "Docs/a.txt",
		ItemType: models.ItemTypeFile,
		RemoteID: strPtr("file-1"),
	}); err != nil {
		t.Fatal(err)
	}

	files, folders, err := st.CountItems()
	if err != nil || files != 1 || folders != 1 {
		t.Fatalf("CountItems = (%d, %d, %v), want (1, 1, nil)", files, folders, err)
	}

	// Folder cache save, invalidate ancestors, prune
	err = st.SaveFolderCache([]state.FolderFingerprint{
		{RelPath: "Docs", DrivewsID: "F1", ETag: strPtr("e1"), DirectChildrenCount: intPtr(1), FileCount: intPtr(1), AssetQuota: i64Ptr(10)},
		{RelPath: "Docs/Sub", DrivewsID: "F2", ETag: strPtr("e2"), DirectChildrenCount: intPtr(0), FileCount: intPtr(0), AssetQuota: i64Ptr(0)},
		{RelPath: "Other", DrivewsID: "F3", ETag: strPtr("e3"), DirectChildrenCount: intPtr(0), FileCount: intPtr(0), AssetQuota: i64Ptr(0)},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := st.InvalidateFolderCache(map[string]struct{}{"Docs/Sub/file.txt": {}}); err != nil {
		t.Fatal(err)
	}
	fc, err := st.GetFolderCache()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fc["Docs"]; ok {
		t.Error("expected ancestor Docs to be invalidated")
	}
	if _, ok := fc["Docs/Sub"]; ok {
		t.Error("expected Docs/Sub to be invalidated")
	}
	if _, ok := fc["Other"]; !ok {
		t.Error("expected Other to remain cached")
	}

	if _, err := st.RecordAuthTime(1700000000.5); err != nil {
		t.Fatal(err)
	}
	ts, err := st.GetLastAuthTime()
	if err != nil || ts == nil || *ts != 1700000000.5 {
		t.Fatalf("GetLastAuthTime = %v, %v", ts, err)
	}
}

func TestStateOpenPrivatePermissionsAndSpecialURIPath(t *testing.T) {
	base := t.TempDir()
	// Include URI special chars (?, #, %, space) to verify SQLite URI escaping.
	dir := filepath.Join(base, "dir?mode=ro#frag%20space")
	dbPath := filepath.Join(dir, "state.db")

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("Open with special chars failed: %v", err)
	}
	defer st.Close()

	if err := st.SetMeta("k", "v"); err != nil {
		t.Fatalf("SetMeta failed (URI injection would make DB read-only!): %v", err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("state dir perm = %o, want 0700", perm)
	}
	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dbInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("state.db perm = %o, want 0600", perm)
	}
}
