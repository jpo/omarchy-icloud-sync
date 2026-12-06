package statusfile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jpo/omarchy-icloud-sync/internal/state"
	"github.com/jpo/omarchy-icloud-sync/internal/statusfile"
)

func TestWriteReadAndNormalizeStatusFile(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "status.json")

	// Missing file returns nil, nil.
	got, err := statusfile.Read(path)
	if err != nil {
		t.Fatalf("Read missing file error: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil for missing status file, got %+v", got)
	}

	in := statusfile.LiveStatus{
		State:          "syncing",
		Phase:          "transfer",
		Progress:       "Syncing 1/3: notes.md",
		AppleID:        "test@icloud.com",
		LocalDir:       filepath.Join(tmp, "iCloud"),
		TrackedFiles:   42,
		TrackedFolders: 7,
		LastRun: &state.SyncRunInfo{
			StartedAt:  1700000000,
			FinishedAt: 1700000010,
			Status:     "ok",
			Uploaded:   2,
		},
	}
	if err := statusfile.Write(path, in); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("expected 0600 mode, got %o", mode)
	}

	loaded, err := statusfile.Read(path)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if loaded == nil {
		t.Fatal("expected non-nil loaded status")
	}
	if loaded.State != "syncing" || loaded.Progress != in.Progress || loaded.TrackedFiles != 42 {
		t.Fatalf("unexpected loaded status: %+v", loaded)
	}
	if loaded.PID != os.Getpid() {
		t.Fatalf("expected PID %d, got %d", os.Getpid(), loaded.PID)
	}

	// Live PID stays syncing.
	normLive := statusfile.Normalize(loaded)
	if normLive.State != "syncing" {
		t.Fatalf("expected live PID to remain syncing, got %q", normLive.State)
	}

	// Dead PID downgrades syncing to idle (or last_run status).
	stale := *loaded
	stale.PID = 99999999
	normStale := statusfile.Normalize(&stale)
	if normStale.State != "idle" || normStale.Phase != "" || normStale.Progress != "" {
		t.Fatalf("expected stale syncing to normalize to idle, got %+v", normStale)
	}

	stale.LastRun = &state.SyncRunInfo{Status: "auth_required"}
	normAuth := statusfile.Normalize(&stale)
	if normAuth.State != "auth_required" {
		t.Fatalf("expected stale syncing with auth_required last run to normalize to auth_required, got %+v", normAuth)
	}
}
