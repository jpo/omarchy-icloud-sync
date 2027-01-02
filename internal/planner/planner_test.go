package planner_test

import (
	"testing"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/planner"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
)

func strPtr(s string) *string  { return &s }
func f64Ptr(f float64) *float64 { return &f }
func i64Ptr(i int64) *int64    { return &i }

func TestPlanSyncUntrackedAndConflicts(t *testing.T) {
	local := map[string]models.LocalItem{
		"only-local.txt": {RelPath: "only-local.txt", ItemType: models.ItemTypeFile, Size: 10, Mtime: 100},
		"same.txt":       {RelPath: "same.txt", ItemType: models.ItemTypeFile, Size: 20, Mtime: 200},
		"diff.txt":       {RelPath: "diff.txt", ItemType: models.ItemTypeFile, Size: 30, Mtime: 300},
	}
	remote := map[string]models.RemoteItem{
		"only-remote.txt": {RelPath: "only-remote.txt", ItemType: models.ItemTypeFile, RemoteID: "r1", Size: 15, Mtime: 150},
		"same.txt":        {RelPath: "same.txt", ItemType: models.ItemTypeFile, RemoteID: "r2", Size: 20, Mtime: 201},
		"diff.txt":        {RelPath: "diff.txt", ItemType: models.ItemTypeFile, RemoteID: "r3", Size: 40, Mtime: 300},
	}

	actions := planner.PlanSync(nil, local, remote, planner.Options{
		ConflictPolicy: config.ConflictKeepBoth,
		DeletePolicy:   config.DeleteTrash,
	})
	byPath := map[string]models.ActionKind{}
	for _, a := range actions {
		byPath[a.RelPath] = a.Kind
	}
	if byPath["only-local.txt"] != models.ActionUpload {
		t.Errorf("only-local.txt = %s, want upload", byPath["only-local.txt"])
	}
	if byPath["only-remote.txt"] != models.ActionDownload {
		t.Errorf("only-remote.txt = %s, want download", byPath["only-remote.txt"])
	}
	if byPath["same.txt"] != models.ActionConflictKeepBoth {
		t.Errorf("same.txt = %s, want conflict_keep_both (unverified initial sync)", byPath["same.txt"])
	}
	if byPath["diff.txt"] != models.ActionConflictKeepBoth {
		t.Errorf("diff.txt = %s, want conflict_keep_both", byPath["diff.txt"])
	}
}

func TestPlanSyncPreservesModifiedWhenOtherSideDeletes(t *testing.T) {
	base := map[string]state.SyncRecord{
		"a.txt": {
			RelPath: "a.txt", ItemType: models.ItemTypeFile,
			RemoteID: strPtr("r1"), RemoteETag: strPtr("e1"), RemoteSize: i64Ptr(10), RemoteMtime: f64Ptr(100),
			LocalSize: i64Ptr(10), LocalMtime: f64Ptr(100), LocalSHA256: strPtr("abc"),
		},
		"b.txt": {
			RelPath: "b.txt", ItemType: models.ItemTypeFile,
			RemoteID: strPtr("r2"), RemoteETag: strPtr("e2"), RemoteSize: i64Ptr(10), RemoteMtime: f64Ptr(100),
			LocalSize: i64Ptr(10), LocalMtime: f64Ptr(100), LocalSHA256: strPtr("def"),
		},
		"AppLib": {
			RelPath: "AppLib", ItemType: models.ItemTypeFolder,
			RemoteID: strPtr("app1"),
		},
	}
	// a.txt deleted locally, modified remotely -> preserve remote (download)
	// b.txt deleted remotely, modified locally -> preserve local (upload)
	// AppLib deleted locally -> must NOT delete remote app library
	local := map[string]models.LocalItem{
		"b.txt": {RelPath: "b.txt", ItemType: models.ItemTypeFile, Size: 12, Mtime: 200},
	}
	remote := map[string]models.RemoteItem{
		"a.txt":  {RelPath: "a.txt", ItemType: models.ItemTypeFile, RemoteID: "r1", ETag: strPtr("e1-new"), Size: 10, Mtime: 200},
		"AppLib": {RelPath: "AppLib", ItemType: models.ItemTypeFolder, RemoteID: "app1", IsAppLibrary: true},
	}

	actions := planner.PlanSync(base, local, remote, planner.Options{
		ConflictPolicy: config.ConflictKeepBoth,
		DeletePolicy:   config.DeleteTrash,
	})
	byPath := map[string]models.ActionKind{}
	for _, a := range actions {
		byPath[a.RelPath] = a.Kind
	}
	if byPath["a.txt"] != models.ActionDownload {
		t.Errorf("a.txt = %s, want download", byPath["a.txt"])
	}
	if byPath["b.txt"] != models.ActionUpload {
		t.Errorf("b.txt = %s, want upload", byPath["b.txt"])
	}
	if _, exists := byPath["AppLib"]; exists {
		t.Errorf("AppLib should not be deleted remotely, got %s", byPath["AppLib"])
	}
}

