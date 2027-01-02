package daemon_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/daemon"
	"github.com/jpo/omarchy-icloud-sync/internal/engine"
	"github.com/jpo/omarchy-icloud-sync/internal/ignore"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/notify"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
	"github.com/jpo/omarchy-icloud-sync/internal/statusfile"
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
	// An edit during auth backoff must respect the retry deadline.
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

type daemonPartialFailRemote struct{}

func (daemonPartialFailRemote) ListTree(context.Context, *ignore.PathFilter, engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	return nil, errors.New("unused")
}

func (daemonPartialFailRemote) ListRootEntries(context.Context, *ignore.PathFilter) (map[string]models.RemoteItem, error) {
	et1 := "et-root"
	et2 := "et-sub"
	one := 1
	var q int64 = 5
	return map[string]models.RemoteItem{
		"root.txt": {RelPath: "root.txt", ItemType: models.ItemTypeFile, RemoteID: "f-root", DrivewsID: "FILE::root", ETag: &et1, Size: 7, Mtime: 1700000000},
		"sub":      {RelPath: "sub", ItemType: models.ItemTypeFolder, RemoteID: "d-sub", DrivewsID: "FOLDER::sub", ETag: &et2, DirectChildrenCount: &one, FileCount: &one, AssetQuota: &q},
	}, nil
}

func (daemonPartialFailRemote) ListDirectChildren(context.Context, string, *ignore.PathFilter) (map[string]models.RemoteItem, error) {
	return nil, errors.New("unused")
}

func (daemonPartialFailRemote) ListSubtree(context.Context, string, *ignore.PathFilter, engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	return nil, errors.New("subtree list boom")
}

func (daemonPartialFailRemote) DownloadFile(_ context.Context, _ models.RemoteItem, destPath string) error {
	return os.WriteFile(destPath, []byte("root-ok"), 0o644)
}

func (daemonPartialFailRemote) UploadFile(context.Context, string, string, *models.RemoteItem) (models.RemoteItem, error) {
	return models.RemoteItem{}, errors.New("unused")
}

func (daemonPartialFailRemote) Mkdir(context.Context, string) (models.RemoteItem, error) {
	return models.RemoteItem{}, errors.New("unused")
}

func (daemonPartialFailRemote) Delete(context.Context, models.RemoteItem, bool) error {
	return errors.New("unused")
}

