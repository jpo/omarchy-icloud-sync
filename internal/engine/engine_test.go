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
	etag := "up-" + relPath
	return models.RemoteItem{
		RelPath:   relPath,
		ItemType:  models.ItemTypeFile,
		RemoteID:  "up-" + relPath,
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
