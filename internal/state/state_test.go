package state_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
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

func TestUpsertAndDeleteAtomicallyClearPendingRestoreAndPropagateFailure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.AddPendingRestores([]string{"doc/child.txt"}); err != nil {
		t.Fatal(err)
	}
	v1 := "sha-v1"
	if err := st.Upsert(state.SyncRecord{
		RelPath:     "doc/child.txt",
		ItemType:    models.ItemTypeFile,
		LocalSHA256: &v1,
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := st.GetPendingRestores()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected Upsert to atomically clear pending_restore, got %+v", pending)
	}

	// Re-add pending_restore and inject a SQLite trigger that aborts DELETE on pending_restore.
	if err := st.AddPendingRestores([]string{"doc/child.txt"}); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`CREATE TRIGGER fail_pending_del BEFORE DELETE ON pending_restore BEGIN SELECT RAISE(ABORT, 'injected pending_restore delete failure'); END;`); err != nil {
		t.Fatal(err)
	}

	v2 := "sha-v2"
	if err := st.Upsert(state.SyncRecord{
		RelPath:     "doc/child.txt",
		ItemType:    models.ItemTypeFile,
		LocalSHA256: &v2,
	}); err == nil {
		t.Fatal("expected Upsert to fail when clearing pending_restore fails")
	}
	// Transaction must have rolled back so items still holds v1, not v2.
	all, err := st.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if all["doc/child.txt"].LocalSHA256 == nil || *all["doc/child.txt"].LocalSHA256 != "sha-v1" {
		t.Fatalf("expected failed Upsert transaction to roll back items update, got %+v", all["doc/child.txt"])
	}

	if err := st.Delete("doc/child.txt"); err == nil {
		t.Fatal("expected Delete to fail when clearing pending_restore fails")
	}
	all, err = st.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := all["doc/child.txt"]; !ok {
		t.Fatal("expected failed Delete transaction to roll back items deletion")
	}
}

func TestEventsRecentRunsAndRecentFiles(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	// Insert > 500 events to verify retention cap and ordering.
	batch := make([]state.SyncEvent, 0, 520)
	for i := 0; i < 520; i++ {
		batch = append(batch, state.SyncEvent{
			OccurredAt: float64(1700000000 + i),
			Action:     "uploaded",
			RelPath:    "docs/file.txt",
			Detail:     "ok",
		})
	}
	if err := st.RecordEvents(batch); err != nil {
		t.Fatalf("RecordEvents failed: %v", err)
	}
	events, err := st.ListRecentEvents(500)
	if err != nil {
		t.Fatalf("ListRecentEvents failed: %v", err)
	}
	if len(events) != 500 {
		t.Fatalf("expected retention cap of 500 events, got %d", len(events))
	}
	if events[0].OccurredAt != 1700000519 || events[499].OccurredAt != 1700000020 {
		t.Fatalf("unexpected event ordering: first=%v last=%v", events[0].OccurredAt, events[499].OccurredAt)
	}

	// Recent runs.
	for i := 0; i < 3; i++ {
		if err := st.RecordRun(state.SyncRunInfo{
			StartedAt:  float64(1700000000 + i*10),
			FinishedAt: float64(1700000005 + i*10),
			Status:     "ok",
			Uploaded:   i + 1,
		}); err != nil {
			t.Fatalf("RecordRun failed: %v", err)
		}
	}
	runs, err := st.ListRecentRuns(2)
	if err != nil {
		t.Fatalf("ListRecentRuns failed: %v", err)
	}
	if len(runs) != 2 || runs[0].Uploaded != 3 || runs[1].Uploaded != 2 {
		t.Fatalf("unexpected recent runs: %+v", runs)
	}

	// Recent files excludes folders and sorts by last_synced_at DESC.
	sz := int64(1234)
	if err := st.Upsert(state.SyncRecord{RelPath: "Folder", ItemType: models.ItemTypeFolder, LastSyncedAt: 1700000900}); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(state.SyncRecord{RelPath: "old.txt", ItemType: models.ItemTypeFile, LocalSize: &sz, LastSyncedAt: 1700000100}); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(state.SyncRecord{RelPath: "new.txt", ItemType: models.ItemTypeFile, LocalSize: &sz, LastSyncedAt: 1700000500}); err != nil {
		t.Fatal(err)
	}
	files, err := st.ListRecentFiles(10)
	if err != nil {
		t.Fatalf("ListRecentFiles failed: %v", err)
	}
	if len(files) != 2 || files[0].RelPath != "new.txt" || files[1].RelPath != "old.txt" {
		t.Fatalf("unexpected recent files: %+v", files)
	}
}

func TestCommitSyncBatch(t *testing.T) {
	st, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	if err := st.AddPendingRestores([]string{"docs/a.txt", "docs/b.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(state.SyncRecord{RelPath: "docs/old.txt", ItemType: models.ItemTypeFile, RemoteID: strPtr("r-old")}); err != nil {
		t.Fatal(err)
	}

	err = st.CommitSyncBatch(state.SyncBatch{
		Upserts: []state.SyncRecord{
			{RelPath: "docs/a.txt", ItemType: models.ItemTypeFile, RemoteID: strPtr("r-a"), LocalSize: i64Ptr(10)},
			{RelPath: "docs/b.txt", ItemType: models.ItemTypeFile, RemoteID: strPtr("r-b"), LocalSize: i64Ptr(20)},
		},
		DeletePaths: []string{"docs/old.txt"},
	})
	if err != nil {
		t.Fatalf("CommitSyncBatch failed: %v", err)
	}

	all, err := st.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all["docs/a.txt"].RemoteID == nil || all["docs/b.txt"].RemoteID == nil {
		t.Fatalf("unexpected items after CommitSyncBatch: %+v", all)
	}
	if _, exists := all["docs/old.txt"]; exists {
		t.Fatal("expected docs/old.txt deleted")
	}
	pending, err := st.GetPendingRestores()
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected pending_restore cleared, got %+v err=%v", pending, err)
	}
}

func BenchmarkUpsertSingleVsBatch(b *testing.B) {
	const batchN = 100
	recs := make([]state.SyncRecord, batchN)
	for i := 0; i < batchN; i++ {
		id := fmt.Sprintf("id-%d", i)
		recs[i] = state.SyncRecord{
			RelPath:  fmt.Sprintf("dir/file-%d.txt", i),
			ItemType: models.ItemTypeFile,
			RemoteID: &id,
		}
	}

	b.Run("PerFileTransactions", func(b *testing.B) {
		st, err := state.Open(filepath.Join(b.TempDir(), "single.db"))
		if err != nil {
			b.Fatal(err)
		}
		defer st.Close()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for j := 0; j < batchN; j++ {
				if err := st.Upsert(recs[j]); err != nil {
					b.Fatal(err)
				}
			}
		}
	})

	b.Run("CommitSyncBatch", func(b *testing.B) {
		st, err := state.Open(filepath.Join(b.TempDir(), "batch.db"))
		if err != nil {
			b.Fatal(err)
		}
		defer st.Close()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := st.CommitSyncBatch(state.SyncBatch{Upserts: recs}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