func TestDaemonPartialFailureRecordsSingleRunWithCompletedTransfers(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	cfg.NotifyOnError = false

	dbPath := filepath.Join(tmp, "state.db")
	lockPath := filepath.Join(tmp, "sync.lock")

	d := daemon.New(cfg, daemon.Options{
		StateDBPath: dbPath,
		LockPath:    lockPath,
		Notifier:    notify.New("icloud-sync", time.Hour),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			return daemonPartialFailRemote{}, nil
		},
	})

	ok, _ := d.RunOnce(context.Background())
	if ok {
		t.Fatal("expected RunOnce to return false when subtree listing fails")
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var runCount int
	if err := rawDB.QueryRow("SELECT COUNT(*) FROM runs").Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 1 {
		t.Fatalf("expected exactly 1 run row in SQLite history, got %d", runCount)
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	last, err := st.GetLastRun()
	if err != nil || last == nil {
		t.Fatalf("GetLastRun failed: last=%v err=%v", last, err)
	}
	if last.Status != "error" || last.Downloaded != 1 || last.Errors == 0 {
		t.Fatalf("expected single error run preserving downloaded=1, got %+v", last)
	}
	if !strings.Contains(last.Message, "subtree list boom") {
		t.Fatalf("expected failure message to include subtree error, got %q", last.Message)
	}
}

type daemonTransferErrorRemote struct {
	downloadErr error
	calls       *atomic.Int32
}

func (r daemonTransferErrorRemote) ListTree(context.Context, *ignore.PathFilter, engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	et1 := "e1"
	et2 := "e2"
	return map[string]models.RemoteItem{
		"a.txt": {RelPath: "a.txt", ItemType: models.ItemTypeFile, RemoteID: "f1", DrivewsID: "FILE::1", ETag: &et1, Size: 3, Mtime: 1700000000},
		"b.txt": {RelPath: "b.txt", ItemType: models.ItemTypeFile, RemoteID: "f2", DrivewsID: "FILE::2", ETag: &et2, Size: 3, Mtime: 1700000000},
	}, nil
}

func (r daemonTransferErrorRemote) DownloadFile(context.Context, models.RemoteItem, string) error {
	r.calls.Add(1)
	return r.downloadErr
}

func (r daemonTransferErrorRemote) UploadFile(context.Context, string, string, *models.RemoteItem) (models.RemoteItem, error) {
	return models.RemoteItem{}, errors.New("unused")
}

func (r daemonTransferErrorRemote) Mkdir(context.Context, string) (models.RemoteItem, error) {
	return models.RemoteItem{}, errors.New("unused")
}

func (r daemonTransferErrorRemote) Delete(context.Context, models.RemoteItem, bool) error {
	return errors.New("unused")
}

func TestDaemonTransferAuthAndRateLimitErrorsStopTransfersAndBackoff(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus string
	}{
		{
			name:       "auth_required",
			err:        &models.AuthRequiredError{Msg: "session expired mid-transfer"},
			wantStatus: "auth_required",
		},
		{
			name:       "rate_limited",
			err:        &models.RateLimitError{Msg: "HTTP 429 during download"},
			wantStatus: "error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			cfg := config.DefaultConfig()
			cfg.LocalDir = filepath.Join(tmp, "iCloud")
			cfg.PollIntervalSeconds = 30
			cfg.TransferWorkers = 1
			cfg.NotifyOnAuthRequired = false
			cfg.NotifyOnError = false

			dbPath := filepath.Join(tmp, "state.db")
			lockPath := filepath.Join(tmp, "sync.lock")
			var calls atomic.Int32

			d := daemon.New(cfg, daemon.Options{
				StateDBPath: dbPath,
				LockPath:    lockPath,
				Notifier:    notify.New("icloud-sync", time.Hour),
				RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
					return daemonTransferErrorRemote{downloadErr: tc.err, calls: &calls}, nil
				},
			})

			ok, backoff := d.RunOnce(context.Background())
			if ok {
				t.Fatalf("expected RunOnce to return false on %s", tc.name)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("expected transfer loop to stop after first %s error, got %d download attempts", tc.name, got)
			}
			if backoff < 900*time.Second {
				t.Fatalf("expected backoff >= 900s on %s, got %v", tc.name, backoff)
			}

			st, err := state.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			last, err := st.GetLastRun()
			if err != nil || last == nil {
				t.Fatalf("GetLastRun failed: last=%v err=%v", last, err)
			}
			if last.Status != tc.wantStatus {
				t.Fatalf("last run status = %q, want %q (msg=%q)", last.Status, tc.wantStatus, last.Message)
			}
		})
	}
}

type editDuringScanRemote struct {
	daemonTransferErrorRemote
	localPath string
	scans     atomic.Int32
	uploaded  chan string
}

func (r *editDuringScanRemote) ListTree(context.Context, *ignore.PathFilter, engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	if r.scans.Add(1) == 1 {
		return nil, os.WriteFile(r.localPath, []byte("edited during sync"), 0600)
	}
	return nil, nil
}

func (r *editDuringScanRemote) UploadFile(_ context.Context, rel, localPath string, _ *models.RemoteItem) (models.RemoteItem, error) {
	b, err := os.ReadFile(localPath)
	if err != nil {
		return models.RemoteItem{}, err
	}
	r.uploaded <- string(b)
	return models.RemoteItem{ItemType: models.ItemTypeFile, RelPath: rel, Size: int64(len(b))}, nil
}