func TestPlanSyncHashAvoidsFalsePositiveOnMtimeDrift(t *testing.T) {
	base := map[string]state.SyncRecord{
		"note.md": {
			RelPath: "note.md", ItemType: models.ItemTypeFile,
			RemoteID: strPtr("r1"), RemoteETag: strPtr("e1"), RemoteSize: i64Ptr(10), RemoteMtime: f64Ptr(100),
			LocalSize: i64Ptr(10), LocalMtime: f64Ptr(100), LocalSHA256: strPtr("samehash"),
		},
	}
	local := map[string]models.LocalItem{
		"note.md": {RelPath: "note.md", ItemType: models.ItemTypeFile, Size: 10, Mtime: 500},
	}
	remote := map[string]models.RemoteItem{
		"note.md": {RelPath: "note.md", ItemType: models.ItemTypeFile, RemoteID: "r1", ETag: strPtr("e1"), Size: 10, Mtime: 100},
	}
	actions := planner.PlanSync(base, local, remote, planner.Options{
		HashFn: func(*models.LocalItem) (string, error) { return "samehash", nil },
	})
	if len(actions) != 0 {
		t.Fatalf("expected 0 actions when SHA-256 matches, got %+v", actions)
	}
}

func TestPlanSyncActionOrdering(t *testing.T) {
	base := map[string]state.SyncRecord{
		"old":       {RelPath: "old", ItemType: models.ItemTypeFolder},
		"old/f.txt": {RelPath: "old/f.txt", ItemType: models.ItemTypeFile, LocalSize: i64Ptr(5), LocalMtime: f64Ptr(10)},
	}
	local := map[string]models.LocalItem{
		"old":       {RelPath: "old", ItemType: models.ItemTypeFolder},
		"old/f.txt": {RelPath: "old/f.txt", ItemType: models.ItemTypeFile, Size: 5, Mtime: 10},
	}
	remote := map[string]models.RemoteItem{
		"new":       {RelPath: "new", ItemType: models.ItemTypeFolder, RemoteID: "d1"},
		"new/g.txt": {RelPath: "new/g.txt", ItemType: models.ItemTypeFile, RemoteID: "f1", Size: 5, Mtime: 10},
	}
	actions := planner.PlanSync(base, local, remote, planner.Options{DeletePolicy: config.DeleteHard})
	wantOrder := []models.ActionKind{
		models.ActionMkdirLocal,
		models.ActionDownload,
		models.ActionDeleteLocal, // file first
		models.ActionDeleteLocal, // folder second
	}
	if len(actions) != len(wantOrder) {
		t.Fatalf("got %d actions, want %d", len(actions), len(wantOrder))
	}
	for i, w := range wantOrder {
		if actions[i].Kind != w {
			t.Errorf("action[%d] = %s (%s), want %s", i, actions[i].Kind, actions[i].RelPath, w)
		}
	}
	if actions[2].RelPath != "old/f.txt" || actions[3].RelPath != "old" {
		t.Errorf("deletes not deepest-first: %s then %s", actions[2].RelPath, actions[3].RelPath)
	}
}

