package daemon_test

import (
	"context"
	"path/filepath"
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