func TestDaemonSyncsEditsMadeAfterLocalScan(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "local")
	cfg.DebounceSeconds = 1
	rem := &editDuringScanRemote{localPath: filepath.Join(cfg.LocalDir, "edit.txt"), uploaded: make(chan string, 1)}
	d := daemon.New(cfg, daemon.Options{
		StateDBPath: filepath.Join(tmp, "state.db"), LockPath: filepath.Join(tmp, "sync.lock"),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) { return rem, nil },
	})
	done := make(chan error, 1)
	go func() { done <- d.RunForever(context.Background(), false) }()
	defer func() {
		d.RequestStop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case got := <-rem.uploaded:
		if got != "edited during sync" {
			t.Fatalf("uploaded %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight edit did not trigger a follow-up before polling")
	}
}

type daemonEmptyRemote struct{}

func (daemonEmptyRemote) ListTree(context.Context, *ignore.PathFilter, engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	return map[string]models.RemoteItem{}, nil
}
func (daemonEmptyRemote) DownloadFile(context.Context, models.RemoteItem, string) error {
	return errors.New("unused")
}
func (daemonEmptyRemote) UploadFile(context.Context, string, string, *models.RemoteItem) (models.RemoteItem, error) {
	return models.RemoteItem{}, errors.New("unused")
}
func (daemonEmptyRemote) Mkdir(context.Context, string) (models.RemoteItem, error) {
	return models.RemoteItem{}, errors.New("unused")
}
func (daemonEmptyRemote) Delete(context.Context, models.RemoteItem, bool) error {
	return errors.New("unused")
}

func installFakeNotifySend(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "notifications.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + logFile + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "notify-send"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	return logFile
}

func countNotificationLines(t *testing.T, logFile string) int {
	t.Helper()
	raw, err := os.ReadFile(logFile)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func TestDaemonTransientNetworkErrorsRetryFastAndGateNotifications(t *testing.T) {
	notifyLog := installFakeNotifySend(t)

	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	cfg.PollIntervalSeconds = 300
	cfg.NotifyOnError = true

	var nextErr error
	var useEmptyRemote bool
	d := daemon.New(cfg, daemon.Options{
		StateDBPath: filepath.Join(tmp, "state.db"),
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", 0),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			if useEmptyRemote {
				return daemonEmptyRemote{}, nil
			}
			return nil, nextErr
		},
	})

	dnsErr := &url.Error{
		Op:  "Post",
		URL: "setup.icloud.com",
		Err: &net.DNSError{Err: "Temporary failure in name resolution", Name: "setup.icloud.com", IsTemporary: true},
	}
	nextErr = dnsErr

	// Attempt 1: short 10s retry, no notification yet.
	ok, backoff := d.RunOnce(context.Background())
	if ok || backoff != 10*time.Second {
		t.Fatalf("attempt 1: ok=%v backoff=%v, want false / 10s", ok, backoff)
	}
	if got := countNotificationLines(t, notifyLog); got != 0 {
		t.Fatalf("attempt 1: expected 0 notifications, got %d", got)
	}

	// Attempt 2: 20s retry, still no notification.
	ok, backoff = d.RunOnce(context.Background())
	if ok || backoff != 20*time.Second {
		t.Fatalf("attempt 2: ok=%v backoff=%v, want false / 20s", ok, backoff)
	}
	if got := countNotificationLines(t, notifyLog); got != 0 {
		t.Fatalf("attempt 2: expected 0 notifications, got %d", got)
	}

	// Attempt 3: 40s retry, threshold reached -> 1 notification sent.
	ok, backoff = d.RunOnce(context.Background())
	if ok || backoff != 40*time.Second {
		t.Fatalf("attempt 3: ok=%v backoff=%v, want false / 40s", ok, backoff)
	}
	if got := countNotificationLines(t, notifyLog); got != 1 {
		t.Fatalf("attempt 3: expected 1 notification, got %d", got)
	}

	// Attempt 4: backs off to full poll interval (300s).
	ok, backoff = d.RunOnce(context.Background())
	if ok || backoff != 300*time.Second {
		t.Fatalf("attempt 4: ok=%v backoff=%v, want false / 300s", ok, backoff)
	}
	if got := countNotificationLines(t, notifyLog); got != 2 {
		t.Fatalf("attempt 4: expected 2 notifications, got %d", got)
	}

	// Successful sync resets consecutive network error counter.
	useEmptyRemote = true
	ok, backoff = d.RunOnce(context.Background())
	if !ok || backoff != 300*time.Second {
		t.Fatalf("recovery sync: ok=%v backoff=%v, want true / 300s", ok, backoff)
	}

	// Subsequent single http2 header timeout starts fresh: 10s retry, no new notification.
	useEmptyRemote = false
	nextErr = fmt.Errorf("failed to fetch remote folder Desktop: %w", &url.Error{
		Op:  "Post",
		URL: "p102-drivews.icloud.com",
		Err: errors.New("http2: timeout awaiting response headers"),
	})
	ok, backoff = d.RunOnce(context.Background())
	if ok || backoff != 10*time.Second {
		t.Fatalf("post-recovery http2 timeout: ok=%v backoff=%v, want false / 10s", ok, backoff)
	}
	if got := countNotificationLines(t, notifyLog); got != 2 {
		t.Fatalf("post-recovery http2 timeout: expected notification count to stay 2, got %d", got)
	}
}