func TestPlanSyncDoesNotDeleteRemoteParentWithNewRemoteChild(t *testing.T) {
	base := map[string]state.SyncRecord{
		"Dir":       {RelPath: "Dir", ItemType: models.ItemTypeFolder, RemoteID: strPtr("d1")},
		"Dir/a.txt": {RelPath: "Dir/a.txt", ItemType: models.ItemTypeFile, RemoteID: strPtr("f1"), RemoteETag: strPtr("e1"), RemoteSize: i64Ptr(5), RemoteMtime: f64Ptr(10), LocalSize: i64Ptr(5), LocalMtime: f64Ptr(10)},
	}
	// Local deleted Dir and Dir/a.txt; remote added Dir/new.bin.
	local := map[string]models.LocalItem{}
	remote := map[string]models.RemoteItem{
		"Dir":         {RelPath: "Dir", ItemType: models.ItemTypeFolder, RemoteID: "d1"},
		"Dir/a.txt":   {RelPath: "Dir/a.txt", ItemType: models.ItemTypeFile, RemoteID: "f1", ETag: strPtr("e1"), Size: 5, Mtime: 10},
		"Dir/new.bin": {RelPath: "Dir/new.bin", ItemType: models.ItemTypeFile, RemoteID: "f2", ETag: strPtr("e2"), Size: 999999, Mtime: 20},
	}

	actions := planner.PlanSync(base, local, remote, planner.Options{DeletePolicy: config.DeleteTrash})
	for _, a := range actions {
		if a.RelPath == "Dir" && a.Kind == models.ActionDeleteRemote {
			t.Fatalf("must not delete remote parent Dir when Dir/new.bin is preserved; actions=%+v", actions)
		}
	}
}

func TestPlanSyncDetectsRapidSameSizeEdit(t *testing.T) {
	base := map[string]state.SyncRecord{
		"doc.txt": {
			RelPath: "doc.txt", ItemType: models.ItemTypeFile,
			RemoteID: strPtr("r1"), RemoteETag: strPtr("e1"), RemoteSize: i64Ptr(5), RemoteMtime: f64Ptr(1000.0),
			LocalSize: i64Ptr(5), LocalMtime: f64Ptr(1000.0), LocalSHA256: strPtr("hash-v1"),
			LastSyncedAt: 1000.0,
		},
	}
	// Case A: Same-size edit 0.5s later (within old 2s tolerance)
	localA := map[string]models.LocalItem{
		"doc.txt": {RelPath: "doc.txt", ItemType: models.ItemTypeFile, Size: 5, Mtime: 1000.5},
	}
	remote := map[string]models.RemoteItem{
		"doc.txt": {RelPath: "doc.txt", ItemType: models.ItemTypeFile, RemoteID: "r1", ETag: strPtr("e1"), Size: 5, Mtime: 1000.0},
	}
	actionsA := planner.PlanSync(base, localA, remote, planner.Options{
		HashFn: func(*models.LocalItem) (string, error) { return "hash-v2", nil },
	})
	if len(actionsA) != 1 || actionsA[0].Kind != models.ActionUpload {
		t.Fatalf("expected upload on 0.5s same-size edit, got %+v", actionsA)
	}

	// Case B: Racy same-tick edit (identical mtime == LastSyncedAt, different content)
	localB := map[string]models.LocalItem{
		"doc.txt": {RelPath: "doc.txt", ItemType: models.ItemTypeFile, Size: 5, Mtime: 1000.0},
	}
	actionsB := planner.PlanSync(base, localB, remote, planner.Options{
		HashFn: func(*models.LocalItem) (string, error) { return "hash-v2", nil },
	})
	if len(actionsB) != 1 || actionsB[0].Kind != models.ActionUpload {
		t.Fatalf("expected upload on racy same-tick edit, got %+v", actionsB)
	}
}

func TestPlanSyncParentConflictSortsBeforeNestedChildMkdir(t *testing.T) {
	// Local has file "foo"; remote has folder "foo" and nested folder "foo/sub".
	local := map[string]models.LocalItem{
		"foo": {RelPath: "foo", ItemType: models.ItemTypeFile, Size: 5, Mtime: 100},
	}
	remote := map[string]models.RemoteItem{
		"foo":     {RelPath: "foo", ItemType: models.ItemTypeFolder, RemoteID: "d1"},
		"foo/sub": {RelPath: "foo/sub", ItemType: models.ItemTypeFolder, RemoteID: "d2"},
	}
	actions := planner.PlanSync(nil, local, remote, planner.Options{})
	if len(actions) != 2 {
		t.Fatalf("expected 2 actions, got %+v", actions)
	}
	if actions[0].RelPath != "foo" || actions[0].Kind != models.ActionConflictKeepBoth {
		t.Fatalf("expected parent conflict 'foo' first, got %+v", actions)
	}
	if actions[1].RelPath != "foo/sub" || actions[1].Kind != models.ActionMkdirLocal {
		t.Fatalf("expected child mkdir 'foo/sub' second, got %+v", actions)
	}
}

