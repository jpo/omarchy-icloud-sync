package daemon_test

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpo/icloud-sync/internal/config"
	"github.com/jpo/icloud-sync/internal/daemon"
	"github.com/jpo/icloud-sync/internal/engine"
	"github.com/jpo/icloud-sync/internal/models"
	"github.com/jpo/icloud-sync/internal/notify"
	"github.com/jpo/icloud-sync/internal/state"
)

func TestDaemonRunOnceRecordsAuthRequired(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	cfg.NotifyOnAuthRequired = false

	dbPath := filepath.Join(tmp, "state.db")
	lockPath := filepath.Join(tmp, "sync.lock")

	d := daemon.New(cfg, daemon.Options{
		StateDBPath: dbPath,
		LockPath:    lockPath,
		Notifier:    notify.New("icloud-sync", time.Hour),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			return nil, &models.AuthRequiredError{Msg: "2FA expired"}
		},
	})

	ok, backoff := d.RunOnce(context.Background())
	if ok {
		t.Fatal("expected RunOnce to return false on AuthRequiredError")
	}
	if backoff < 900*time.Second {
		t.Errorf("expected backoff >= 900s, got %v", backoff)
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	last, err := st.GetLastRun()
	if err != nil || last == nil || last.Status != "auth_required" {
		t.Fatalf("last run = %+v, err = %v; want status=auth_required", last, err)
	}
}

func TestDaemonBackoffNotBypassedByFSEvents(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	cfg.DebounceSeconds = 1
	cfg.NotifyOnAuthRequired = false

	var calls atomic.Int32
	d := daemon.New(cfg, daemon.Options{
		StateDBPath: filepath.Join(tmp, "state.db"),
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", time.Hour),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			calls.Add(1)
			return nil, &models.AuthRequiredError{Msg: "2FA expired"}
		},
	})

	done := make(chan error, 1)
	go func() { done <- d.RunForever(context.Background(), false) }()

	// Wait for initial RunOnce to complete and enter 15-minute auth backoff
	deadline := time.Now().Add(3 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	// Wait past the 1.5s echo suppression window, then touch a local file
	time.Sleep(1700 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(cfg.LocalDir, "edit.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Wait past the 1s debounce window
	time.Sleep(1500 * time.Millisecond)
	d.RequestStop()
	<-done

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 sync attempt during auth backoff, got %d (fs event bypassed backoff)", got)
	}
}

func TestDaemonRequestStopCancelsActiveSync(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	cfg.NotifyOnError = false

	started := make(chan struct{})
	canceled := make(chan struct{})

	d := daemon.New(cfg, daemon.Options{
		StateDBPath: filepath.Join(tmp, "state.db"),
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", time.Hour),
		RemoteFactory: func(ctx context.Context, _ config.SyncConfig) (engine.RemoteDriveBackend, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		},
	})

	done := make(chan error, 1)
	go func() { done <- d.RunForever(context.Background(), false) }()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon never started initial sync")
	}

	d.RequestStop()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("RequestStop did not cancel active sync context")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("daemon did not exit after RequestStop")
	}
}

func TestDaemonStartupRefusesToRecreateMissingBoundRoot(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	remID := "file-1"
	if err := st.Upsert(state.SyncRecord{
		RelPath:  "important.txt",
		ItemType: models.ItemTypeFile,
		RemoteID: &remID,
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	// localDir does NOT exist (e.g., renamed or unmounted).
	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	var remoteCalled atomic.Int32
	d := daemon.New(cfg, daemon.Options{
		StateDBPath: dbPath,
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", time.Hour),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			remoteCalled.Add(1)
			return nil, nil
		},
	})

	err = d.RunForever(context.Background(), false)
	if err == nil {
		t.Fatal("expected daemon RunForever to fail when bound localDir is missing")
	}
	if _, statErr := os.Stat(localDir); !os.IsNotExist(statErr) {
		t.Fatalf("daemon recreated missing localDir: %v", statErr)
	}
	if remoteCalled.Load() != 0 {
		t.Fatalf("daemon should not contact remote when bound root is missing; calls=%d", remoteCalled.Load())
	}
}

func TestDaemonFailsClosedWhenStateDBUnreadable(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	dbPath := filepath.Join(tmp, "state.db")
	// Write invalid/corrupt state.db so state.Open fails.
	if err := os.WriteFile(dbPath, []byte("corrupt-db"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	d := daemon.New(cfg, daemon.Options{
		StateDBPath: dbPath,
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", time.Hour),
	})

	if err := d.RunForever(context.Background(), false); err == nil {
		t.Fatal("expected daemon RunForever to fail closed when state.db is unreadable and localDir is missing")
	}
	if _, statErr := os.Stat(localDir); !os.IsNotExist(statErr) {
		t.Fatalf("daemon recreated missing localDir despite unreadable state.db: %v", statErr)
	}
}