func TestDaemonNonTransientErrorNotifiesImmediately(t *testing.T) {
	notifyLog := installFakeNotifySend(t)

	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	cfg.PollIntervalSeconds = 300
	cfg.NotifyOnError = true

	d := daemon.New(cfg, daemon.Options{
		StateDBPath: filepath.Join(tmp, "state.db"),
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", 0),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			return nil, fmt.Errorf("%w: local sync root identity changed", models.ErrICloudSync)
		},
	})

	ok, backoff := d.RunOnce(context.Background())
	if ok || backoff != 300*time.Second {
		t.Fatalf("non-transient error: ok=%v backoff=%v, want false / 300s", ok, backoff)
	}
	if got := countNotificationLines(t, notifyLog); got != 1 {
		t.Fatalf("expected immediate notification for non-transient error, got %d", got)
	}
}

type daemonErrRemote struct {
	daemonEmptyRemote
	listErr error
	closed  *atomic.Int32
}

func (r daemonErrRemote) ListTree(context.Context, *ignore.PathFilter, engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return map[string]models.RemoteItem{}, nil
}

func (r daemonErrRemote) Close() error {
	if r.closed != nil {
		r.closed.Add(1)
	}
	return nil
}

func TestDaemonTransientNetworkErrorsSuppressStatusAndDBUntilThreshold(t *testing.T) {
	notifyLog := installFakeNotifySend(t)

	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	if err := os.MkdirAll(cfg.LocalDir, 0o755); err != nil {
		t.Fatalf("mkdir local_dir: %v", err)
	}
	cfg.PollIntervalSeconds = 300
	cfg.NotifyOnError = true

	dbPath := filepath.Join(tmp, "state.db")
	statusPath := filepath.Join(tmp, "status.json")

	dnsErr := &url.Error{
		Op:  "Post",
		URL: "setup.icloud.com",
		Err: &net.DNSError{Err: "server misbehaving", Name: "setup.icloud.com", IsTemporary: true},
	}
	http2Err := &url.Error{
		Op:  "Post",
		URL: "p102-drivews.icloud.com",
		Err: errors.New("http2: timeout awaiting response headers"),
	}

	var mode string
	var closedCount atomic.Int32
	d := daemon.New(cfg, daemon.Options{
		StateDBPath: dbPath,
		LockPath:    filepath.Join(tmp, "sync.lock"),
		StatusPath:  statusPath,
		Notifier:    notify.New("icloud-sync", 0),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			switch mode {
			case "dns":
				return nil, dnsErr
			case "mid_sync":
				return daemonErrRemote{listErr: http2Err, closed: &closedCount}, nil
			default:
				return daemonErrRemote{closed: &closedCount}, nil
			}
		},
	})

	// Seed a clean "ok" run first so we can verify transient retries do not overwrite lastRun with "error".
	mode = "ok"
	if ok, _ := d.RunOnce(context.Background()); !ok {
		t.Fatal("initial sync should succeed")
	}
	if closedCount.Load() != 1 {
		t.Fatalf("expected remote Close() to be called after RunOnce, got %d", closedCount.Load())
	}

	assertIdleAndLastRunOK := func(label string) {
		t.Helper()
		live, err := statusfile.Read(statusPath)
		if err != nil || live == nil {
			t.Fatalf("%s: read status.json: %v", label, err)
		}
		if live.State != "idle" || live.LastError != "" || live.Phase != "retrying" {
			t.Fatalf("%s: expected idle/retrying with empty last_error, got state=%q phase=%q last_error=%q", label, live.State, live.Phase, live.LastError)
		}
		st, err := state.Open(dbPath)
		if err != nil {
			t.Fatalf("%s: open db: %v", label, err)
		}
		defer st.Close()
		lastRun, err := st.GetLastRun()
		if err != nil || lastRun == nil {
			t.Fatalf("%s: GetLastRun: %v", label, err)
		}
		if lastRun.Status != "ok" {
			t.Fatalf("%s: expected last run status to remain ok during transient retry, got %q (%s)", label, lastRun.Status, lastRun.Message)
		}
	}

	// Attempt 1 (pre-engine DNS failure): no error status, no DB error run, no notification.
	mode = "dns"
	if ok, backoff := d.RunOnce(context.Background()); ok || backoff != 10*time.Second {
		t.Fatalf("attempt 1: ok=%v backoff=%v, want false / 10s", ok, backoff)
	}
	assertIdleAndLastRunOK("attempt 1 (dns)")

	// Attempt 2 (mid-engine http2 timeout): still suppressed in status.json and DB, remote still closed.
	mode = "mid_sync"
	if ok, backoff := d.RunOnce(context.Background()); ok || backoff != 20*time.Second {
		t.Fatalf("attempt 2: ok=%v backoff=%v, want false / 20s", ok, backoff)
	}
	assertIdleAndLastRunOK("attempt 2 (mid_sync)")
	if closedCount.Load() != 2 {
		t.Fatalf("expected remote Close() after mid-sync error, got %d", closedCount.Load())
	}
	if got := countNotificationLines(t, notifyLog); got != 0 {
		t.Fatalf("expected 0 notifications before threshold, got %d", got)
	}

	// Attempt 3: reaches threshold -> writes error status, records error run, notifies.
	if ok, backoff := d.RunOnce(context.Background()); ok || backoff != 40*time.Second {
		t.Fatalf("attempt 3: ok=%v backoff=%v, want false / 40s", ok, backoff)
	}
	live, err := statusfile.Read(statusPath)
	if err != nil || live == nil {
		t.Fatalf("attempt 3: read status.json: %v", err)
	}
	if live.State != "error" || live.LastError == "" {
		t.Fatalf("attempt 3: expected error state with last_error, got state=%q last_error=%q", live.State, live.LastError)
	}
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("attempt 3: open db: %v", err)
	}
	lastRun, err := st.GetLastRun()
	_ = st.Close()
	if err != nil || lastRun == nil || lastRun.Status != "error" {
		t.Fatalf("attempt 3: expected error lastRun in db, got %+v (err=%v)", lastRun, err)
	}
	if got := countNotificationLines(t, notifyLog); got != 1 {
		t.Fatalf("attempt 3: expected 1 notification, got %d", got)
	}
}