func TestPlanSyncKeepBothFileReplacingFolderRestoresRemoteDescendants(t *testing.T) {
	base := map[string]state.SyncRecord{
		"doc":       {RelPath: "doc", ItemType: models.ItemTypeFolder, RemoteID: strPtr("d1"), RemoteDrivewsID: strPtr("FOLDER::d1")},
		"doc/child": {RelPath: "doc/child", ItemType: models.ItemTypeFile, RemoteID: strPtr("f1"), RemoteETag: strPtr("e1"), RemoteSize: i64Ptr(5), LocalSize: i64Ptr(5)},
	}
	local := map[string]models.LocalItem{
		"doc": {RelPath: "doc", ItemType: models.ItemTypeFile, Size: 9, Mtime: 200},
	}
	remote := map[string]models.RemoteItem{
		"doc":       {RelPath: "doc", ItemType: models.ItemTypeFolder, RemoteID: "d1", DrivewsID: "FOLDER::d1"},
		"doc/child": {RelPath: "doc/child", ItemType: models.ItemTypeFile, RemoteID: "f1", ETag: strPtr("e1"), Size: 5, Mtime: 100},
	}
	actions := planner.PlanSync(base, local, remote, planner.Options{
		ConflictPolicy: config.ConflictKeepBoth,
		DeletePolicy:   config.DeleteHard,
	})
	if len(actions) != 2 {
		t.Fatalf("expected 2 actions (conflict + download child), got %+v", actions)
	}
	if actions[0].RelPath != "doc" || actions[0].Kind != models.ActionConflictKeepBoth || actions[0].ItemType != models.ItemTypeFolder {
		t.Fatalf("expected folder conflict for doc first, got %+v", actions[0])
	}
	if actions[1].RelPath != "doc/child" || actions[1].Kind != models.ActionDownload {
		t.Fatalf("expected doc/child to be restored via download instead of deleted remotely, got %+v", actions[1])
	}
}

func TestPlanSyncLocalFolderDeleteDoesNotDeleteRecreatedRemoteFolder(t *testing.T) {
	base := map[string]state.SyncRecord{
		"proj": {RelPath: "proj", ItemType: models.ItemTypeFolder, RemoteID: strPtr("old-doc-id"), RemoteDrivewsID: strPtr("FOLDER::old")},
	}
	local := map[string]models.LocalItem{}
	remote := map[string]models.RemoteItem{
		"proj": {RelPath: "proj", ItemType: models.ItemTypeFolder, RemoteID: "new-doc-id", DrivewsID: "FOLDER::new"},
	}
	actions := planner.PlanSync(base, local, remote, planner.Options{
		DeletePolicy: config.DeleteHard,
	})
	if len(actions) != 1 || actions[0].Kind != models.ActionMkdirLocal || actions[0].RelPath != "proj" {
		t.Fatalf("expected recreated remote folder to be preserved via mkdir_local, got %+v", actions)
	}
}

func TestPlanSyncSkippedSymlinkSuppressesRemoteModifiedDownloadAndNewChild(t *testing.T) {
	base := map[string]state.SyncRecord{
		"note.txt": {RelPath: "note.txt", ItemType: models.ItemTypeFile, RemoteID: strPtr("f1"), RemoteETag: strPtr("e1"), RemoteSize: i64Ptr(3)},
	}
	local := map[string]models.LocalItem{}
	remote := map[string]models.RemoteItem{
		"note.txt":     {RelPath: "note.txt", ItemType: models.ItemTypeFile, RemoteID: "f1", ETag: strPtr("e2"), Size: 7},
		"docs/new.txt": {RelPath: "docs/new.txt", ItemType: models.ItemTypeFile, RemoteID: "f2", ETag: strPtr("e3"), Size: 4},
	}
	actions := planner.PlanSync(base, local, remote, planner.Options{
		SkippedSymlinks: map[string]struct{}{
			"note.txt": {},
			"docs":     {},
		},
	})
	if len(actions) != 0 {
		t.Fatalf("expected zero actions for remote edits/new files under skipped symlinks, got %+v", actions)
	}
}

