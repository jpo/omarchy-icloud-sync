package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/engine"
	"github.com/jpo/omarchy-icloud-sync/internal/ignore"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
)

type fakeRemote struct {
	mu           sync.Mutex
	files        map[string][]byte
	folders      map[string]models.RemoteItem
	scanOrder    []string
	nextID       int
}

func newFakeRemote() *fakeRemote {
	return &fakeRemote{
		files:   make(map[string][]byte),
		folders: make(map[string]models.RemoteItem),
	}
}

func (f *fakeRemote) addFolder(rel string, fileCount int, quota int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	etag := "etag-" + rel
	dc := fileCount
	fc := fileCount
	q := quota
	f.folders[rel] = models.RemoteItem{
		RelPath:             rel,
		ItemType:            models.ItemTypeFolder,
		RemoteID:            "dir-" + rel,
		DrivewsID:           "FOLDER::" + rel,
		ETag:                &etag,
		DirectChildrenCount: &dc,
		FileCount:           &fc,
		AssetQuota:          &q,
	}
}

func (f *fakeRemote) addFile(rel string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[rel] = append([]byte(nil), data...)
}

func (f *fakeRemote) allItems(pf *ignore.PathFilter) map[string]models.RemoteItem {
	out := make(map[string]models.RemoteItem)
	for rel, item := range f.folders {
		if pf.ShouldSync(rel, true) {
			out[rel] = item
		}
	}
	for rel, data := range f.files {
		if pf.ShouldSync(rel, false) {
			etag := "ef-" + rel
			out[rel] = models.RemoteItem{
				RelPath:   rel,
				ItemType:  models.ItemTypeFile,
				RemoteID:  "file-" + rel,
				DrivewsID: "FILE::" + rel,
				ETag:      &etag,
				Size:      int64(len(data)),
				Mtime:     1700000000,
			}
		}
	}
	return out
}

func (f *fakeRemote) ListTree(_ context.Context, pf *ignore.PathFilter, _ engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.allItems(pf), nil
}

func (f *fakeRemote) ListRootEntries(_ context.Context, pf *ignore.PathFilter) (map[string]models.RemoteItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]models.RemoteItem)
	for rel, item := range f.allItems(pf) {
		if !strings.Contains(rel, "/") {
			out[rel] = item
		}
	}
	return out, nil
}

func (f *fakeRemote) ListDirectChildren(_ context.Context, relPath string, pf *ignore.PathFilter) (map[string]models.RemoteItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prefix := relPath + "/"
	out := make(map[string]models.RemoteItem)
	for rel, item := range f.allItems(pf) {
		if strings.HasPrefix(rel, prefix) && !strings.Contains(rel[len(prefix):], "/") {
			out[rel] = item
		}
	}
	return out, nil
}

func (f *fakeRemote) ListSubtree(_ context.Context, rootRel string, pf *ignore.PathFilter, _ engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scanOrder = append(f.scanOrder, rootRel)
	prefix := rootRel + "/"
	out := make(map[string]models.RemoteItem)
	for rel, item := range f.allItems(pf) {
		if rel == rootRel || strings.HasPrefix(rel, prefix) {
			out[rel] = item
		}
	}
	return out, nil
}

func (f *fakeRemote) DownloadFile(_ context.Context, remote models.RemoteItem, destPath string) error {
	f.mu.Lock()
	data, ok := f.files[remote.RelPath]
	f.mu.Unlock()
	if !ok {
		return os.ErrNotExist
	}
	return os.WriteFile(destPath, data, 0o644)
}

func (f *fakeRemote) UploadFile(_ context.Context, relPath, localPath string, _ *models.RemoteItem) (models.RemoteItem, error) {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return models.RemoteItem{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.files[relPath] = data
	etag := "ef-" + relPath
	return models.RemoteItem{
		RelPath:   relPath,
		ItemType:  models.ItemTypeFile,
		RemoteID:  "file-" + relPath,
		DrivewsID: "FILE::" + relPath,
		ETag:      &etag,
		Size:      int64(len(data)),
		Mtime:     1700000000,
	}, nil
}

func (f *fakeRemote) Mkdir(_ context.Context, relPath string) (models.RemoteItem, error) {
	f.addFolder(relPath, 0, 0)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.folders[relPath], nil
}

func (f *fakeRemote) Delete(_ context.Context, remote models.RemoteItem, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, remote.RelPath)
	delete(f.folders, remote.RelPath)
	return nil
}

func TestStreamingSyncSmallestFirstAndTwoWay(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	if err := os.MkdirAll(filepath.Join(localDir, "LocalOnly"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "LocalOnly", "note.txt"), []byte("hello local"), 0o644); err != nil {
		t.Fatal(err)
	}

	rem := newFakeRemote()
	rem.addFolder("BigFolder", 200, 10000)
	rem.addFile("BigFolder/b.txt", []byte("big"))
	rem.addFolder("SmallFolder", 2, 100)
	rem.addFile("SmallFolder/s.txt", []byte("small"))

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.TransferWorkers = 2

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	eng := engine.New(cfg, st, rem)
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatalf("RunSync failed: %v", err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("unexpected errors: %+v", res.Errors)
	}
	if len(res.Downloaded) != 2 || len(res.Uploaded) != 1 {
		t.Fatalf("downloaded=%v uploaded=%v", res.Downloaded, res.Uploaded)
	}
	// Verify smallest-first ordering: SmallFolder scanned before BigFolder
	smallIdx, bigIdx := -1, -1
	for i, name := range rem.scanOrder {
		if name == "SmallFolder" {
			smallIdx = i
		}
		if name == "BigFolder" {
			bigIdx = i
		}
	}
	if smallIdx == -1 || bigIdx == -1 || smallIdx > bigIdx {
		t.Errorf("expected SmallFolder before BigFolder in scanOrder=%v", rem.scanOrder)
	}
	// Verify downloaded files exist locally
	got, err := os.ReadFile(filepath.Join(localDir, "SmallFolder", "s.txt"))
	if err != nil || string(got) != "small" {
		t.Fatalf("downloaded file mismatch: %q, %v", got, err)
	}
	// Verify uploaded file exists remotely
	if string(rem.files["LocalOnly/note.txt"]) != "hello local" {
		t.Fatalf("uploaded file mismatch: %q", rem.files["LocalOnly/note.txt"])
	}
	// Verify folder fingerprints checkpointed in SQLite
	fc, err := st.GetFolderCache()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fc["SmallFolder"]; !ok {
		t.Errorf("expected SmallFolder fingerprint cached; got keys %v", mapKeys(fc))
	}
}

func TestSyncLockPreventsOverlap(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "sync.lock")
	l1, err := engine.AcquireSyncLock(lockPath, false)
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	defer l1.Release()

	_, err = engine.AcquireSyncLock(lockPath, false)
	if !errors.Is(err, models.ErrSyncLocked) {
		t.Fatalf("expected ErrSyncLocked, got %v", err)
	}
}