func TestDaemonTransientNetworkErrorsResetAfterWallClockGap(t *testing.T) {
	notifyLog := installFakeNotifySend(t)

	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	cfg.PollIntervalSeconds = 300
	cfg.NotifyOnError = true

	curTime := time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC)
	dnsErr := &url.Error{
		Op:  "Post",
		URL: "setup.icloud.com",
		Err: &net.DNSError{Err: "server misbehaving", Name: "setup.icloud.com", IsTemporary: true},
	}

	d := daemon.New(cfg, daemon.Options{
		StateDBPath: filepath.Join(tmp, "state.db"),
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", 0),
		Now:         func() time.Time { return curTime },
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			return nil, dnsErr
		},
	})

	// Attempts 1 and 2 happen close together.
	if _, backoff := d.RunOnce(context.Background()); backoff != 10*time.Second {
		t.Fatalf("attempt 1 backoff = %v, want 10s", backoff)
	}
	curTime = curTime.Add(10 * time.Second)
	if _, backoff := d.RunOnce(context.Background()); backoff != 20*time.Second {
		t.Fatalf("attempt 2 backoff = %v, want 20s", backoff)
	}

	// Simulate laptop sleeping for 2 hours: stale consecutive error count should reset to attempt 1.
	curTime = curTime.Add(2 * time.Hour)
	if _, backoff := d.RunOnce(context.Background()); backoff != 10*time.Second {
		t.Fatalf("post-sleep backoff = %v, want 10s (reset to attempt 1)", backoff)
	}
	if got := countNotificationLines(t, notifyLog); got != 0 {
		t.Fatalf("expected 0 notifications after stale error reset, got %d", got)
	}
}