func TestPlanSyncSkippedSymlinkRetainsBaselineWhenRemoteDeleted(t *testing.T) {
	base := map[string]state.SyncRecord{
		"gone.txt": {RelPath: "gone.txt", ItemType: models.ItemTypeFile, RemoteID: strPtr("f1"), LocalSize: i64Ptr(5)},
	}
	actions := planner.PlanSync(base, map[string]models.LocalItem{}, map[string]models.RemoteItem{}, planner.Options{
		SkippedSymlinks: map[string]struct{}{"gone.txt": {}},
	})
	if len(actions) != 0 {
		t.Fatalf("expected baseline to be retained (no forget_baseline) while path is a skipped symlink, got %+v", actions)
	}
}

func TestPlanSyncPendingRestoreRejectsSameSizeSameMtimeDifferentContent(t *testing.T) {
	base := map[string]state.SyncRecord{
		"doc/child": {
			RelPath:      "doc/child",
			ItemType:     models.ItemTypeFile,
			RemoteID:     strPtr("f1"),
			RemoteETag:   strPtr("e1"),
			RemoteSize:   i64Ptr(3),
			RemoteMtime:  f64Ptr(1000),
			LocalSize:    i64Ptr(3),
			LocalMtime:   f64Ptr(1000),
			LocalSHA256:  strPtr("hash-AAA"),
			LastSyncedAt: 900, // outside racy-mtime window
		},
	}
	local := map[string]models.LocalItem{
		"doc/child": {RelPath: "doc/child", ItemType: models.ItemTypeFile, Size: 3, Mtime: 1000},
	}
	remote := map[string]models.RemoteItem{
		"doc/child": {RelPath: "doc/child", ItemType: models.ItemTypeFile, RemoteID: "f1", ETag: strPtr("e1"), Size: 3, Mtime: 1000},
	}

	// Different bytes with identical size+mtime must NOT clear pending_restore via record_only!
	actionsDiff := planner.PlanSync(base, local, remote, planner.Options{
		ConflictPolicy:  config.ConflictKeepBoth,
		PendingRestores: map[string]struct{}{"doc/child": {}},
		HashFn:          func(*models.LocalItem) (string, error) { return "hash-BBB", nil },
	})
	if len(actionsDiff) != 1 || actionsDiff[0].Kind != models.ActionConflictKeepBoth {
		t.Fatalf("expected conflict_keep_both for mismatched pending restore, got %+v", actionsDiff)
	}

	// Matching SHA-256 against unchanged remote may clear pending_restore via record_only.
	actionsSame := planner.PlanSync(base, local, remote, planner.Options{
		ConflictPolicy:  config.ConflictKeepBoth,
		PendingRestores: map[string]struct{}{"doc/child": {}},
		HashFn:          func(*models.LocalItem) (string, error) { return "hash-AAA", nil },
	})
	if len(actionsSame) != 1 || actionsSame[0].Kind != models.ActionRecordOnly {
		t.Fatalf("expected record_only for content-verified matching pending restore, got %+v", actionsSame)
	}
}

func TestPreservedTimestampEditIsReconciled(t *testing.T) {
	base := map[string]state.SyncRecord{"note": {ItemType: models.ItemTypeFile, LocalSize: i64Ptr(1), LocalMtime: f64Ptr(100), LocalSHA256: strPtr("old"), RemoteETag: strPtr("v1"), RemoteSize: i64Ptr(1)}}
	local := map[string]models.LocalItem{"note": {ItemType: models.ItemTypeFile, Size: 1, Mtime: 100}}
	for _, tc := range []struct {
		name string
		etag string
		full bool
		want models.ActionKind
	}{
		{"remote deletion", "", false, models.ActionUpload},
		{"concurrent edit", "v2", false, models.ActionConflictKeepBoth},
		{"full scan", "v1", true, models.ActionUpload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := map[string]models.RemoteItem{}
			if tc.etag != "" {
				remote["note"] = models.RemoteItem{ItemType: models.ItemTypeFile, Size: 1, ETag: &tc.etag}
			}
			actions := planner.PlanSync(base, local, remote, planner.Options{HashFn: func(*models.LocalItem) (string, error) { return "new", nil }, VerifyContent: tc.full})
			if len(actions) != 1 || actions[0].Kind != tc.want {
				t.Fatalf("actions = %+v, want %s", actions, tc.want)
			}
		})
	}
}

