package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jpo/icloud-sync/internal/config"
	"github.com/jpo/icloud-sync/internal/engine"
	"github.com/jpo/icloud-sync/internal/ignore"
	"github.com/jpo/icloud-sync/internal/models"
	"github.com/jpo/icloud-sync/internal/state"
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
	if err == nil && localPath == r.editPath {
		// Simulate user editing the file while the upload was completing!
		_ = os.WriteFile(localPath, r.newData, 0o644)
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