func TestDaemonStartupWaitsForNetworkReady(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	if err := os.MkdirAll(cfg.LocalDir, 0o755); err != nil {
		t.Fatalf("mkdir local_dir: %v", err)
	}
	cfg.PollIntervalSeconds = 300
	cfg.DebounceSeconds = 1

	var checks atomic.Int32
	var syncCalls atomic.Int32
	var d *daemon.SyncDaemon
	d = daemon.New(cfg, daemon.Options{
		StateDBPath:        filepath.Join(tmp, "state.db"),
		LockPath:           filepath.Join(tmp, "sync.lock"),
		Notifier:           notify.New("icloud-sync", time.Hour),
		NetworkWaitTimeout: 2 * time.Second,
		NetworkWaitPoll:    15 * time.Millisecond,
		NetworkCheck: func(context.Context) bool {
			return checks.Add(1) >= 3
		},
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			syncCalls.Add(1)
			d.RequestStop()
			return daemonEmptyRemote{}, nil
		},
	})

	if err := d.RunForever(context.Background(), false); err != nil {
		t.Fatalf("RunForever returned error: %v", err)
	}
	if checks.Load() < 3 {
		t.Fatalf("expected startup wait to poll NetworkCheck at least 3 times, got %d", checks.Load())
	}
	if syncCalls.Load() != 1 {
		t.Fatalf("expected 1 sync call once network came up, got %d", syncCalls.Load())
	}
}

func TestDaemonStartupWaitStopsImmediatelyOnRequestStop(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "iCloud")
	if err := os.MkdirAll(cfg.LocalDir, 0o755); err != nil {
		t.Fatalf("mkdir local_dir: %v", err)
	}

	var syncCalls atomic.Int32
	d := daemon.New(cfg, daemon.Options{
		StateDBPath:        filepath.Join(tmp, "state.db"),
		LockPath:           filepath.Join(tmp, "sync.lock"),
		Notifier:           notify.New("icloud-sync", time.Hour),
		NetworkWaitTimeout: 30 * time.Second,
		NetworkWaitPoll:    20 * time.Millisecond,
		NetworkCheck:       func(context.Context) bool { return false },
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			syncCalls.Add(1)
			return daemonEmptyRemote{}, nil
		},
	})

	done := make(chan error, 1)
	go func() {
		done <- d.RunForever(context.Background(), false)
	}()

	time.Sleep(50 * time.Millisecond)
	d.RequestStop()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunForever returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("daemon did not exit promptly during startup network wait")
	}
	if syncCalls.Load() != 0 {
		t.Fatalf("expected 0 sync calls when stopped during startup wait, got %d", syncCalls.Load())
	}
}