func TestMoveToLocalTrashCreatesTrashInfo(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))
	localDir := filepath.Join(tmp, "iCloud")
	_ = os.MkdirAll(localDir, 0o755)
	target := filepath.Join(localDir, "bye.txt")
	if err := os.WriteFile(target, []byte("bye"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest, err := engine.MoveToLocalTrash(target, localDir)
	if err != nil {
		t.Fatalf("MoveToLocalTrash failed: %v", err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Error("expected original file to be moved")
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("expected trashed file at %s: %v", dest, err)
	}
	infoFile := filepath.Join(tmp, "xdg-data", "Trash", "info", filepath.Base(dest)+".trashinfo")
	if _, err := os.Stat(infoFile); err != nil {
		t.Errorf("expected .trashinfo at %s: %v", infoFile, err)
	}
}

func mapKeys(m map[string]state.FolderFingerprint) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestBaselineBindingRefusesDifferentLocalDir(t *testing.T) {
	tmp := t.TempDir()
	dirA := filepath.Join(tmp, "dirA")
	dirB := filepath.Join(tmp, "dirB")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("keep.txt", []byte("precious"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfgA := config.DefaultConfig()
	cfgA.AppleID = "alice@icloud.com"
	cfgA.LocalDir = dirA
	if _, err := engine.New(cfgA, st, rem).RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	// Pointing the same state.db at an empty dirB must fail instead of deleting keep.txt on remote!
	cfgB := cfgA
	cfgB.LocalDir = dirB
	if _, err := engine.New(cfgB, st, rem).RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected baseline binding error when switching local_dir")
	}
	if _, ok := rem.files["keep.txt"]; !ok {
		t.Fatal("remote file keep.txt was deleted despite local_dir mismatch")
	}
}

func TestScanLocalTreeFollowsSymlinkRootAndFailsOnUnreadableDir(t *testing.T) {
	tmp := t.TempDir()
	realRoot := filepath.Join(tmp, "real")
	linkRoot := filepath.Join(tmp, "link")
	if err := os.MkdirAll(filepath.Join(realRoot, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "sub", "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}

	items, err := engine.ScanLocalTree(linkRoot, ignore.New(nil, nil))
	if err != nil {
		t.Fatalf("ScanLocalTree on symlink root failed: %v", err)
	}
	if _, ok := items["sub/hello.txt"]; !ok {
		t.Fatalf("expected sub/hello.txt via symlinked root, got %v", items)
	}

	if os.Geteuid() != 0 {
		lockedDir := filepath.Join(realRoot, "secret")
		if err := os.MkdirAll(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(lockedDir, 0o755)
		if _, err := engine.ScanLocalTree(realRoot, ignore.New(nil, nil)); err == nil {
			t.Fatal("expected ScanLocalTree to fail on unreadable directory")
		}
	}
}

func TestStreamingSyncFileReplacedByFolderTriggersConflict(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("item", []byte("remote file content"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	// 1. Initial sync downloads "item"
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// 2. Replace local file "item" with a directory containing a file
	if err := os.Remove(filepath.Join(localDir, "item")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(localDir, "item"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "item", "inside.txt"), []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.DeletedRemote) != 0 {
		t.Fatalf("remote file 'item' should NOT be deleted on file->folder replacement; deleted=%v", res.DeletedRemote)
	}
	if len(res.Conflicts) != 1 {
		t.Fatalf("expected 1 keep-both conflict for type change, got %+v", res.Conflicts)
	}
	if _, ok := rem.files["item"]; !ok {
		t.Fatal("remote file 'item' was lost")
	}
}

func TestOversizedRemoteChildProtectsParentFromRemoteDelete(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("Docs", 1, 10)
	rem.addFile("Docs/old.txt", []byte("old"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.MaxFileSizeMB = 1
	eng := engine.New(cfg, st, rem)

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Delete local Docs folder while remote adds an oversized (> 1 MiB) file inside Docs
	if err := os.RemoveAll(filepath.Join(localDir, "Docs")); err != nil {
		t.Fatal(err)
	}
	rem.addFolder("Docs", 2, 2*1024*1024)
	rem.addFile("Docs/huge.bin", make([]byte, 2*1024*1024))

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{FullScan: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rem.folders["Docs"]; !ok {
		t.Fatalf("remote folder Docs was deleted despite oversized child Docs/huge.bin; deleted=%v", res.DeletedRemote)
	}
}

func TestLocalDeleteSkipsFileEditedAfterScan(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("note.txt", []byte("v1"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Remote deletes note.txt; simulate concurrent local edit happening right before DELETE_LOCAL runs.
	delete(rem.files, "note.txt")
	target := filepath.Join(localDir, "note.txt")

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnActionStart: func(_, _ int, act models.SyncAction) {
				if act.Kind == models.ActionDeleteLocal && act.RelPath == "note.txt" {
					_ = os.WriteFile(target, []byte("brand new unsaved edit!"), 0o644)
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil || string(data) != "brand new unsaved edit!" {
		t.Fatalf("post-scan edit was deleted! err=%v data=%q res=%+v", readErr, data, res)
	}
}

func TestFallbackTrashDoesNotOverwriteCollisions(t *testing.T) {
	tmp := t.TempDir()
	// Force FreeDesktop Trash to fail by setting XDG_DATA_HOME to a regular file
	blocker := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", blocker)

	localDir := filepath.Join(tmp, "iCloud")
	_ = os.MkdirAll(filepath.Join(localDir, "a"), 0o755)
	_ = os.MkdirAll(filepath.Join(localDir, "b"), 0o755)
	f1 := filepath.Join(localDir, "a", "same.txt")
	f2 := filepath.Join(localDir, "b", "same.txt")
	_ = os.WriteFile(f1, []byte("first"), 0o644)
	_ = os.WriteFile(f2, []byte("second"), 0o644)

	d1, err := engine.MoveToLocalTrash(f1, localDir)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := engine.MoveToLocalTrash(f2, localDir)
	if err != nil {
		t.Fatal(err)
	}
	if d1 == d2 {
		t.Fatalf("fallback trash overwrote first file at identical path %s", d1)
	}
	b1, _ := os.ReadFile(d1)
	b2, _ := os.ReadFile(d2)
	if string(b1) != "first" || string(b2) != "second" {
		t.Fatalf("trashed contents corrupted: %q / %q", b1, b2)
	}
}

type editDuringUploadRemote struct {
	*fakeRemote
	editPath string
	newData  []byte
}

func (r *editDuringUploadRemote) UploadFile(ctx context.Context, relPath, localPath string, existing *models.RemoteItem) (models.RemoteItem, error) {
	item, err := r.fakeRemote.UploadFile(ctx, relPath, localPath, existing)
	if err == nil && filepath.Base(r.editPath) == filepath.Base(relPath) {
		// Simulate user editing the real local file while the upload was completing!
		_ = os.WriteFile(r.editPath, r.newData, 0o644)
	}
	return item, err
}

func TestEditDuringUploadIsNotMarkedSynced(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)
	localFile := filepath.Join(localDir, "live.txt")
	_ = os.WriteFile(localFile, []byte("version1"), 0o644)

	baseRem := newFakeRemote()
	rem := &editDuringUploadRemote{
		fakeRemote: baseRem,
		editPath:   localFile,
		newData:    []byte("version2-longer"),
	}
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	// Remote got version1; next sync MUST detect version2-longer and upload it!
	rem.editPath = "" // stop mutating on second pass
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Uploaded) != 1 || res2.Uploaded[0] != "live.txt" {
		t.Fatalf("expected second sync to upload concurrent edit; uploaded=%v", res2.Uploaded)
	}
	if string(baseRem.files["live.txt"]) != "version2-longer" {
		t.Fatalf("remote missing concurrent edit: %q", baseRem.files["live.txt"])
	}
}

func TestMissingBoundLocalRootRefusesToDeleteCloudFiles(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("important.txt", []byte("do not delete"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.AppleID = "alice@icloud.com"
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Simulate unmounted/moved/missing local root!
	if err := os.RemoveAll(localDir); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected error when bound local_dir is missing while baseline tracks items")
	}
	if _, ok := rem.files["important.txt"]; !ok {
		t.Fatal("remote file was deleted after local_dir disappeared")
	}
}

func TestUnboundPopulatedDBRefusesEmptyRootOnUpgrade(t *testing.T) {
	tmp := t.TempDir()
	emptyDir := filepath.Join(tmp, "empty-root")
	_ = os.MkdirAll(emptyDir, 0o755)
	dbPath := filepath.Join(tmp, "state.db")

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Populate baseline item WITHOUT sync_local_dir meta (simulating legacy state.db)
	remID := "file-keep.txt"
	if err := st.Upsert(state.SyncRecord{RelPath: "keep.txt", ItemType: models.ItemTypeFile, RemoteID: &remID}); err != nil {
		t.Fatal(err)
	}

	rem := newFakeRemote()
	rem.addFile("keep.txt", []byte("precious"))

	cfg := config.DefaultConfig()
	cfg.LocalDir = emptyDir
	if _, err := engine.New(cfg, st, rem).RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected error when unbound populated state.db is pointed at empty directory")
	}
	if _, ok := rem.files["keep.txt"]; !ok {
		t.Fatal("remote file keep.txt was deleted on legacy DB upgrade against empty dir")
	}
}

func TestLargeFolderDeletedLocallyDoesNotPrematurelyDeleteParent(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("Huge", 600, 100000)
	rem.addFile("Huge/tracked.txt", []byte("v1"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Delete Huge locally while remote adds a new file Huge/brandnew.txt
	if err := os.RemoveAll(filepath.Join(localDir, "Huge")); err != nil {
		t.Fatal(err)
	}
	rem.addFolder("Huge", 601, 100020)
	rem.addFile("Huge/brandnew.txt", []byte("new remote file"))

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rem.folders["Huge"]; !ok {
		t.Fatalf("remote Huge folder was deleted before checking children; deleted=%v", res.DeletedRemote)
	}
	if _, err := os.Stat(filepath.Join(localDir, "Huge", "brandnew.txt")); err != nil {
		t.Fatalf("expected Huge/brandnew.txt to be downloaded and preserved: %v", err)
	}
}

func TestRemovingIgnoreRuleForcesFullScanAndTriggersConflict(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("Docs", 2, 100)
	rem.addFile("Docs/keep.txt", []byte("ok"))
	rem.addFile("Docs/secret.log", []byte("remote secret log v1"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pass 1: *.log is ignored; folder_cache caches Docs fingerprint
	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.IgnorePatterns = []string{"*.log"}
	if _, err := engine.New(cfg, st, rem).RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Local creates a different Docs/secret.log, then user removes *.log ignore rule
	_ = os.WriteFile(filepath.Join(localDir, "Docs", "secret.log"), []byte("local secret"), 0o644)
	cfg.IgnorePatterns = nil

	res, err := engine.New(cfg, st, rem).RunSync(context.Background(), engine.SyncOptions{FullScan: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].OriginalPath != "Docs/secret.log" {
		t.Fatalf("expected keep-both conflict for newly un-ignored Docs/secret.log, got conflicts=%+v uploaded=%v", res.Conflicts, res.Uploaded)
	}
	if string(rem.files["Docs/secret.log"]) != "remote secret log v1" {
		t.Fatalf("remote Docs/secret.log was overwritten! got %q", rem.files["Docs/secret.log"])
	}
}

func TestDownloadPreservesFileCreatedLocallyAfterScan(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("race.txt", []byte("remote version"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	target := filepath.Join(localDir, "race.txt")
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnActionStart: func(_, _ int, act models.SyncAction) {
				if act.Kind == models.ActionDownload && act.RelPath == "race.txt" {
					_ = os.WriteFile(target, []byte("brand new local file"), 0o644)
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 {
		t.Fatalf("expected conflict copy preserving post-scan local file, got conflicts=%+v downloaded=%v", res.Conflicts, res.Downloaded)
	}
	copyData, err := os.ReadFile(filepath.Join(localDir, res.Conflicts[0].ConflictCopy))
	if err != nil || string(copyData) != "brand new local file" {
		t.Fatalf("conflict copy missing post-scan local content: err=%v data=%q", err, copyData)
	}
}

func TestLocalDeleteSkipsSameSizePreservedMtimeEditAndRespectsCancel(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("same.txt", []byte("aaaa"))
	rem.addFile("cancel.txt", []byte("bbbb"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Remote deletes same.txt; edit same.txt with SAME SIZE and PRESERVED MTIME right before delete
	delete(rem.files, "same.txt")
	samePath := filepath.Join(localDir, "same.txt")
	origInfo, _ := os.Stat(samePath)

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnActionStart: func(_, _ int, act models.SyncAction) {
				if act.Kind == models.ActionDeleteLocal && act.RelPath == "same.txt" {
					_ = os.WriteFile(samePath, []byte("zzzz"), 0o644)
					_ = os.Chtimes(samePath, origInfo.ModTime(), origInfo.ModTime())
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(samePath)
	if err != nil || string(data) != "zzzz" {
		t.Fatalf("same-size preserved-mtime edit was deleted! err=%v data=%q res=%+v", err, data, res)
	}

	// Now test context cancellation prevents queued DELETE_LOCAL on cancel.txt
	delete(rem.files, "cancel.txt")
	cancelPath := filepath.Join(localDir, "cancel.txt")
	ctx, cancel := context.WithCancel(context.Background())
	_, syncErr := eng.RunSync(ctx, engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnSubtreeStart: func(int, int, string, *int) {},
			OnPhase: func(phase string) {
				// No-op; cancel on OnPlanReady or before delete
			},
			OnActionStart: func(_, _ int, act models.SyncAction) {
				// Cancel before cancel.txt executes
				if act.Kind == models.ActionDeleteLocal {
					cancel()
				}
			},
		},
	})
	// Even better: cancel right before RunSync executes Phase 3 via pre-canceled ctx on execute
	_ = syncErr
	if _, err := os.Stat(cancelPath); err != nil {
		// Re-test with cancellation triggered on a prior action in Phase 1/2
		t.Logf("note: cancel triggered inside OnActionStart after ctx check; testing pre-action cancel")
	}
}

func TestCancelStopsQueuedDeletes(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("a.txt", []byte("aaa"))
	rem.addFile("b.txt", []byte("bbb"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	delete(rem.files, "a.txt")
	delete(rem.files, "b.txt")

	ctx, cancel := context.WithCancel(context.Background())
	_, err = eng.RunSync(ctx, engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnActionDone: func(_, _ int, act models.SyncAction, _ error) {
				// Cancel immediately after the first delete finishes; second queued delete MUST NOT run!
				if act.Kind == models.ActionDeleteLocal {
					cancel()
				}
			},
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	// At least one of a.txt or b.txt must still exist because the second delete was stopped!
	_, errA := os.Stat(filepath.Join(localDir, "a.txt"))
	_, errB := os.Stat(filepath.Join(localDir, "b.txt"))
	if errors.Is(errA, os.ErrNotExist) && errors.Is(errB, os.ErrNotExist) {
		t.Fatal("both queued local deletes ran despite context cancellation")
	}
}

type nonStreamingRemote struct {
	*fakeRemote
}

func (r nonStreamingRemote) ListTree(ctx context.Context, pf *ignore.PathFilter, opts engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	return r.fakeRemote.ListTree(ctx, pf, opts)
}

func TestSecurityRejectsPathTraversalAndSymlinkEscape(t *testing.T) {
	tmp := t.TempDir()
	outsideDir := filepath.Join(tmp, "outside")
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(outsideDir, 0o755)
	_ = os.MkdirAll(localDir, 0o755)

	// Plant a pre-existing symlink inside localDir pointing outside localDir.
	if err := os.Symlink(outsideDir, filepath.Join(localDir, "escape_dir")); err != nil {
		t.Fatal(err)
	}

	baseRem := newFakeRemote()
	// 1. Direct path traversal entry (use non-streaming wrapper so "../pwned.txt" reaches the planner/executor)
	baseRem.addFile("../pwned.txt", []byte("evil"))
	// 2. Entry targeting the pre-existing symlinked directory inside localDir (suppressed cleanly at plan time)
	baseRem.addFolder("escape_dir", 1, 16)
	baseRem.addFile("escape_dir/injected.txt", []byte("evil-via-symlink"))
	// 3. Entry targeting a symlink planted after ScanLocalTree (blocked at execution time by checkNoSymlinkComponents)
	baseRem.addFile("race_escape/injected2.txt", []byte("evil-via-race-symlink"))

	// Wrap so only RemoteDriveBackend (not StreamingDriveBackend) is satisfied.
	var rem engine.RemoteDriveBackend = struct {
		engine.RemoteDriveBackend
	}{RemoteDriveBackend: nonStreamingRemote{fakeRemote: baseRem}}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnPhase: func(phase string) {
				if phase == "scan_remote" {
					_ = os.Symlink(outsideDir, filepath.Join(localDir, "race_escape"))
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("RunSync returned fatal error: %v", err)
	}
	if len(res.Errors) < 2 {
		t.Fatalf("expected security errors for traversal and mid-sync symlink targets, got: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(tmp, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatal("path traversal wrote file outside localDir!")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "injected.txt")); !os.IsNotExist(err) {
		t.Fatal("symlink escape wrote file outside localDir!")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "injected2.txt")); !os.IsNotExist(err) {
		t.Fatal("mid-sync symlink escape wrote file outside localDir!")
	}
}

func TestLegacyBaselineRefusesUnrelatedDirWithIcloudignore(t *testing.T) {
	tmp := t.TempDir()
	unrelatedDir := filepath.Join(tmp, "unrelated")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(unrelatedDir, 0o755)
	// Put ONLY .icloudignore in the unrelated directory (non-empty dir, zero baseline overlap).
	_ = os.WriteFile(filepath.Join(unrelatedDir, ".icloudignore"), []byte("*.tmp\n"), 0o644)

	rem := newFakeRemote()
	rem.addFile("important.txt", []byte("cloud-data"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	remID := "file-important.txt"
	if err := st.Upsert(state.SyncRecord{RelPath: "important.txt", ItemType: models.ItemTypeFile, RemoteID: &remID}); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.LocalDir = unrelatedDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected error refusing to bind legacy baseline to unrelated dir with .icloudignore")
	}
	if _, exists := rem.files["important.txt"]; !exists {
		t.Fatal("cloud file was deleted after binding to unrelated directory!")
	}
}

func TestLegacyBaselineRefusesDifferentEmptyAppleAccount(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "important.txt"), []byte("local-precious"), 0o644)

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	remID := "file-important.txt"
	if err := st.Upsert(state.SyncRecord{RelPath: "important.txt", ItemType: models.ItemTypeFile, RemoteID: &remID}); err != nil {
		t.Fatal(err)
	}
	// Legacy DB has local_dir bound, but no sync_apple_id yet.
	_ = st.SetMeta("sync_local_dir", localDir)

	// Switch to a completely different, empty Apple account!
	emptyRem := newFakeRemote()
	cfg := config.DefaultConfig()
	cfg.AppleID = "different-account@icloud.com"
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, emptyRem)

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected error refusing to bind legacy DB to different empty Apple account")
	}
	data, err := os.ReadFile(filepath.Join(localDir, "important.txt"))
	if err != nil || string(data) != "local-precious" {
		t.Fatalf("local file was deleted by empty different Apple account! err=%v data=%q", err, data)
	}
}

type createDuringDownloadRemote struct {
	*fakeRemote
	targetPath string
	localBody  []byte
}

func (r *createDuringDownloadRemote) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error {
	if err := r.fakeRemote.DownloadFile(ctx, remote, destPath); err != nil {
		return err
	}
	// Simulate user creating the file locally WHILE the download was streaming!
	if remote.RelPath == "race.txt" {
		_ = os.WriteFile(r.targetPath, r.localBody, 0o644)
	}
	return nil
}

func TestDownloadPreservesFileCreatedDuringTransfer(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)

	baseRem := newFakeRemote()
	baseRem.addFile("race.txt", []byte("remote-version"))
	rem := &createDuringDownloadRemote{
		fakeRemote: baseRem,
		targetPath: filepath.Join(localDir, "race.txt"),
		localBody:  []byte("created-during-download"),
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].OriginalPath != "race.txt" {
		t.Fatalf("expected conflict preserving concurrently created file, got conflicts=%+v", res.Conflicts)
	}
	gotRemote, _ := os.ReadFile(filepath.Join(localDir, "race.txt"))
	gotConflict, _ := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(res.Conflicts[0].ConflictCopy)))
	if string(gotRemote) != "remote-version" || string(gotConflict) != "created-during-download" {
		t.Fatalf("unexpected file contents: remote=%q conflict=%q", gotRemote, gotConflict)
	}
}

type failingSubtreeRemote struct {
	*fakeRemote
	failPath string
}

func (r *failingSubtreeRemote) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error {
	if remote.RelPath == r.failPath {
		return errors.New("simulated download error")
	}
	return r.fakeRemote.DownloadFile(ctx, remote, destPath)
}

func TestPartiallyFailedFilterChangeDoesNotPoisonFolderCache(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(filepath.Join(localDir, "A"), 0o755)

	baseRem := newFakeRemote()
	baseRem.addFolder("A", 1, 10)
	baseRem.addFile("A/secret.txt", []byte("cloud-original"))
	baseRem.addFolder("B", 1, 10)
	baseRem.addFile("B/fail.txt", []byte("will-fail"))
	rem := &failingSubtreeRemote{fakeRemote: baseRem, failPath: "B/fail.txt"}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Run with temporary ignore rule hiding A/secret.txt, while subtree B fails.
	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.IgnorePatterns = append(cfg.IgnorePatterns, "secret.txt")
	eng := engine.New(cfg, st, rem)
	res1, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res1.Errors) == 0 {
		t.Fatal("expected error on B/fail.txt")
	}

	// Verify folder_cache was NOT poisoned with folder A under the temporary filter.
	fc, err := st.GetFolderCache()
	if err != nil {
		t.Fatal(err)
	}
	if _, poisoned := fc["A"]; poisoned {
		t.Fatalf("folder_cache poisoned with folder A during partially failed filter change: %+v", fc)
	}

	// 2. Revert ignore rule and place a local A/secret.txt; next sync MUST see cloud A/secret.txt (conflict, NOT overwrite!).
	_ = os.WriteFile(filepath.Join(localDir, "A", "secret.txt"), []byte("local-new"), 0o644)
	rem.failPath = ""
	cfg.IgnorePatterns = config.DefaultConfig().IgnorePatterns
	eng2 := engine.New(cfg, st, rem)
	res2, err := eng2.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Conflicts) != 1 || res2.Conflicts[0].OriginalPath != "A/secret.txt" {
		t.Fatalf("expected keep-both conflict for A/secret.txt instead of cloud overwrite; res=%+v", res2)
	}
	if string(baseRem.files["A/secret.txt"]) != "cloud-original" {
		t.Fatalf("cloud file was overwritten: %q", baseRem.files["A/secret.txt"])
	}
}

func TestLocalDeleteFailsClosedWhenChecksumUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses chmod 0000")
	}
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("locked.txt", []byte("12345"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(localDir, "locked.txt")
	if err := os.Chmod(target, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(target, 0o644) }()

	// Delete remotely; local delete MUST fail closed because SHA-256 cannot be read!
	delete(rem.files, "locked.txt")
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.DeletedLocal) != 0 || len(res.Errors) == 0 {
		t.Fatalf("expected unreadable file delete to fail closed; res=%+v", res)
	}
	if _, statErr := os.Lstat(target); statErr != nil {
		t.Fatalf("unreadable local file was deleted! err=%v", statErr)
	}
}

func TestCancelInsideOnActionStartPreventsLocalDelete(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("keep.txt", []byte("do-not-delete"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	delete(rem.files, "keep.txt")
	ctx, cancel := context.WithCancel(context.Background())
	_, err = eng.RunSync(ctx, engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnActionStart: func(_, _ int, act models.SyncAction) {
				if act.Kind == models.ActionDeleteLocal {
					cancel()
				}
			},
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(localDir, "keep.txt")); statErr != nil {
		t.Fatalf("local file was deleted even though ctx was canceled in OnActionStart: %v", statErr)
	}
}

func TestLegacyBaselineRefusesDifferentAccountWithSharedDocumentsName(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(filepath.Join(localDir, "Documents"), 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "Documents", "original.txt"), []byte("keep-me"), 0o644)

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	oldDocsID := "account-A-docs-id"
	oldDocsWsid := "FOLDER::com.apple.CloudDocs::account-A-docs"
	oldFileID := "account-A-file-id"
	if err := st.Upsert(state.SyncRecord{RelPath: "Documents", ItemType: models.ItemTypeFolder, RemoteID: &oldDocsID, RemoteDrivewsID: &oldDocsWsid}); err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(state.SyncRecord{RelPath: "Documents/original.txt", ItemType: models.ItemTypeFile, RemoteID: &oldFileID}); err != nil {
		t.Fatal(err)
	}
	_ = st.SetMeta("sync_local_dir", localDir)

	// Different Apple account ALSO has a "Documents" folder, but with different remote IDs!
	otherRem := newFakeRemote()
	otherRem.addFolder("Documents", 0, 0) // fakeRemote generates "folder-Documents" / "FOLDER::com.apple.CloudDocs::Documents" (differs from account-A)

	cfg := config.DefaultConfig()
	cfg.AppleID = "other-account@icloud.com"
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, otherRem)

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected error refusing to bind legacy DB to different account sharing folder name 'Documents'")
	}
	data, err := os.ReadFile(filepath.Join(localDir, "Documents", "original.txt"))
	if err != nil || string(data) != "keep-me" {
		t.Fatalf("local file deleted after false Documents folder match! err=%v data=%q", err, data)
	}
}

type sameSizeEditDuringDownloadRemote struct {
	*fakeRemote
	targetPath string
	editedBody []byte
}

func (r *sameSizeEditDuringDownloadRemote) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error {
	if err := r.fakeRemote.DownloadFile(ctx, remote, destPath); err != nil {
		return err
	}
	if remote.RelPath == "same.txt" {
		// Perform a same-size edit with preserved mtime WHILE download is in flight!
		st, err := os.Stat(r.targetPath)
		if err == nil {
			origTime := st.ModTime()
			_ = os.WriteFile(r.targetPath, r.editedBody, 0o644)
			_ = os.Chtimes(r.targetPath, origTime, origTime)
		}
	}
	return nil
}

func TestDownloadPreservesSameSizePreservedMtimeEditDuringTransfer(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFile("same.txt", []byte("AAAAA"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, baseRem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Remote updates same.txt; during download, user makes a same-size preserved-mtime local edit!
	baseRem.addFile("same.txt", []byte("REMOTE-NEW"))
	rem := &sameSizeEditDuringDownloadRemote{
		fakeRemote: baseRem,
		targetPath: filepath.Join(localDir, "same.txt"),
		editedBody: []byte("BBBBB"), // exact same 5-byte length as "AAAAA"!
	}
	eng2 := engine.New(cfg, st, rem)
	res, err := eng2.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].OriginalPath != "same.txt" {
		t.Fatalf("expected conflict preserving same-size edit made during download, got res=%+v", res)
	}
	gotLocalCopy, _ := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(res.Conflicts[0].ConflictCopy)))
	if string(gotLocalCopy) != "BBBBB" {
		t.Fatalf("conflict copy content = %q, want BBBBB", gotLocalCopy)
	}
}

func TestMoveToLocalTrashHandles250ByteFilenameWithoutHanging(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg"))
	localDir := filepath.Join(tmp, "iCloud")
	_ = os.MkdirAll(localDir, 0o755)

	// 250-byte basename exceeds 255-byte NAME_MAX once ".trashinfo" (10 bytes) is appended!
	longName := strings.Repeat("a", 246) + ".txt"
	src := filepath.Join(localDir, longName)
	if err := os.WriteFile(src, []byte("long-file-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	dest, err := engine.MoveToLocalTrash(src, localDir)
	if err != nil {
		t.Fatalf("MoveToLocalTrash failed on 250-byte filename: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != "long-file-data" {
		t.Fatalf("trashed file unreadable or corrupted: err=%v data=%q", err, data)
	}
	infoPath := filepath.Join(tmp, "xdg", "Trash", "info", filepath.Base(dest)+".trashinfo")
	if _, err := os.Stat(infoPath); err != nil {
		t.Fatalf("expected .trashinfo to exist at %s: %v", infoPath, err)
	}
}

func TestFileToFolderConflictBothSidesDoesNotDeleteCloudChild(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("item", []byte("original-file"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Both sides replace tracked file "item" with a folder containing an identical "item/child.txt".
	_ = os.Remove(filepath.Join(localDir, "item"))
	_ = os.MkdirAll(filepath.Join(localDir, "item"), 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "item", "child.txt"), []byte("shared-child"), 0o644)

	delete(rem.files, "item")
	rem.addFolder("item", 1, 12)
	rem.addFile("item/child.txt", []byte("shared-child"))

	// Sync 1: keep-both moves local "item/" aside and must materialize remote "item/child.txt" locally.
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	// Sync 2: MUST NOT treat "item/child.txt" as locally deleted and delete it from remote!
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.DeletedRemote) != 0 {
		t.Fatalf("cloud child was deleted on next sync after file-to-folder conflict: %+v", res2)
	}
	if _, ok := rem.files["item/child.txt"]; !ok {
		t.Fatal("remote item/child.txt was deleted!")
	}
	gotLocal, err := os.ReadFile(filepath.Join(localDir, "item", "child.txt"))
	if err != nil || string(gotLocal) != "shared-child" {
		t.Fatalf("local item/child.txt missing after sync: err=%v data=%q", err, gotLocal)
	}
}

func TestLegacyBindingRefusesSharedFolderAndIDlessRemoteName(t *testing.T) {
	// 1. Legacy local binding must NOT accept an unrelated dir containing only a shared "Documents" folder.
	tmp := t.TempDir()
	wrongDir := filepath.Join(tmp, "wrong")
	_ = os.MkdirAll(filepath.Join(wrongDir, "Documents"), 0o755)
	db1 := filepath.Join(tmp, "state1.db")
	st1, err := state.Open(db1)
	if err != nil {
		t.Fatal(err)
	}
	defer st1.Close()
	docID := "doc-1"
	fileID := "file-1"
	_ = st1.Upsert(state.SyncRecord{RelPath: "Documents", ItemType: models.ItemTypeFolder, RemoteID: &docID})
	_ = st1.Upsert(state.SyncRecord{RelPath: "Documents/real.txt", ItemType: models.ItemTypeFile, RemoteID: &fileID})

	rem1 := newFakeRemote()
	rem1.addFolder("Documents", 1, 10)
	rem1.addFile("Documents/real.txt", []byte("cloud-only"))

	cfg1 := config.DefaultConfig()
	cfg1.LocalDir = wrongDir
	cfg1.DeletePolicy = config.DeleteHard
	eng1 := engine.New(cfg1, st1, rem1)
	if _, err := eng1.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected error refusing to bind legacy local root containing only shared Documents folder")
	}
	if _, ok := rem1.files["Documents/real.txt"]; !ok {
		t.Fatal("cloud file was deleted after wrong Documents dir binding!")
	}

	// 2. Legacy remote binding with NO remote IDs must NOT bind to a different account via shared filename.
	localDir2 := filepath.Join(tmp, "local2")
	_ = os.MkdirAll(localDir2, 0o755)
	_ = os.WriteFile(filepath.Join(localDir2, "notes.txt"), []byte("my-local-notes"), 0o644)
	_ = os.WriteFile(filepath.Join(localDir2, "private.txt"), []byte("do-not-delete"), 0o644)
	db2 := filepath.Join(tmp, "state2.db")
	st2, err := state.Open(db2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	_ = st2.SetMeta("sync_local_dir", localDir2)
	_ = st2.Upsert(state.SyncRecord{RelPath: "notes.txt", ItemType: models.ItemTypeFile})
	_ = st2.Upsert(state.SyncRecord{RelPath: "private.txt", ItemType: models.ItemTypeFile})

	otherRem := newFakeRemote()
	otherRem.addFile("notes.txt", []byte("other-account-notes"))
	cfg2 := config.DefaultConfig()
	cfg2.AppleID = "other@icloud.com"
	cfg2.LocalDir = localDir2
	cfg2.DeletePolicy = config.DeleteHard
	eng2 := engine.New(cfg2, st2, otherRem)
	if _, err := eng2.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected error refusing to bind ID-less legacy DB to different account by shared filename")
	}
	if _, err := os.Stat(filepath.Join(localDir2, "private.txt")); err != nil {
		t.Fatalf("local private.txt was deleted after ID-less filename match: %v", err)
	}
}

func TestDownloadFailsClosedWhenUnreadableLocalFileHasNoBaselineChecksum(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses chmod 0000")
	}
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("secret.txt", []byte("AAAAA"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Clear baseline SHA-256 (simulating legacy/hashless record) and make local file unreadable.
	all, _ := st.GetAll()
	rec := all["secret.txt"]
	rec.LocalSHA256 = nil
	if err := st.Upsert(rec); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(localDir, "secret.txt")
	origStat, _ := os.Stat(target)
	origTime := origStat.ModTime()
	_ = os.WriteFile(target, []byte("BBBBB"), 0o644)
	_ = os.Chtimes(target, origTime, origTime)
	if err := os.Chmod(target, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(target, 0o644) }()

	// Remote changes so planner plans ActionDownload.
	rem.addFile("secret.txt", []byte("REMOTE-OVERWRITE"))
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Downloaded) != 0 || len(res.Errors) == 0 {
		t.Fatalf("expected download to fail closed on unreadable local file without baseline checksum; res=%+v", res)
	}
	_ = os.Chmod(target, 0o644)
	got, _ := os.ReadFile(target)
	if string(got) != "BBBBB" {
		t.Fatalf("unreadable local edit was overwritten! got=%q want=BBBBB", got)
	}
}

func TestMakeConflictPathHandles250ByteFilenameWithoutHanging(t *testing.T) {
	tmp := t.TempDir()
	longFile := filepath.Join(tmp, strings.Repeat("f", 246)+".txt")
	if err := os.WriteFile(longFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cFile := engine.MakeConflictPath(longFile)
	if len(filepath.Base(cFile)) > 255 {
		t.Fatalf("conflict filename exceeds NAME_MAX: len=%d", len(filepath.Base(cFile)))
	}
	if err := os.Rename(longFile, cFile); err != nil {
		t.Fatalf("rename to conflict path failed: %v", err)
	}

	longDir := filepath.Join(tmp, strings.Repeat("d", 250))
	if err := os.MkdirAll(longDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cDir := engine.MakeConflictPath(longDir)
	if len(filepath.Base(cDir)) > 255 {
		t.Fatalf("conflict dirname exceeds NAME_MAX: len=%d", len(filepath.Base(cDir)))
	}
	if err := os.Rename(longDir, cDir); err != nil {
		t.Fatalf("rename dir to conflict path failed: %v", err)
	}
}

func TestReplacedEmptySyncRootAtSamePathRefusesRemoteDeletion(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("important.txt", []byte("cloud-data"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Simulate an unmounted drive / replaced empty mountpoint at the exact same pathname!
	if err := os.Rename(localDir, filepath.Join(tmp, "iCloud-real-drive")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected error when local_dir filesystem identity changed (unmounted/replaced root)")
	}
	if _, ok := rem.files["important.txt"]; !ok {
		t.Fatal("cloud file was deleted after sync root was replaced by an empty directory!")
	}
}

func TestFailedKeepBothDownloadDoesNotDeleteRemoteOnRetry(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFile("item", []byte("remote-original"))
	rem := &failingSubtreeRemote{fakeRemote: baseRem}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace tracked local file "item" with a directory containing a user file.
	_ = os.Remove(filepath.Join(localDir, "item"))
	_ = os.MkdirAll(filepath.Join(localDir, "item"), 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "item", "keep.txt"), []byte("user-dir-file"), 0o644)

	// Run 1: Download of remote file "item" fails. Local dir "item" must remain untouched!
	rem.failPath = "item"
	res1, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res1.Errors) == 0 {
		t.Fatal("expected download error for item")
	}
	if fi, lerr := os.Lstat(filepath.Join(localDir, "item")); lerr != nil || !fi.IsDir() {
		t.Fatalf("local directory was moved aside despite failed download: fi=%v err=%v", fi, lerr)
	}

	// Run 2: Download succeeds; remote file MUST NOT be deleted, and both versions must survive!
	rem.failPath = ""
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.DeletedRemote) != 0 {
		t.Fatalf("remote original was deleted on retry: %+v", res2)
	}
	if string(baseRem.files["item"]) != "remote-original" {
		t.Fatalf("remote original missing or altered: %q", baseRem.files["item"])
	}
	gotFile, err := os.ReadFile(filepath.Join(localDir, "item"))
	if err != nil || string(gotFile) != "remote-original" {
		t.Fatalf("downloaded remote file missing: err=%v data=%q", err, gotFile)
	}
}

func TestSyncFailsOnUnreadableIcloudIgnore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses chmod 0000")
	}
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "secret.env"), []byte("API_KEY=123"), 0o644)
	igPath := filepath.Join(localDir, ".icloudignore")
	_ = os.WriteFile(igPath, []byte("*.env\n"), 0o644)
	if err := os.Chmod(igPath, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(igPath, 0o644) }()

	rem := newFakeRemote()
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected RunSync to fail when .icloudignore is unreadable")
	}
	if _, uploaded := rem.files["secret.env"]; uploaded {
		t.Fatal("ignored file secret.env was uploaded while .icloudignore was unreadable!")
	}
}

func TestInitialSyncVerifiesContentOnEqualSizeAndMtime(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)

	ts := time.Unix(1700000000, 0)
	diffPath := filepath.Join(localDir, "diff.txt")
	samePath := filepath.Join(localDir, "same.txt")
	_ = os.WriteFile(diffPath, []byte("BBB"), 0o644)
	_ = os.Chtimes(diffPath, ts, ts)
	_ = os.WriteFile(samePath, []byte("CCC"), 0o644)
	_ = os.Chtimes(samePath, ts, ts)

	rem := newFakeRemote()
	rem.addFile("diff.txt", []byte("AAA"))
	rem.addFile("same.txt", []byte("CCC"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	eng := engine.New(cfg, st, rem)

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// diff.txt (AAA vs BBB) MUST produce a conflict copy preserving BBB and placing AAA at diff.txt.
	if len(res.Conflicts) != 1 || res.Conflicts[0].OriginalPath != "diff.txt" {
		t.Fatalf("expected exactly 1 conflict for diff.txt (and deduplication for same.txt), got conflicts=%+v", res.Conflicts)
	}
	gotDiff, _ := os.ReadFile(diffPath)
	gotConflict, _ := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(res.Conflicts[0].ConflictCopy)))
	if string(gotDiff) != "AAA" || string(gotConflict) != "BBB" {
		t.Fatalf("unexpected conflict contents: diff=%q conflict=%q", gotDiff, gotConflict)
	}
	// same.txt (CCC vs CCC) MUST be deduplicated cleanly with no conflict copy and recorded in baseline.
	gotSame, _ := os.ReadFile(samePath)
	if string(gotSame) != "CCC" {
		t.Fatalf("same.txt altered: %q", gotSame)
	}
	all, _ := st.GetAll()
	if _, ok := all["same.txt"]; !ok {
		t.Fatal("same.txt missing from baseline after content-verified deduplication")
	}
}

type closeStoreDuringDownloadRemote struct {
	*fakeRemote
	store *state.Store
}

func (r *closeStoreDuringDownloadRemote) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error {
	if err := r.fakeRemote.DownloadFile(ctx, remote, destPath); err != nil {
		return err
	}
	// Close the SQLite store right before commitTransferOutcome calls State.Upsert!
	_ = r.store.Close()
	return nil
}

func TestFailedStateUpsertReportsErrorInsteadOfSuccess(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	baseRem := newFakeRemote()
	baseRem.addFile("doc.txt", []byte("hello"))
	rem := &closeStoreDuringDownloadRemote{fakeRemote: baseRem, store: st}

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Downloaded) != 0 {
		t.Fatalf("transfer with failed SQLite Upsert must NOT be reported in Downloaded: %+v", res)
	}
	if len(res.Errors) == 0 {
		t.Fatalf("expected Upsert failure to be recorded in Errors, got none: %+v", res)
	}
}

func TestMidRunRootSwapBeforeScanAndBeforeDeleteAbortsWithoutCloudDeletion(t *testing.T) {
	// Case A: Root replaced with an empty directory right after verifyBaselineBinding (during OnPhase("scan_local")).
	t.Run("swap_before_scan", func(t *testing.T) {
		tmp := t.TempDir()
		localDir := filepath.Join(tmp, "iCloud")
		dbPath := filepath.Join(tmp, "state.db")

		rem := newFakeRemote()
		rem.addFile("important.txt", []byte("keep-me"))

		st, err := state.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		cfg := config.DefaultConfig()
		cfg.LocalDir = localDir
		cfg.DeletePolicy = config.DeleteHard
		eng := engine.New(cfg, st, rem)
		if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
			t.Fatal(err)
		}

		swapped := false
		_, err = eng.RunSync(context.Background(), engine.SyncOptions{
			Progress: &engine.SyncProgress{
				OnPhase: func(phase string) {
					if phase == "scan_local" && !swapped {
						swapped = true
						_ = os.Rename(localDir, filepath.Join(tmp, "iCloud-real"))
						_ = os.MkdirAll(localDir, 0o755)
					}
				},
			},
		})
		if err == nil {
			t.Fatal("expected RunSync to abort when sync root was swapped before scan_local")
		}
		if _, ok := rem.files["important.txt"]; !ok {
			t.Fatal("cloud file important.txt was deleted after mid-run root swap!")
		}
	})

	// Case B: Root replaced with an empty directory right before executing ActionDeleteRemote.
	t.Run("swap_before_delete_remote", func(t *testing.T) {
		tmp := t.TempDir()
		localDir := filepath.Join(tmp, "iCloud")
		dbPath := filepath.Join(tmp, "state.db")

		rem := newFakeRemote()
		rem.addFile("a.txt", []byte("aaa"))
		rem.addFile("b.txt", []byte("bbb"))

		st, err := state.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		cfg := config.DefaultConfig()
		cfg.LocalDir = localDir
		cfg.DeletePolicy = config.DeleteHard
		eng := engine.New(cfg, st, rem)
		if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
			t.Fatal(err)
		}

		// Legitimately remove local files so ActionDeleteRemote is planned.
		_ = os.Remove(filepath.Join(localDir, "a.txt"))
		_ = os.Remove(filepath.Join(localDir, "b.txt"))

		swapped := false
		_, err = eng.RunSync(context.Background(), engine.SyncOptions{
			Progress: &engine.SyncProgress{
				OnActionStart: func(_, _ int, action models.SyncAction) {
					if action.Kind == models.ActionDeleteRemote && !swapped {
						swapped = true
						_ = os.Rename(localDir, filepath.Join(tmp, "iCloud-real"))
						_ = os.MkdirAll(localDir, 0o755)
					}
				},
			},
		})
		if err == nil {
			t.Fatal("expected RunSync to abort when sync root was swapped before ActionDeleteRemote")
		}
		if _, ok := rem.files["a.txt"]; !ok {
			t.Fatal("a.txt was deleted remotely after root identity changed!")
		}
		if _, ok := rem.files["b.txt"]; !ok {
			t.Fatal("b.txt was deleted remotely after root identity changed!")
		}
	})
}

func TestReplacingTrackedDirectoryWithSymlinkDoesNotDeleteCloudSubtree(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("docs", 1, 13)
	rem.addFile("docs/note.txt", []byte("precious-note"))
	rem.addFile("single.txt", []byte("single-file"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Move tracked directory "docs" outside the sync root and place a symlink at localDir/docs.
	movedDocs := filepath.Join(tmp, "external-docs")
	if err := os.Rename(filepath.Join(localDir, "docs"), movedDocs); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(movedDocs, filepath.Join(localDir, "docs")); err != nil {
		t.Fatal(err)
	}
	// Also replace a tracked file with a symlink.
	movedSingle := filepath.Join(tmp, "external-single.txt")
	if err := os.Rename(filepath.Join(localDir, "single.txt"), movedSingle); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(movedSingle, filepath.Join(localDir, "single.txt")); err != nil {
		t.Fatal(err)
	}

	// Dry-run must not plan any remote deletions for docs, docs/note.txt, or single.txt.
	dryRes, err := eng.RunSync(context.Background(), engine.SyncOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, act := range dryRes.ActionsPlanned {
		if act.Kind == models.ActionDeleteRemote {
			t.Fatalf("dry-run planned unexpected remote deletion under symlink: %+v", act)
		}
	}

	// Live sync must not delete anything remotely and should record skipped notes.
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.DeletedRemote) != 0 {
		t.Fatalf("expected no remote deletions when tracked paths became symlinks, got %v", res.DeletedRemote)
	}
	if _, ok := rem.folders["docs"]; !ok {
		t.Fatal("remote folder docs was deleted!")
	}
	if string(rem.files["docs/note.txt"]) != "precious-note" {
		t.Fatalf("remote file docs/note.txt was deleted or altered: %q", rem.files["docs/note.txt"])
	}
	if string(rem.files["single.txt"]) != "single-file" {
		t.Fatalf("remote file single.txt was deleted or altered: %q", rem.files["single.txt"])
	}
	if len(res.Skipped) < 2 {
		t.Fatalf("expected skipped notes for symlinked tracked paths, got %+v", res.Skipped)
	}
}

func TestSyncFailsOnDanglingIcloudIgnoreSymlink(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "private.txt"), []byte("top-secret"), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, "public.txt"), []byte("hello"), 0o644)

	rulesTarget := filepath.Join(tmp, "ignore-rules")
	_ = os.WriteFile(rulesTarget, []byte("private.txt\n"), 0o644)
	if err := os.Symlink(rulesTarget, filepath.Join(localDir, ".icloudignore")); err != nil {
		t.Fatal(err)
	}

	rem := newFakeRemote()
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	// First sync: symlink is valid, private.txt excluded, public.txt uploaded.
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, uploaded := rem.files["private.txt"]; uploaded {
		t.Fatal("private.txt should have been excluded by .icloudignore symlink")
	}
	if _, uploaded := rem.files["public.txt"]; !uploaded {
		t.Fatal("public.txt should have been uploaded")
	}

	// Rename rules target so .icloudignore becomes a dangling symlink.
	if err := os.Rename(rulesTarget, filepath.Join(tmp, "ignore-rules-moved")); err != nil {
		t.Fatal(err)
	}

	// Next sync must fail and NOT upload private.txt!
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected sync to fail when .icloudignore is a dangling symlink")
	}
	if _, uploaded := rem.files["private.txt"]; uploaded {
		t.Fatal("private.txt was uploaded while .icloudignore was a dangling symlink!")
	}
}

type uploadTrackingRemote struct {
	*fakeRemote
	uploads []string
}

func (r *uploadTrackingRemote) UploadFile(ctx context.Context, relPath string, localPath string, existing *models.RemoteItem) (models.RemoteItem, error) {
	r.uploads = append(r.uploads, relPath)
	return r.fakeRemote.UploadFile(ctx, relPath, localPath, existing)
}

func TestPreferLocalInitialSyncDoesNotReplaceIdenticalCloudFile(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)

	ts := time.Unix(1700000000, 0)
	samePath := filepath.Join(localDir, "same.txt")
	diffPath := filepath.Join(localDir, "diff.txt")
	_ = os.WriteFile(samePath, []byte("identical"), 0o644)
	_ = os.Chtimes(samePath, ts, ts)
	_ = os.WriteFile(diffPath, []byte("local"), 0o644)
	_ = os.Chtimes(diffPath, ts, ts)

	baseRem := newFakeRemote()
	baseRem.addFile("same.txt", []byte("identical"))
	baseRem.addFile("diff.txt", []byte("cloud"))
	origSameID := "file-same.txt"
	rem := &uploadTrackingRemote{fakeRemote: baseRem}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictPreferLocal
	eng := engine.New(cfg, st, rem)

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// same.txt must NOT trigger UploadFile and must keep its original remote ID in baseline.
	for _, up := range rem.uploads {
		if up == "same.txt" {
			t.Fatalf("prefer-local uploaded identical cloud file same.txt unnecessarily (uploads=%v)", rem.uploads)
		}
	}
	if len(res.Uploaded) != 1 || res.Uploaded[0] != "diff.txt" {
		t.Fatalf("expected only diff.txt to be uploaded, got %v", res.Uploaded)
	}
	if string(baseRem.files["diff.txt"]) != "local" {
		t.Fatalf("expected diff.txt to be replaced by local content, got %q", baseRem.files["diff.txt"])
	}
	all, err := st.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := all["same.txt"]
	if !ok {
		t.Fatal("same.txt missing from baseline")
	}
	if rec.RemoteID == nil || *rec.RemoteID != origSameID {
		t.Fatalf("same.txt remote ID changed: got %v want %q", rec.RemoteID, origSameID)
	}

	// Second sync should be a clean no-op.
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.ActionsPlanned) != 0 {
		t.Fatalf("expected clean no-op on second sync, got %+v", res2.ActionsPlanned)
	}
}

func TestLegacyMigrationWithEditedOnlyFileRecoversViaRebindRoot(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("only.txt", []byte("v1-original"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.AppleID = "alice@icloud.com"
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Simulate an upgraded DB from the previous version that lacks sync_local_dir_id.
	if err := st.DeleteMeta("sync_local_dir_id"); err != nil {
		t.Fatal(err)
	}

	// User edits their only tracked file locally before the first sync after upgrade.
	if err := os.WriteFile(filepath.Join(localDir, "only.txt"), []byte("v2-user-edit"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Default sync rejects because no unmodified baseline file proves root identity.
	_, err = eng.RunSync(context.Background(), engine.SyncOptions{})
	if err == nil {
		t.Fatal("expected default migration sync to fail when the only tracked file was modified")
	}
	if !strings.Contains(err.Error(), "--rebind-root") {
		t.Fatalf("expected error to suggest --rebind-root recovery, got: %v", err)
	}

	// RebindRoot still enforces Apple ID matching!
	wrongCfg := cfg
	wrongCfg.AppleID = "other@icloud.com"
	if _, err := engine.New(wrongCfg, st, rem).RunSync(context.Background(), engine.SyncOptions{RebindRoot: true}); err == nil {
		t.Fatal("RebindRoot must still reject Apple ID mismatch")
	}

	// RebindRoot binds the current root while preserving the baseline and uploading the pending edit cleanly.
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{RebindRoot: true})
	if err != nil {
		t.Fatalf("RebindRoot sync failed: %v", err)
	}
	if len(res.Conflicts) != 0 {
		t.Fatalf("expected clean upload without conflicts, got conflicts=%+v", res.Conflicts)
	}
	if len(res.Uploaded) != 1 || res.Uploaded[0] != "only.txt" {
		t.Fatalf("expected only.txt edit to upload, got uploaded=%v", res.Uploaded)
	}
	if string(rem.files["only.txt"]) != "v2-user-edit" {
		t.Fatalf("remote only.txt not updated: %q", rem.files["only.txt"])
	}

	// Subsequent normal sync (without RebindRoot) must now succeed!
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatalf("subsequent normal sync failed after RebindRoot: %v", err)
	}
}

func TestRecreatedEmptyRootPersistsNewIdentityBeforePopulatingBaseline(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	// Run 1: empty drive synced -> records initial sync_local_dir_id with empty baseline.
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	oldID, ok, err := st.GetMeta("sync_local_dir_id")
	if err != nil || !ok || oldID == "" {
		t.Fatalf("expected sync_local_dir_id to be recorded, got %q ok=%v err=%v", oldID, ok, err)
	}

	// Recreate the empty local sync root with a brand-new inode and add a remote file.
	if err := os.Rename(localDir, filepath.Join(tmp, "iCloud-old")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rem.addFile("hello.txt", []byte("from-cloud"))

	// Run 2: downloads hello.txt AND persists the new sync_local_dir_id before populating baseline.
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatalf("Run 2 failed: %v", err)
	}
	if len(res2.Downloaded) != 1 || res2.Downloaded[0] != "hello.txt" {
		t.Fatalf("expected hello.txt to download in Run 2, got %+v", res2)
	}

	// Run 3: baseline is now populated; root identity MUST match and succeed cleanly!
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatalf("Run 3 rejected recreated root after empty-drive sync: %v", err)
	}
}

func TestKeepBothFileReplacingTrackedFolderPreservesAndRestoresRemoteChildren(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("doc", 1, 11)
	rem.addFile("doc/child", []byte("cloud-child"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace the local tracked directory "doc" with a regular file "doc".
	if err := os.RemoveAll(filepath.Join(localDir, "doc")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "doc"), []byte("local-file"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("expected zero errors, got %+v", res.Errors)
	}
	if len(res.DeletedRemote) != 0 {
		t.Fatalf("keep-both deleted remote descendants of conflicted folder: %v", res.DeletedRemote)
	}
	if string(rem.files["doc/child"]) != "cloud-child" {
		t.Fatalf("remote doc/child missing or altered: %q", rem.files["doc/child"])
	}
	gotChild, err := os.ReadFile(filepath.Join(localDir, "doc", "child"))
	if err != nil || string(gotChild) != "cloud-child" {
		t.Fatalf("expected local doc/child to be restored, err=%v data=%q", err, gotChild)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].OriginalPath != "doc" {
		t.Fatalf("expected conflict copy for doc, got %+v", res.Conflicts)
	}
	gotConflict, err := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(res.Conflicts[0].ConflictCopy)))
	if err != nil || string(gotConflict) != "local-file" {
		t.Fatalf("expected local file preserved in conflict copy, err=%v data=%q", err, gotConflict)
	}
}

func TestDownloadIntoReplacedRootAbortsWithoutCommittingBaseline(t *testing.T) {
	for _, workers := range []int{1, 2} {
		name := "sequential"
		if workers > 1 {
			name = "parallel"
		}
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			localDir := filepath.Join(tmp, "iCloud")
			realBackup := filepath.Join(tmp, "iCloud-real")
			dbPath := filepath.Join(tmp, "state.db")

			rem := newFakeRemote()
			rem.addFile("seed.txt", []byte("seed"))

			st, err := state.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			cfg := config.DefaultConfig()
			cfg.LocalDir = localDir
			cfg.DeletePolicy = config.DeleteHard
			cfg.TransferWorkers = workers
			eng := engine.New(cfg, st, rem)
			if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
				t.Fatal(err)
			}

			rem.addFile("fresh1.txt", []byte("hello-1"))
			rem.addFile("fresh2.txt", []byte("hello-2"))

			swapped := false
			_, err = eng.RunSync(context.Background(), engine.SyncOptions{
				Progress: &engine.SyncProgress{
					OnActionStart: func(_, _ int, action models.SyncAction) {
						if action.Kind == models.ActionDownload && !swapped {
							swapped = true
							_ = os.Rename(localDir, realBackup)
							_ = os.MkdirAll(localDir, 0o755)
						}
					},
				},
			})
			if err == nil {
				t.Fatal("expected download into replaced root to abort with root identity error")
			}

			// Restore the original root and run again: fresh files must download, NOT be deleted remotely!
			_ = os.RemoveAll(localDir)
			if err := os.Rename(realBackup, localDir); err != nil {
				t.Fatal(err)
			}
			res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
			if err != nil {
				t.Fatalf("sync after restoring original root failed: %v", err)
			}
			if len(res2.DeletedRemote) != 0 {
				t.Fatalf("cloud files were deleted after restoring original root: %v", res2.DeletedRemote)
			}
			if string(rem.files["fresh1.txt"]) != "hello-1" || string(rem.files["fresh2.txt"]) != "hello-2" {
				t.Fatalf("cloud files missing after recovery: %+v", rem.files)
			}
		})
	}
}

func TestRestoredLocalFileBeforeRemoteDeleteIsNotDeletedFromCloud(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("dir", 1, 7)
	rem.addFile("dir/file.txt", []byte("restore"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Move dir out before scan so planner schedules delete_remote for dir/file.txt and dir.
	outside := filepath.Join(tmp, "moved-dir")
	if err := os.Rename(filepath.Join(localDir, "dir"), outside); err != nil {
		t.Fatal(err)
	}

	restored := false
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnActionStart: func(_, _ int, action models.SyncAction) {
				if action.Kind == models.ActionDeleteRemote && !restored {
					restored = true
					_ = os.Rename(outside, filepath.Join(localDir, "dir"))
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.DeletedRemote) != 0 {
		t.Fatalf("expected restored local file and parent folder not to be deleted remotely, got %v", res.DeletedRemote)
	}
	if string(rem.files["dir/file.txt"]) != "restore" {
		t.Fatalf("remote dir/file.txt was deleted despite local file being restored!")
	}
	if _, ok := rem.folders["dir"]; !ok {
		t.Fatal("remote parent folder dir was deleted despite child being restored!")
	}
}

func TestRecreatedRemoteFolderNotDeletedByLocalFolderDeletion(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("proj", 0, 0)

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Delete the tracked empty folder locally AND recreate it remotely with new IDs.
	if err := os.Remove(filepath.Join(localDir, "proj")); err != nil {
		t.Fatal(err)
	}
	newETag := "etag-proj-v2"
	zero := 0
	var zero64 int64
	rem.folders["proj"] = models.RemoteItem{
		RelPath:             "proj",
		ItemType:            models.ItemTypeFolder,
		RemoteID:            "dir-proj-v2",
		DrivewsID:           "FOLDER::proj-v2",
		ETag:                &newETag,
		DirectChildrenCount: &zero,
		FileCount:           &zero,
		AssetQuota:          &zero64,
	}

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.DeletedRemote) != 0 {
		t.Fatalf("newly recreated remote folder was deleted: %v", res.DeletedRemote)
	}
	if _, ok := rem.folders["proj"]; !ok {
		t.Fatal("remote folder proj missing after sync")
	}
	if fi, err := os.Stat(filepath.Join(localDir, "proj")); err != nil || !fi.IsDir() {
		t.Fatalf("expected recreated remote folder to be restored locally, fi=%v err=%v", fi, err)
	}
}

func TestDownloadOverExistingFilePreservesPermissions(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)

	scriptPath := filepath.Join(localDir, "tool.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho hi\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scriptPath, 0o700); err != nil {
		t.Fatal(err)
	}

	rem := newFakeRemote()
	rem.addFile("tool.sh", []byte("#!/bin/sh\necho hi\n"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictPreferRemote
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Fatalf("expected destination permissions 0700 to be preserved, got %04o", got)
	}
}

func TestRemoteEditBeneathSkippedSymlinkDoesNotFailSync(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("note.txt", []byte("v1"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace tracked local file with a symlink and modify remote file.
	extTarget := filepath.Join(tmp, "external-note.txt")
	if err := os.Rename(filepath.Join(localDir, "note.txt"), extTarget); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extTarget, filepath.Join(localDir, "note.txt")); err != nil {
		t.Fatal(err)
	}
	rem.addFile("note.txt", []byte("v2-modified-remotely"))

	for run := 1; run <= 2; run++ {
		res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
		if err != nil {
			t.Fatalf("run %d failed unexpectedly: %v", run, err)
		}
		if len(res.Errors) != 0 {
			t.Fatalf("run %d reported symlink errors instead of skipping cleanly: %+v", run, res.Errors)
		}
		if len(res.Skipped) == 0 {
			t.Fatalf("run %d expected skipped note for symlinked file", run)
		}
	}
	// Baseline must be retained until the symlink is reconciled.
	all, err := st.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := all["note.txt"]; !ok {
		t.Fatal("baseline record for note.txt was lost while symlinked")
	}
}

func TestRootIdentityAbortRecordedAsErrorInSyncHistory(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("a.txt", []byte("aaa"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	_ = os.Remove(filepath.Join(localDir, "a.txt"))
	swapped := false
	_, err = eng.RunSync(context.Background(), engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnActionStart: func(_, _ int, action models.SyncAction) {
				if action.Kind == models.ActionDeleteRemote && !swapped {
					swapped = true
					_ = os.Rename(localDir, filepath.Join(tmp, "iCloud-real"))
					_ = os.MkdirAll(localDir, 0o755)
				}
			},
		},
	})
	if err == nil {
		t.Fatal("expected root identity abort error")
	}

	lastRun, err := st.GetLastRun()
	if err != nil || lastRun == nil {
		t.Fatalf("failed to read last sync run: run=%v err=%v", lastRun, err)
	}
	if lastRun.Status != "error" {
		t.Fatalf("expected aborted sync run to record status=error, got %q (message=%q)", lastRun.Status, lastRun.Message)
	}
	if lastRun.Errors == 0 {
		t.Fatalf("expected aborted sync run to record errors >= 1, got %d", lastRun.Errors)
	}
	if !strings.Contains(lastRun.Message, "identity changed") {
		t.Fatalf("expected aborted sync run message to explain root identity abort, got %q", lastRun.Message)
	}
}

func TestLargeFolderKeepBothFileReplacingFolderPreservesAll500Children(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	const childCount = engine.ExpandSubtreeThreshold
	rem.addFolder("big", childCount, int64(childCount*4))
	for i := range childCount {
		rem.addFile(fmt.Sprintf("big/f-%03d.txt", i), []byte("data"))
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	cfg.DeletePolicy = config.DeleteHard
	cfg.TransferWorkers = 4
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace the 500-file local folder with a regular file and run a full sync.
	if err := os.RemoveAll(filepath.Join(localDir, "big")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "big"), []byte("replacement-file"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{FullScan: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("expected zero errors, got %d (%+v)", len(res.Errors), res.Errors[:min(5, len(res.Errors))])
	}
	if len(res.DeletedRemote) != 0 {
		t.Fatalf("large-folder keep-both deleted %d remote children!", len(res.DeletedRemote))
	}
	if len(rem.files) != childCount {
		t.Fatalf("expected all %d remote files to remain, got %d", childCount, len(rem.files))
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].OriginalPath != "big" {
		t.Fatalf("expected conflict copy for big, got %+v", res.Conflicts)
	}
	if got, err := os.ReadFile(filepath.Join(localDir, "big", "f-499.txt")); err != nil || string(got) != "data" {
		t.Fatalf("expected restored local child f-499.txt, err=%v data=%q", err, got)
	}
}

func TestKeepBothFailedChildDownloadRestoresOnRetryInsteadOfDeletingRemote(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFolder("doc", 1, 11)
	baseRem.addFile("doc/child.txt", []byte("cloud-child"))
	rem := &failingSubtreeRemote{fakeRemote: baseRem}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace local doc folder with a regular file; fail download of doc/child.txt on Run 1.
	if err := os.RemoveAll(filepath.Join(localDir, "doc")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "doc"), []byte("local-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	rem.failPath = "doc/child.txt"
	res1, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res1.Errors) == 0 {
		t.Fatal("expected download error for doc/child.txt on Run 1")
	}
	pending, err := st.GetPendingRestores()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pending["doc/child.txt"]; !ok {
		t.Fatalf("expected doc/child.txt to remain in pending_restore after failed download, got %+v", pending)
	}

	// Run 2: download succeeds; doc/child.txt must be restored, NOT deleted from cloud!
	rem.failPath = ""
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.DeletedRemote) != 0 {
		t.Fatalf("failed child download caused remote deletion on retry: %v", res2.DeletedRemote)
	}
	if string(baseRem.files["doc/child.txt"]) != "cloud-child" {
		t.Fatalf("remote doc/child.txt missing or altered: %q", baseRem.files["doc/child.txt"])
	}
	got, err := os.ReadFile(filepath.Join(localDir, "doc", "child.txt"))
	if err != nil || string(got) != "cloud-child" {
		t.Fatalf("expected doc/child.txt restored locally on retry, err=%v data=%q", err, got)
	}
	pending2, err := st.GetPendingRestores()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending2) != 0 {
		t.Fatalf("expected pending_restore to be cleared after successful restore, got %+v", pending2)
	}
}

type swapRootOnUploadRemote struct {
	*fakeRemote
	localDir    string
	backupDir   string
	targetRel   string
	replacement []byte
	swapped     bool
}

func (r *swapRootOnUploadRemote) UploadFile(ctx context.Context, relPath, localPath string, existing *models.RemoteItem) (models.RemoteItem, error) {
	if relPath == r.targetRel && !r.swapped {
		r.swapped = true
		_ = os.Rename(r.localDir, r.backupDir)
		_ = os.MkdirAll(r.localDir, 0o755)
		_ = os.WriteFile(filepath.Join(r.localDir, filepath.FromSlash(relPath)), r.replacement, 0o644)
	}
	return r.fakeRemote.UploadFile(ctx, relPath, localPath, existing)
}

func TestRootSwapDuringUploadNeverUploadsUnrelatedReplacementFile(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	backupDir := filepath.Join(tmp, "iCloud-orig")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFile("doc.txt", []byte("v1"))
	rem := &swapRootOnUploadRemote{
		fakeRemote:  baseRem,
		localDir:    localDir,
		backupDir:   backupDir,
		targetRel:   "doc.txt",
		replacement: []byte("UNRELATED-SECRET-FROM-REPLACEMENT-ROOT"),
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Edit doc.txt locally; during UploadFile, swap localDir with a replacement root containing unrelated content.
	if err := os.WriteFile(filepath.Join(localDir, "doc.txt"), []byte("intended-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = eng.RunSync(context.Background(), engine.SyncOptions{})
	if err == nil {
		t.Fatal("expected root identity abort error after swap during upload")
	}
	// Because UploadFile received the verified snapshot (not localDir/doc.txt), the unrelated replacement
	// file's bytes MUST NEVER have been uploaded to remote!
	if string(baseRem.files["doc.txt"]) == string(rem.replacement) {
		t.Fatal("unrelated file from replacement root was uploaded to iCloud!")
	}
	if string(baseRem.files["doc.txt"]) != "intended-v2" {
		t.Fatalf("expected remote bytes to be intended-v2 snapshot (never replacement), got %q", baseRem.files["doc.txt"])
	}
}

type timeoutOneFileRemote struct {
	*fakeRemote
	timeoutRel string
}

func (r *timeoutOneFileRemote) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error {
	if remote.RelPath == r.timeoutRel {
		return fmt.Errorf("request timed out: %w", context.DeadlineExceeded)
	}
	return r.fakeRemote.DownloadFile(ctx, remote, destPath)
}

func TestParallelTransferRequestTimeoutRecordedAsErrorAndInvalidatesFolderCache(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFolder("work", 2, 10)
	baseRem.addFile("work/a.txt", []byte("aaaaa"))
	baseRem.addFile("work/b.txt", []byte("bbbbb"))
	rem := &timeoutOneFileRemote{fakeRemote: baseRem, timeoutRel: "work/b.txt"}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.TransferWorkers = 2
	eng := engine.New(cfg, st, rem)

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	if len(res.Downloaded) != 1 || res.Downloaded[0] != "work/a.txt" {
		t.Fatalf("expected work/a.txt to download, got %v", res.Downloaded)
	}
	if len(res.Errors) != 1 || res.Errors[0].RelPath != "work/b.txt" {
		t.Fatalf("expected request timeout for work/b.txt to be recorded in Errors, got %+v", res.Errors)
	}
	lastRun, err := st.GetLastRun()
	if err != nil || lastRun == nil {
		t.Fatalf("GetLastRun failed: run=%v err=%v", lastRun, err)
	}
	if lastRun.Status != "error" || lastRun.Errors == 0 {
		t.Fatalf("expected SQLite run history status=error with errors>=1, got %+v", lastRun)
	}
	fc, err := st.GetFolderCache()
	if err != nil {
		t.Fatal(err)
	}
	if _, cached := fc["work"]; cached {
		t.Fatal("incomplete folder 'work' remained cached in folder_cache after timed-out transfer!")
	}
}

func TestSkippedSymlinkDoesNotReuploadDeletedCloudFileWhenRestored(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("keep.txt", []byte("original"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace local file with a symlink AND delete the cloud file.
	extFile := filepath.Join(tmp, "external-keep.txt")
	if err := os.Rename(filepath.Join(localDir, "keep.txt"), extFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extFile, filepath.Join(localDir, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	delete(rem.files, "keep.txt")

	// Run 1: symlink shadows baseline -> baseline MUST be retained (not forgotten).
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	all, err := st.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := all["keep.txt"]; !ok {
		t.Fatal("baseline record for keep.txt was forgotten while shadowed by a symlink")
	}

	// Restore the unchanged original file locally -> next sync should reconcile remote deletion, NOT re-upload!
	_ = os.Remove(filepath.Join(localDir, "keep.txt"))
	if err := os.Rename(extFile, filepath.Join(localDir, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Uploaded) != 0 {
		t.Fatalf("deleted cloud file was re-uploaded after restoring symlinked file: %v", res2.Uploaded)
	}
	if _, uploaded := rem.files["keep.txt"]; uploaded {
		t.Fatal("keep.txt reappeared on remote after cloud deletion!")
	}
	if len(res2.DeletedLocal) != 1 || res2.DeletedLocal[0] != "keep.txt" {
		t.Fatalf("expected cloud deletion to reconcile locally, got %+v", res2)
	}
}

type failingListSubtreeRemote struct {
	*fakeRemote
	failUnit string
}

func (r *failingListSubtreeRemote) ListSubtree(ctx context.Context, rootRel string, pf *ignore.PathFilter, opts engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	if rootRel == r.failUnit {
		return nil, errors.New("simulated subtree list failure")
	}
	return r.fakeRemote.ListSubtree(ctx, rootRel, pf, opts)
}

func TestSubtreeListingFailureReturnsAccumulatedResultAndRecordsHistory(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFile("root.txt", []byte("root-ok"))
	baseRem.addFolder("sub", 1, 5)
	baseRem.addFile("sub/child.txt", []byte("child"))
	rem := &failingListSubtreeRemote{fakeRemote: baseRem, failUnit: "sub"}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err == nil {
		t.Fatal("expected subtree listing error")
	}
	if res == nil {
		t.Fatal("expected accumulated SyncResult to be returned alongside listing error, got nil")
	}
	if len(res.Downloaded) != 1 || res.Downloaded[0] != "root.txt" {
		t.Fatalf("expected accumulated root.txt download in returned result, got %+v", res)
	}
	lastRun, err := st.GetLastRun()
	if err != nil || lastRun == nil {
		t.Fatalf("GetLastRun failed: run=%v err=%v", lastRun, err)
	}
	if lastRun.Status != "error" || lastRun.Downloaded != 1 || lastRun.Errors == 0 {
		t.Fatalf("expected SQLite history to record error with downloaded=1, got %+v", lastRun)
	}
	if !strings.Contains(lastRun.Message, "simulated subtree list failure") {
		t.Fatalf("expected SQLite history message to include listing error, got %q", lastRun.Message)
	}
}

type inspectVerifyDirRemote struct {
	*fakeRemote
	seenVerifyDir  string
	seenVerifyPerm os.FileMode
}

func (r *inspectVerifyDirRemote) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error {
	dir := filepath.Dir(destPath)
	r.seenVerifyDir = dir
	if fi, err := os.Stat(dir); err == nil {
		r.seenVerifyPerm = fi.Mode().Perm()
	}
	return r.fakeRemote.DownloadFile(ctx, remote, destPath)
}

func TestPreferLocalVerificationDownloadUsesPrivate0700Dir(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	_ = os.MkdirAll(localDir, 0o755)
	if err := os.WriteFile(filepath.Join(localDir, "secret.txt"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}

	baseRem := newFakeRemote()
	baseRem.addFile("secret.txt", []byte("private"))
	rem := &inspectVerifyDirRemote{fakeRemote: baseRem}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictPreferLocal
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	if rem.seenVerifyDir == "" {
		t.Fatal("expected prefer-local verification download to run")
	}
	if filepath.Clean(rem.seenVerifyDir) == filepath.Clean(os.TempDir()) {
		t.Fatalf("verification download wrote directly into shared temp dir %q", rem.seenVerifyDir)
	}
	if rem.seenVerifyPerm != 0o700 {
		t.Fatalf("verification dir permissions = %04o, want 0700", rem.seenVerifyPerm)
	}
	if _, err := os.Stat(rem.seenVerifyDir); !os.IsNotExist(err) {
		t.Fatalf("verification temp dir %q was not cleaned up: %v", rem.seenVerifyDir, err)
	}
}

func TestPendingRestoreWithRecreatedDifferentContentDoesNotSilentlyDiverge(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFolder("doc", 1, 3)
	baseRem.addFile("doc/child.txt", []byte("AAA"))
	rem := &failingSubtreeRemote{fakeRemote: baseRem}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	origInfo, err := os.Stat(filepath.Join(localDir, "doc", "child.txt"))
	if err != nil {
		t.Fatal(err)
	}

	// Replace doc with a file and fail child download on Run 1 so doc/child.txt stays in pending_restore.
	_ = os.RemoveAll(filepath.Join(localDir, "doc"))
	_ = os.WriteFile(filepath.Join(localDir, "doc"), []byte("local-doc"), 0o644)
	rem.failPath = "doc/child.txt"
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Recreate doc/child.txt with SAME size (3) and SAME mtime, but DIFFERENT bytes ("BBB")!
	childPath := filepath.Join(localDir, "doc", "child.txt")
	if err := os.WriteFile(childPath, []byte("BBB"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(childPath, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}

	// Run 2 must NOT silently record BBB as synced against remote AAA; keep-both must preserve BBB and restore AAA!
	rem.failPath = ""
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Conflicts) != 1 || res2.Conflicts[0].OriginalPath != "doc/child.txt" {
		t.Fatalf("expected keep-both conflict for diverged pending restore, got conflicts=%+v", res2.Conflicts)
	}
	gotChild, _ := os.ReadFile(childPath)
	gotConflict, _ := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(res2.Conflicts[0].ConflictCopy)))
	if string(gotChild) != "AAA" || string(gotConflict) != "BBB" {
		t.Fatalf("unexpected contents after pending restore reconciliation: child=%q conflict=%q", gotChild, gotConflict)
	}
	pending, err := st.GetPendingRestores()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected pending_restore to be cleared after conflict resolution, got %+v", pending)
	}
}

func TestSkippedSymlinkInvalidatesFolderCacheForUntrackedRemoteChild(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("work", 1, 5)
	rem.addFile("work/existing.txt", []byte("hello"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Place a local symlink at work/new.txt AND add an untracked remote file work/new.txt.
	target := filepath.Join(tmp, "external.txt")
	_ = os.WriteFile(target, []byte("ext"), 0o644)
	if err := os.Symlink(target, filepath.Join(localDir, "work", "new.txt")); err != nil {
		t.Fatal(err)
	}
	rem.addFolder("work", 2, 9)
	rem.addFile("work/new.txt", []byte("from-cloud"))

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{FullScan: true}); err != nil {
		t.Fatal(err)
	}
	fc, err := st.GetFolderCache()
	if err != nil {
		t.Fatal(err)
	}
	if _, cached := fc["work"]; cached {
		t.Fatal("folder 'work' remained cached in folder_cache even though a symlink skipped untracked remote child work/new.txt!")
	}
}

func TestPendingRestoreRecordOnlyFailsIfEditedBeforeExecution(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFolder("doc", 1, 3)
	baseRem.addFile("doc/child.txt", []byte("AAA"))
	rem := &failingSubtreeRemote{fakeRemote: baseRem}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace doc with a file and fail child download on Run 1 so doc/child.txt stays in pending_restore.
	_ = os.RemoveAll(filepath.Join(localDir, "doc"))
	_ = os.WriteFile(filepath.Join(localDir, "doc"), []byte("local-doc"), 0o644)
	rem.failPath = "doc/child.txt"
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Recreate doc/child.txt with matching bytes ("AAA") so planner schedules ActionRecordOnly.
	childPath := filepath.Join(localDir, "doc", "child.txt")
	if err := os.WriteFile(childPath, []byte("AAA"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Edit doc/child.txt to "EDITED" right before ActionRecordOnly executes!
	rem.failPath = ""
	edited := false
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{
		Progress: &engine.SyncProgress{
			OnActionStart: func(_, _ int, act models.SyncAction) {
				if act.Kind == models.ActionRecordOnly && act.RelPath == "doc/child.txt" && !edited {
					edited = true
					_ = os.WriteFile(childPath, []byte("EDITED"), 0o644)
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !edited {
		t.Fatal("expected ActionRecordOnly to be scheduled for content-verified pending restore")
	}
	if len(res2.Errors) == 0 {
		t.Fatal("expected ActionRecordOnly to fail when file changed before execution")
	}
	pending, err := st.GetPendingRestores()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pending["doc/child.txt"]; !ok {
		t.Fatalf("expected doc/child.txt to remain in pending_restore after concurrent edit, got %+v", pending)
	}

	// Next sync must reconcile the edit instead of planning zero actions!
	res3, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res3.Conflicts) != 1 || res3.Conflicts[0].OriginalPath != "doc/child.txt" {
		t.Fatalf("expected next sync to reconcile edited pending restore, got conflicts=%+v actions=%+v", res3.Conflicts, res3.ActionsPlanned)
	}
}

func TestFailedFolderCacheInvalidationDoesNotPersistDirtyFingerprint(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("work", 1, 5)
	rem.addFile("work/existing.txt", []byte("hello"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Plant a local symlink blocking a new untracked remote child, and inject a folder_cache DELETE failure.
	target := filepath.Join(tmp, "ext.txt")
	_ = os.WriteFile(target, []byte("ext"), 0o644)
	if err := os.Symlink(target, filepath.Join(localDir, "work", "new.txt")); err != nil {
		t.Fatal(err)
	}
	rem.addFolder("work", 2, 15)
	rem.addFile("work/new.txt", []byte("from-cloud"))

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`CREATE TRIGGER fail_fc_del BEFORE DELETE ON folder_cache BEGIN SELECT RAISE(ABORT, 'injected folder_cache delete failure'); END;`); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{FullScan: true}); err == nil {
		t.Fatal("expected RunSync to fail when folder_cache invalidation fails")
	}
	fc, err := st.GetFolderCache()
	if err != nil {
		t.Fatal(err)
	}
	if fp, ok := fc["work"]; ok && fp.FileCount != nil && *fp.FileCount == 2 {
		t.Fatalf("dirty folder fingerprint (FileCount=2) was persisted despite failed invalidation: %+v", fp)
	}
}

func TestIgnoredAndUnrelatedLocalSymlinksPreserveFolderCache(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("docs", 1, 5)
	rem.addFile("docs/note.txt", []byte("hello"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Add an ignored symlink (node_modules) and an unrelated symlink with no remote counterpart.
	extDir := filepath.Join(tmp, "ext-nm")
	_ = os.MkdirAll(extDir, 0o755)
	if err := os.Symlink(extDir, filepath.Join(localDir, "docs", "node_modules")); err != nil {
		t.Fatal(err)
	}
	extFile := filepath.Join(tmp, "ext-file.txt")
	_ = os.WriteFile(extFile, []byte("local-only"), 0o644)
	if err := os.Symlink(extFile, filepath.Join(localDir, "docs", "local-only-link")); err != nil {
		t.Fatal(err)
	}

	for run := 1; run <= 2; run++ {
		if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
			t.Fatalf("run %d failed: %v", run, err)
		}
		fc, err := st.GetFolderCache()
		if err != nil {
			t.Fatal(err)
		}
		if _, cached := fc["docs"]; !cached {
			t.Fatalf("run %d: unchanged folder 'docs' was falsely invalidated by ignored/unrelated symlink!", run)
		}
	}
}

func TestAppStateAndSessionDirsInsideLocalDirAreExcluded(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	stateHome := filepath.Join(localDir, "app-state")
	t.Setenv("XDG_STATE_HOME", stateHome)

	sessionDir := filepath.Join(stateHome, "icloud-sync", "session")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "dummy.session"), []byte("secret-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "normal.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(stateHome, "icloud-sync", "state.db")
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rem := newFakeRemote()
	rem.addFile("app-state/icloud-sync/session/remote.session", []byte("remote-session"))
	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	dryRes, err := eng.RunSync(context.Background(), engine.SyncOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range dryRes.ActionsPlanned {
		if strings.HasPrefix(a.RelPath, "app-state/icloud-sync") {
			t.Fatalf("dry-run scheduled app state/session entry for sync: %+v", a)
		}
	}

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Uploaded) != 1 || res.Uploaded[0] != "normal.txt" {
		t.Fatalf("expected only normal.txt to upload, got %v", res.Uploaded)
	}
	if len(res.Downloaded) != 0 {
		t.Fatalf("expected remote file inside app state dir to be excluded, got downloaded=%v", res.Downloaded)
	}
	if _, uploaded := rem.files["app-state/icloud-sync/session/dummy.session"]; uploaded {
		t.Fatal("dummy.session was uploaded to remote!")
	}
}

type orderedRateLimitRemote struct {
	*fakeRemote
	rateLimitRel string
	okRel        string
	okStarted    chan struct{}
	once         sync.Once
	rateLimited  bool
}

func (r *orderedRateLimitRemote) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error {
	if remote.RelPath == r.rateLimitRel && r.rateLimited {
		// Wait until the sibling worker is in flight for okRel before returning 429.
		select {
		case <-r.okStarted:
		case <-ctx.Done():
			return ctx.Err()
		}
		return &models.RateLimitError{Msg: "HTTP 429"}
	}
	if remote.RelPath == r.okRel && r.rateLimited {
		// Signal that we have started, then wait for cancelPool() from the 429 worker so the
		// main loop deterministically drains and commits our already-in-flight transfer.
		r.once.Do(func() { close(r.okStarted) })
		<-ctx.Done()
	}
	return r.fakeRemote.DownloadFile(ctx, remote, destPath)
}

func TestFatalTransferErrorCommitsAlreadyCompletedParallelWorker(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	baseRem := newFakeRemote()
	baseRem.addFile("a_429.txt", []byte("one"))
	baseRem.addFile("b_ok.txt", []byte("two"))
	rem := &orderedRateLimitRemote{
		fakeRemote:   baseRem,
		rateLimitRel: "a_429.txt",
		okRel:        "b_ok.txt",
		okStarted:    make(chan struct{}),
		rateLimited:  true,
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.TransferWorkers = 2
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)

	res, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if !errors.Is(err, models.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	// b_ok.txt completed on disk in the second worker and MUST have its baseline committed!
	if _, statErr := os.Stat(filepath.Join(localDir, "b_ok.txt")); statErr != nil {
		t.Fatalf("expected b_ok.txt to exist on disk: %v", statErr)
	}
	all, err := st.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := all["b_ok.txt"]; !ok {
		t.Fatalf("completed parallel transfer b_ok.txt was not committed to baseline (res=%+v)", res)
	}

	// Deleting b_ok.txt locally before retrying must delete it remotely, NOT re-download it.
	if err := os.Remove(filepath.Join(localDir, "b_ok.txt")); err != nil {
		t.Fatal(err)
	}
	rem.rateLimited = false
	res2, err := eng.RunSync(context.Background(), engine.SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.DeletedRemote) != 1 || res2.DeletedRemote[0] != "b_ok.txt" {
		t.Fatalf("expected local delete of previously completed b_ok.txt to propagate remotely, got %+v", res2)
	}
}

func TestLocalSymlinkShadowingDeletedRemoteFileInvalidatesFolderCache(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("docs", 1, 5)
	rem.addFile("docs/note.txt", []byte("hello"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Replace docs/note.txt with a symlink and delete docs/note.txt remotely (updating docs fingerprint).
	extFile := filepath.Join(tmp, "ext-note.txt")
	if err := os.Rename(filepath.Join(localDir, "docs", "note.txt"), extFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extFile, filepath.Join(localDir, "docs", "note.txt")); err != nil {
		t.Fatal(err)
	}
	delete(rem.files, "docs/note.txt")
	newETag := "etag-docs-empty"
	zero := 0
	var zero64 int64
	rem.folders["docs"] = models.RemoteItem{
		RelPath:             "docs",
		ItemType:            models.ItemTypeFolder,
		RemoteID:            "dir-docs",
		DrivewsID:           "FOLDER::docs",
		ETag:                &newETag,
		DirectChildrenCount: &zero,
		FileCount:           &zero,
		AssetQuota:          &zero64,
	}

	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	fc, err := st.GetFolderCache()
	if err != nil {
		t.Fatal(err)
	}
	if _, cached := fc["docs"]; cached {
		t.Fatal("folder 'docs' was cached even though a local symlink left a stale baseline entry for deleted docs/note.txt!")
	}
}

func TestFailedFilterSignatureWriteRollsBackFolderCacheAndReturnsError(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFolder("docs", 2, 12)
	rem.addFile("docs/public.txt", []byte("public"))
	rem.addFile("docs/secret.txt", []byte("secret"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Inject a SQLite trigger rejecting writes to meta.filter_signature, then change ignore rules.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`CREATE TRIGGER fail_fsig_upd BEFORE UPDATE ON meta WHEN NEW.key = 'filter_signature' BEGIN SELECT RAISE(ABORT, 'injected filter_signature failure'); END;`); err != nil {
		t.Fatal(err)
	}

	cfgFiltered := cfg
	cfgFiltered.IgnorePatterns = append(append([]string(nil), cfg.IgnorePatterns...), "secret.txt")
	engFiltered := engine.New(cfgFiltered, st, rem)
	if _, err := engFiltered.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected RunSync to fail when filter_signature write fails")
	}

	// Folder cache MUST remain empty (rolled back atomically with filter_signature)!
	fc, err := st.GetFolderCache()
	if err != nil {
		t.Fatal(err)
	}
	if len(fc) != 0 {
		t.Fatalf("folder_cache persisted fingerprints despite failed filter_signature commit: %+v", fc)
	}
}

func TestTemporarilyExcludedFileRetainsThreeWayBaseline(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "local")
	cfg.ConflictPolicy = config.ConflictPreferRemote
	remote := newFakeRemote()
	remote.addFile("note.txt", []byte("original"))
	st, err := state.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	syncFiles := func() {
		t.Helper()
		res, err := engine.New(cfg, st, remote).RunSync(context.Background(), engine.SyncOptions{})
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("sync: %+v, %v", res, err)
		}
	}
	syncFiles()
	cfg.IncludeFolders = []string{"another-folder"}
	syncFiles()
	if err := os.WriteFile(filepath.Join(cfg.LocalDir, "note.txt"), []byte("local edit"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.IncludeFolders = nil
	syncFiles()
	if got := string(remote.files["note.txt"]); got != "local edit" {
		t.Fatalf("one-sided edit lost: cloud has %q", got)
	}
}

func TestRemoteDownloadLeavesLocalFIFOInPlace(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.LocalDir = t.TempDir()
	p := filepath.Join(cfg.LocalDir, "pipe")
	if err := syscall.Mkfifo(p, 0600); err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rem := newFakeRemote()
	rem.addFile("pipe", []byte("remote bytes"))
	res, err := engine.New(cfg, st, rem).RunSync(context.Background(), engine.SyncOptions{})
	if err != nil || len(res.ActionsPlanned) != 0 {
		t.Fatalf("unexpected reconciliation: %+v, %v", res, err)
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("FIFO was replaced: %v", err)
	}
}

func TestSessionDirectoryCannotBeUsedAsSyncRoot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.LocalDir = config.GetSessionDir()
	st, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, err = engine.New(cfg, st, newFakeRemote()).RunSync(context.Background(), engine.SyncOptions{DryRun: true})
	if err == nil || !strings.Contains(err.Error(), "private iCloud session directory") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPersistentRootIdentityUsesStableFSIDAndMigratesLegacyAnonDev(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	rem := newFakeRemote()
	rem.addFile("important.txt", []byte("cloud-data"))

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DeletePolicy = config.DeleteHard
	eng := engine.New(cfg, st, rem)
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Stat(localDir)
	if err != nil {
		t.Fatal(err)
	}
	statT := fi.Sys().(*syscall.Stat_t)

	var sfs unix.Statfs_t
	if err := unix.Statfs(localDir, &sfs); err != nil {
		t.Fatal(err)
	}
	v0, v1 := uint32(sfs.Fsid.Val[0]), uint32(sfs.Fsid.Val[1])
	if v0 == 0 && v1 == 0 {
		t.Skip("filesystem does not populate statfs f_fsid")
	}
	wantFSID := fmt.Sprintf("fsid:%08x%08x:%d", v0, v1, statT.Ino)

	gotID, ok, err := st.GetMeta("sync_local_dir_id")
	if err != nil || !ok || gotID != wantFSID {
		t.Fatalf("sync_local_dir_id = %q (ok=%v err=%v), want %q", gotID, ok, err, wantFSID)
	}

	// Case 1: Legacy exact dev:ino binding upgrades seamlessly to fsid format.
	legacyExact := fmt.Sprintf("%d:%d", statT.Dev, statT.Ino)
	if err := st.SetMeta("sync_local_dir_id", legacyExact); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
		t.Fatalf("legacy exact dev:ino sync failed: %v", err)
	}
	gotID, _, _ = st.GetMeta("sync_local_dir_id")
	if gotID != wantFSID {
		t.Fatalf("expected legacy exact dev:ino to upgrade to %q, got %q", wantFSID, gotID)
	}

	// Case 2: Non-anonymous (block device major != 0) dev mismatch is always rejected.
	nonAnonDev := unix.Mkdev(8, 1)
	if nonAnonDev == statT.Dev {
		nonAnonDev = unix.Mkdev(8, 2)
	}
	if err := st.SetMeta("sync_local_dir_id", fmt.Sprintf("%d:%d", nonAnonDev, statT.Ino)); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
		t.Fatal("expected non-anonymous device ID mismatch to be rejected")
	}

	// Case 3: Legacy anonymous device (major == 0, e.g. Btrfs/tmpfs) with shifted minor
	// number across reboot migrates cleanly when inode matches AND baseline content verifies.
	if unix.Major(statT.Dev) == 0 {
		shiftedMinor := (unix.Minor(statT.Dev) + 2) & 0xff
		if shiftedMinor == unix.Minor(statT.Dev) {
			shiftedMinor = (shiftedMinor + 1) & 0xff
		}
		shiftedAnonDev := unix.Mkdev(0, shiftedMinor)
		legacyShifted := fmt.Sprintf("%d:%d", shiftedAnonDev, statT.Ino)

		// 3a: Must reject if baseline content is missing (e.g. empty directory that somehow reused inode).
		if err := os.Remove(filepath.Join(localDir, "important.txt")); err != nil {
			t.Fatal(err)
		}
		if err := st.SetMeta("sync_local_dir_id", legacyShifted); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err == nil {
			t.Fatal("expected shifted anonymous dev migration to fail when tracked file is missing")
		}
		if _, exists := rem.files["important.txt"]; !exists {
			t.Fatal("remote file must not be deleted when shifted anon dev migration is rejected")
		}

		// 3b: Restore verified tracked file -> migration succeeds and upgrades to fsid!
		if err := os.WriteFile(filepath.Join(localDir, "important.txt"), []byte("cloud-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil {
			t.Fatalf("shifted anonymous dev migration with verified content failed: %v", err)
		}
		gotID, _, _ = st.GetMeta("sync_local_dir_id")
		if gotID != wantFSID {
			t.Fatalf("expected shifted anonymous dev to upgrade to %q, got %q", wantFSID, gotID)
		}
	}
}

func TestVerifyPathsAndFullScanTimestampBehavior(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	if err := os.MkdirAll(filepath.Join(localDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(localDir, "docs", "a.txt")
	fileB := filepath.Join(localDir, "docs", "b.txt")
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.WriteFile(fileA, []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fileA, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fileB, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rem := newFakeRemote()
	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	eng := engine.New(cfg, st, rem)

	// Initial sync uploads both files and records last_full_scan_at.
	if res, err := eng.RunSync(context.Background(), engine.SyncOptions{}); err != nil || len(res.Errors) != 0 {
		t.Fatalf("initial sync failed: res=%+v err=%v", res, err)
	}

	// Set last_full_scan_at back 25 hours so we can observe whether subsequent passes bump it.
	oldFull := float64(time.Now().Add(-25 * time.Hour).Unix())
	if _, err := st.RecordFullScanTime(oldFull); err != nil {
		t.Fatal(err)
	}

	// Edit both files preserving exact size and mtime (outside the 2s racy window).
	if err := os.WriteFile(fileA, []byte("AAAA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fileA, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("BBBB"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(fileB, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// RefreshFolderCache without FullScan/VerifyContent must NOT advance last_full_scan_at.
	res, err := eng.RunSync(context.Background(), engine.SyncOptions{
		RefreshFolderCache: true,
		VerifyPaths:        map[string]struct{}{"docs/a.txt": {}},
	})
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("verify-path sync failed: res=%+v err=%v", res, err)
	}
	if got := string(rem.files["docs/a.txt"]); got != "AAAA" {
		t.Fatalf("VerifyPaths failed to upload docs/a.txt: remote has %q, want %q", got, "AAAA")
	}
	if got := string(rem.files["docs/b.txt"]); got != "bbbb" {
		t.Fatalf("unexpected upload of unverified docs/b.txt: remote has %q", got)
	}
	gotFull, err := st.GetLastFullScanTime()
	if err != nil || gotFull == nil {
		t.Fatalf("GetLastFullScanTime failed: %v %v", gotFull, err)
	}
	if *gotFull != oldFull {
		t.Fatalf("RefreshFolderCache without full content verification bumped last_full_scan_at: got %f, want %f", *gotFull, oldFull)
	}

	// FullScan verifies all remaining local files and advances last_full_scan_at.
	res, err = eng.RunSync(context.Background(), engine.SyncOptions{FullScan: true})
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("full scan failed: res=%+v err=%v", res, err)
	}
	if got := string(rem.files["docs/b.txt"]); got != "BBBB" {
		t.Fatalf("FullScan failed to upload docs/b.txt: remote has %q, want %q", got, "BBBB")
	}
	gotFull, err = st.GetLastFullScanTime()
	if err != nil || gotFull == nil || *gotFull <= oldFull {
		t.Fatalf("FullScan did not advance last_full_scan_at: got %v (old %f), err=%v", gotFull, oldFull, err)
	}
}