func TestPlanSyncVerifyPathsDetectsPreservedTimestampEdit(t *testing.T) {
	base := map[string]state.SyncRecord{
		"docs/a.txt":  {ItemType: models.ItemTypeFile, LocalSize: i64Ptr(4), LocalMtime: f64Ptr(100), LocalSHA256: strPtr("old-a"), RemoteETag: strPtr("e1"), RemoteSize: i64Ptr(4)},
		"docs/b.txt":  {ItemType: models.ItemTypeFile, LocalSize: i64Ptr(4), LocalMtime: f64Ptr(100), LocalSHA256: strPtr("old-b"), RemoteETag: strPtr("e2"), RemoteSize: i64Ptr(4)},
		"other/c.txt": {ItemType: models.ItemTypeFile, LocalSize: i64Ptr(4), LocalMtime: f64Ptr(100), LocalSHA256: strPtr("old-c"), RemoteETag: strPtr("e3"), RemoteSize: i64Ptr(4)},
	}
	local := map[string]models.LocalItem{
		"docs/a.txt":  {RelPath: "docs/a.txt", ItemType: models.ItemTypeFile, Size: 4, Mtime: 100},
		"docs/b.txt":  {RelPath: "docs/b.txt", ItemType: models.ItemTypeFile, Size: 4, Mtime: 100},
		"other/c.txt": {RelPath: "other/c.txt", ItemType: models.ItemTypeFile, Size: 4, Mtime: 100},
	}
	remote := map[string]models.RemoteItem{
		"docs/a.txt":  {RelPath: "docs/a.txt", ItemType: models.ItemTypeFile, Size: 4, ETag: strPtr("e1")},
		"docs/b.txt":  {RelPath: "docs/b.txt", ItemType: models.ItemTypeFile, Size: 4, ETag: strPtr("e2")},
		"other/c.txt": {RelPath: "other/c.txt", ItemType: models.ItemTypeFile, Size: 4, ETag: strPtr("e3")},
	}

	var hashed []string
	hashFn := func(it *models.LocalItem) (string, error) {
		hashed = append(hashed, it.RelPath)
		return "new-hash", nil
	}

	// Exact file match only hashes that file.
	actions := planner.PlanSync(base, local, remote, planner.Options{
		HashFn:      hashFn,
		VerifyPaths: map[string]struct{}{"docs/a.txt": {}},
	})
	if len(actions) != 1 || actions[0].Kind != models.ActionUpload || actions[0].RelPath != "docs/a.txt" {
		t.Fatalf("exact VerifyPaths actions = %+v, want upload docs/a.txt", actions)
	}
	if len(hashed) != 1 || hashed[0] != "docs/a.txt" {
		t.Fatalf("exact VerifyPaths hashed = %v, want [docs/a.txt]", hashed)
	}

	// Directory prefix match hashes descendants under that directory without touching siblings.
	hashed = nil
	actions = planner.PlanSync(base, local, remote, planner.Options{
		HashFn:      hashFn,
		VerifyPaths: map[string]struct{}{"docs": {}},
	})
	if len(actions) != 2 {
		t.Fatalf("dir VerifyPaths actions = %+v, want 2 uploads under docs/", actions)
	}
	for _, a := range actions {
		if a.Kind != models.ActionUpload || (a.RelPath != "docs/a.txt" && a.RelPath != "docs/b.txt") {
			t.Fatalf("unexpected action %+v", a)
		}
	}
	if len(hashed) != 2 {
		t.Fatalf("dir VerifyPaths hashed = %v, want 2 files under docs/", hashed)
	}
}