type daemonInMemoryRemote struct {
	mu      sync.Mutex
	files   map[string][]byte
	items   map[string]models.RemoteItem
	failErr error
	nextID  int
}

func newDaemonInMemoryRemote() *daemonInMemoryRemote {
	return &daemonInMemoryRemote{
		files: make(map[string][]byte),
		items: make(map[string]models.RemoteItem),
	}
}

func (r *daemonInMemoryRemote) setFail(err error) {
	r.mu.Lock()
	r.failErr = err
	r.mu.Unlock()
}

func (r *daemonInMemoryRemote) fileContent(rel string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.files[rel]
	return string(b), ok
}

func (r *daemonInMemoryRemote) ListTree(_ context.Context, _ *ignore.PathFilter, _ engine.ListTreeOptions) (map[string]models.RemoteItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return nil, r.failErr
	}
	out := make(map[string]models.RemoteItem, len(r.items))
	for k, v := range r.items {
		out[k] = v
	}
	return out, nil
}

func (r *daemonInMemoryRemote) DownloadFile(_ context.Context, remote models.RemoteItem, destPath string) error {
	r.mu.Lock()
	if r.failErr != nil {
		err := r.failErr
		r.mu.Unlock()
		return err
	}
	data := append([]byte(nil), r.files[remote.RelPath]...)
	r.mu.Unlock()
	return os.WriteFile(destPath, data, 0o644)
}

func (r *daemonInMemoryRemote) UploadFile(_ context.Context, relPath string, localPath string, existing *models.RemoteItem) (models.RemoteItem, error) {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return models.RemoteItem{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return models.RemoteItem{}, r.failErr
	}
	r.nextID++
	id := fmt.Sprintf("doc-%d", r.nextID)
	dwsID := fmt.Sprintf("FILE::%d", r.nextID)
	if existing != nil && existing.RemoteID != "" {
		id = existing.RemoteID
		dwsID = existing.DrivewsID
	}
	etag := fmt.Sprintf("et-%d", r.nextID)
	item := models.RemoteItem{
		RelPath:   relPath,
		ItemType:  models.ItemTypeFile,
		RemoteID:  id,
		DrivewsID: dwsID,
		ETag:      &etag,
		Size:      int64(len(data)),
		Mtime:     float64(time.Now().Unix()),
	}
	r.files[relPath] = data
	r.items[relPath] = item
	return item, nil
}

func (r *daemonInMemoryRemote) Mkdir(_ context.Context, relPath string) (models.RemoteItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return models.RemoteItem{}, r.failErr
	}
	r.nextID++
	etag := fmt.Sprintf("et-%d", r.nextID)
	item := models.RemoteItem{
		RelPath:   relPath,
		ItemType:  models.ItemTypeFolder,
		RemoteID:  fmt.Sprintf("dir-%d", r.nextID),
		DrivewsID: fmt.Sprintf("FOLDER::%d", r.nextID),
		ETag:      &etag,
	}
	r.items[relPath] = item
	return item, nil
}

func (r *daemonInMemoryRemote) Delete(_ context.Context, remote models.RemoteItem, _ bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return r.failErr
	}
	delete(r.files, remote.RelPath)
	delete(r.items, remote.RelPath)
	return nil
}

func TestDaemonScheduledFullScanVerifiesPreservedMtimeEdit(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(localDir, "note.txt")
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.WriteFile(notePath, []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(notePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "state.db")
	rem := newDaemonInMemoryRemote()
	now := time.Now()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.NotifyOnError = false

	d := daemon.New(cfg, daemon.Options{
		StateDBPath: dbPath,
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", time.Hour),
		Now:         func() time.Time { return now },
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			return rem, nil
		},
	})

	if ok, _ := d.RunOnce(context.Background()); !ok {
		t.Fatal("initial sync failed")
	}
	if got, _ := rem.fileContent("note.txt"); got != "aaaa" {
		t.Fatalf("initial remote content = %q, want %q", got, "aaaa")
	}

	// Modify content while preserving size and mtime, without any fsnotify event.
	if err := os.WriteFile(notePath, []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(notePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Incremental poll (< 24h) skips hashing untouched files.
	now = now.Add(10 * time.Minute)
	if ok, _ := d.RunOnce(context.Background()); !ok {
		t.Fatal("incremental sync failed")
	}
	if got, _ := rem.fileContent("note.txt"); got != "aaaa" {
		t.Fatalf("incremental sync unexpectedly uploaded %q", got)
	}

	// Scheduled 24h pass must verify file contents and upload the preserved-mtime edit.
	now = now.Add(25 * time.Hour)
	if ok, _ := d.RunOnce(context.Background()); !ok {
		t.Fatal("scheduled full scan failed")
	}
	if got, _ := rem.fileContent("note.txt"); got != "bbbb" {
		t.Fatalf("scheduled 24h pass missed preserved-mtime edit: remote has %q, want %q", got, "bbbb")
	}
}

func TestDaemonFSNotifyPreservedMtimeEditUploadedImmediately(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "iCloud")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(localDir, "note.txt")
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.WriteFile(notePath, []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(notePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "state.db")
	rem := newDaemonInMemoryRemote()

	cfg := config.DefaultConfig()
	cfg.LocalDir = localDir
	cfg.DebounceSeconds = 1
	cfg.PollIntervalSeconds = 300
	cfg.NotifyOnError = false

	var syncCalls atomic.Int32
	d := daemon.New(cfg, daemon.Options{
		StateDBPath: dbPath,
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("icloud-sync", time.Hour),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			syncCalls.Add(1)
			return rem, nil
		},
	})

	done := make(chan error, 1)
	go func() { done <- d.RunForever(context.Background(), false) }()

	// Wait for startup sync to finish (which sets last_full_scan_at so subsequent runs are incremental).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, ok := rem.fileContent("note.txt"); ok && got == "aaaa" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, _ := rem.fileContent("note.txt"); got != "aaaa" {
		d.RequestStop()
		<-done
		t.Fatalf("initial sync did not upload note.txt: got %q", got)
	}

	// Simulate a transient failure on the first post-edit sync, then recover, to verify
	// dirty paths are preserved across failed cycles until verified cleanly.
	rem.setFail(&url.Error{
		Op:  "Post",
		URL: "p102-drivews.icloud.com",
		Err: errors.New("http2: timeout awaiting response headers"),
	})

	// Edit note.txt in place with identical size and restored mtime.
	if err := os.WriteFile(notePath, []byte("zzzz"), 0o644); err != nil {
		d.RequestStop()
		<-done
		t.Fatal(err)
	}
	if err := os.Chtimes(notePath, oldTime, oldTime); err != nil {
		d.RequestStop()
		<-done
		t.Fatal(err)
	}

	// Wait for the debounced sync attempt to hit the transient failure.
	deadline = time.Now().Add(5 * time.Second)
	for syncCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if syncCalls.Load() < 2 {
		d.RequestStop()
		<-done
		t.Fatalf("expected debounced sync after preserved-mtime edit, got %d sync calls", syncCalls.Load())
	}

	// Clear the transient failure and trigger an immediate sync; preserved dirtyPath must still upload!
	rem.setFail(nil)
	d.RequestImmediateSync()

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := rem.fileContent("note.txt"); got == "zzzz" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	d.RequestStop()
	<-done

	if got, _ := rem.fileContent("note.txt"); got != "zzzz" {
		t.Fatalf("fsnotify dirty-path verification missed preserved-mtime edit after retry: remote has %q, want %q", got, "zzzz")
	}
}
