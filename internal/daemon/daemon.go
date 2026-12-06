package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/engine"
	"github.com/jpo/omarchy-icloud-sync/internal/icloud"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/notify"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
	"github.com/jpo/omarchy-icloud-sync/internal/statusfile"
)

// RemoteFactory constructs a RemoteDriveBackend for a sync cycle.
type RemoteFactory func(ctx context.Context, cfg config.SyncConfig) (engine.RemoteDriveBackend, error)

// Options customizes SyncDaemon (primarily for testing).
type Options struct {
	StateDBPath   string
	LockPath      string
	StatusPath    string
	RemoteFactory RemoteFactory
	Notifier      *notify.Notifier
}

const (
	transientNetworkNotifyThreshold = 3
	transientNetworkBaseRetry       = 10 * time.Second
)

// SyncDaemon combines recursive inotify watching with periodic remote polling.
type SyncDaemon struct {
	Config        config.SyncConfig
	StateDBPath   string
	LockPath      string
	StatusPath    string
	RemoteFactory RemoteFactory
	Notifier      *notify.Notifier

	mu                       sync.Mutex
	dirty                    bool
	lastFSEvent              time.Time
	forceSync                bool
	cancelActive             context.CancelFunc
	consecutiveNetworkErrors int

	stopOnce sync.Once
	stopCh   chan struct{}
	wakeCh   chan struct{}
}

// New creates a SyncDaemon for cfg.
func New(cfg config.SyncConfig, opts Options) *SyncDaemon {
	stateDB := opts.StateDBPath
	if stateDB == "" {
		stateDB = config.GetStateDBPath()
	}
	lockPath := opts.LockPath
	if lockPath == "" {
		lockPath = config.GetLockPath()
	}
	statusPath := opts.StatusPath
	if statusPath == "" {
		if opts.StateDBPath != "" {
			statusPath = filepath.Join(filepath.Dir(opts.StateDBPath), "status.json")
		} else {
			statusPath = config.GetStatusPath()
		}
	}
	rf := opts.RemoteFactory
	if rf == nil {
		rf = func(ctx context.Context, c config.SyncConfig) (engine.RemoteDriveBackend, error) {
			return icloud.Connect(ctx, c, "")
		}
	}
	n := opts.Notifier
	if n == nil {
		n = notify.New("icloud-sync", time.Hour)
	}
	return &SyncDaemon{
		Config:        cfg,
		StateDBPath:   stateDB,
		LockPath:      lockPath,
		StatusPath:    statusPath,
		RemoteFactory: rf,
		Notifier:      n,
		stopCh:        make(chan struct{}),
		wakeCh:        make(chan struct{}, 1),
	}
}

func (d *SyncDaemon) wake() {
	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
}

// RequestStop signals the daemon loop to exit cleanly and cancels any in-flight sync.
func (d *SyncDaemon) RequestStop() {
	d.mu.Lock()
	cancel := d.cancelActive
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.stopOnce.Do(func() { close(d.stopCh) })
	d.wake()
}

// RequestImmediateSync triggers an immediate sync cycle (e.g., from SIGUSR1).
func (d *SyncDaemon) RequestImmediateSync() {
	d.mu.Lock()
	d.forceSync = true
	d.mu.Unlock()
	d.wake()
}

func (d *SyncDaemon) markDirty() {
	d.mu.Lock()
	d.dirty = true
	d.lastFSEvent = time.Now()
	d.mu.Unlock()
	d.wake()
}

func nowFloat() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

func isTransientNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, models.ErrAuthRequired) || errors.Is(err, models.ErrRateLimited) || errors.Is(err, models.ErrICloudSync) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		if urlErr.Timeout() || errors.Is(urlErr.Err, io.EOF) || errors.Is(urlErr.Err, io.ErrUnexpectedEOF) {
			return true
		}
		if strings.Contains(urlErr.Err.Error(), "timeout awaiting response headers") {
			return true
		}
	}
	return false
}

func (d *SyncDaemon) resetNetworkErrors() {
	d.mu.Lock()
	d.consecutiveNetworkErrors = 0
	d.mu.Unlock()
}

func (d *SyncDaemon) incNetworkErrors() int {
	d.mu.Lock()
	d.consecutiveNetworkErrors++
	n := d.consecutiveNetworkErrors
	d.mu.Unlock()
	return n
}

func transientNetworkBackoff(attempt int, pollInterval time.Duration) time.Duration {
	maxBackoff := pollInterval
	if maxBackoff <= 0 || maxBackoff > 1800*time.Second {
		maxBackoff = 1800 * time.Second
	}
	if attempt >= 4 {
		return maxBackoff
	}
	backoff := transientNetworkBaseRetry << (attempt - 1) // 10s, 20s, 40s
	if pollInterval > 0 && backoff > pollInterval {
		backoff = pollInterval
	}
	if backoff > maxBackoff {
		backoff = maxBackoff
	}
	return backoff
}

func (d *SyncDaemon) writeStatus(store *state.Store, st, phase, progress, lastErr string) {
	if d.StatusPath == "" {
		return
	}
	ls := statusfile.LiveStatus{
		UpdatedAt: nowFloat(),
		State:     st,
		Phase:     phase,
		Progress:  progress,
		PID:       os.Getpid(),
		AppleID:   d.Config.AppleID,
		LocalDir:  d.Config.LocalDir,
		LastError: lastErr,
	}
	if store != nil {
		files, folders, err := store.CountItems()
		if err == nil {
			ls.TrackedFiles = files
			ls.TrackedFolders = folders
		}
		if lastRun, err := store.GetLastRun(); err == nil {
			ls.LastRun = lastRun
		}
	}
	_ = statusfile.Write(d.StatusPath, ls)
}

func (d *SyncDaemon) writeStoppedStatus() {
	if d.StatusPath == "" {
		return
	}
	var store *state.Store
	if _, err := os.Stat(d.StateDBPath); err == nil {
		if st, err := state.Open(d.StateDBPath); err == nil {
			store = st
			defer st.Close()
		}
	}
	d.writeStatus(store, "stopped", "", "", "")
}

// RunOnce executes a single sync cycle and returns (succeeded, recommendedBackoff).
func (d *SyncDaemon) RunOnce(ctx context.Context) (bool, time.Duration) {
	startedAt := nowFloat()
	pollInterval := time.Duration(d.Config.PollIntervalSeconds) * time.Second

	lock, err := engine.AcquireSyncLock(d.LockPath, false)
	if err != nil {
		if errors.Is(err, models.ErrSyncLocked) {
			slog.Info("another sync is already in progress; skipping cycle")
			return true, pollInterval
		}
		slog.Error("failed to acquire sync lock", "err", err)
		return false, pollInterval
	}
	defer lock.Release()

	store, err := state.Open(d.StateDBPath)
	if err != nil {
		slog.Error("failed to open state database", "err", err)
		return false, pollInterval
	}
	defer store.Close()

	d.writeStatus(store, "syncing", "connecting", "Connecting to iCloud…", "")

	var (
		progMu       sync.Mutex
		lastWrite    time.Time
		currentPhase = "connecting"
	)
	updateProgress := func(phase, msg string, force bool) {
		progMu.Lock()
		now := time.Now()
		if phase != "" {
			currentPhase = phase
		}
		if !force && now.Sub(lastWrite) < 500*time.Millisecond {
			progMu.Unlock()
			return
		}
		lastWrite = now
		ph := currentPhase
		progMu.Unlock()
		d.writeStatus(store, "syncing", ph, msg, "")
	}

	prog := &engine.SyncProgress{
		OnPhase: func(phase string) {
			switch phase {
			case "scan_local":
				updateProgress(phase, "Scanning local folder…", true)
			case "scan_remote":
				updateProgress(phase, "Scanning iCloud Drive…", true)
			case "plan":
				updateProgress(phase, "Planning sync…", true)
			default:
				updateProgress(phase, "", true)
			}
		},
		OnScanRemote: func(foldersScanned, itemsFound int, _ string) {
			updateProgress("scan_remote", fmt.Sprintf("Scanning remote (%d folders, %d items)…", foldersScanned, itemsFound), false)
		},
		OnActionStart: func(idx, total int, action models.SyncAction) {
			updateProgress("transfer", fmt.Sprintf("Syncing %d/%d: %s", idx, total, filepath.Base(action.RelPath)), false)
		},
		OnSubtreeStart: func(idx, total int, unitRel string, _ *int) {
			if unitRel == "" {
				unitRel = "iCloud Drive"
			}
			updateProgress("scan_remote", fmt.Sprintf("Checking %d/%d: %s", idx, total, unitRel), false)
		},
	}

	engineRan := false
	remote, err := d.RemoteFactory(ctx, d.Config)
	if err == nil {
		eng := engine.New(d.Config, store, remote)
		lastFull, _ := store.GetLastFullScanTime()
		needFull := lastFull == nil || (nowFloat()-*lastFull) >= 86400.0
		engineRan = true
		var result *models.SyncResult
		result, err = eng.RunSync(ctx, engine.SyncOptions{
			DryRun:   false,
			FullScan: needFull,
			Progress: prog,
		})
		if err == nil {
			d.resetNetworkErrors()
			slog.Info("sync finished",
				"uploaded", len(result.Uploaded),
				"downloaded", len(result.Downloaded),
				"deleted_local", len(result.DeletedLocal),
				"deleted_remote", len(result.DeletedRemote),
				"conflicts", len(result.Conflicts),
				"errors", len(result.Errors),
			)
			if len(result.Errors) > 0 {
				d.writeStatus(store, "error", "", "", fmt.Sprintf("%d item(s) failed to sync", len(result.Errors)))
			} else {
				d.writeStatus(store, "idle", "", "", "")
			}
			if len(result.Conflicts) > 0 && d.Config.NotifyOnConflict {
				limit := len(result.Conflicts)
				if limit > 3 {
					limit = 3
				}
				names := make([]string, 0, limit)
				for _, c := range result.Conflicts[:limit] {
					names = append(names, c.OriginalPath)
				}
				joined := strings.Join(names, ", ")
				d.Notifier.Send(
					"iCloud Sync Conflict",
					"Kept both versions for: "+joined,
					notify.UrgencyNormal,
					"conflict:"+joined,
				)
			}
			if len(result.Errors) > 0 && d.Config.NotifyOnError {
				d.Notifier.Send(
					"iCloud Sync Completed with Errors",
					fmt.Sprintf("%d item(s) failed to sync. Run 'icloud-sync service logs' for details.", len(result.Errors)),
					notify.UrgencyNormal,
					"partial_error",
				)
			}
			return len(result.Errors) == 0, pollInterval
		}
	}

	if errors.Is(err, models.ErrAuthRequired) {
		d.resetNetworkErrors()
		slog.Error("authentication required", "err", err)
		if !engineRan {
			_ = store.RecordRun(state.SyncRunInfo{
				StartedAt:  startedAt,
				FinishedAt: nowFloat(),
				Status:     "auth_required",
				Errors:     1,
				Message:    err.Error(),
			})
		}
		d.writeStatus(store, "auth_required", "", "", err.Error())
		if d.Config.NotifyOnAuthRequired {
			d.Notifier.Send(
				"iCloud Sync: Re-authentication Required",
				"Apple requires 2FA verification. Run 'icloud-sync reauth' in a terminal.",
				notify.UrgencyCritical,
				"auth_required",
			)
		}
		backoff := 900 * time.Second
		if pollInterval > backoff {
			backoff = pollInterval
		}
		return false, backoff
	}

	if errors.Is(err, models.ErrRateLimited) {
		d.resetNetworkErrors()
		slog.Warn("rate limited by Apple", "err", err)
		if !engineRan {
			_ = store.RecordRun(state.SyncRunInfo{
				StartedAt:  startedAt,
				FinishedAt: nowFloat(),
				Status:     "error",
				Errors:     1,
				Message:    err.Error(),
			})
		}
		d.writeStatus(store, "error", "", "", err.Error())
		backoff := pollInterval * 2
		if backoff < 900*time.Second {
			backoff = 900 * time.Second
		}
		return false, backoff
	}

	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		slog.Info("sync cycle canceled", "err", err)
		d.writeStatus(store, "stopped", "", "", "")
		return false, pollInterval
	}

	if isTransientNetworkError(err) {
		attempts := d.incNetworkErrors()
		backoff := transientNetworkBackoff(attempts, pollInterval)
		if !engineRan {
			_ = store.RecordRun(state.SyncRunInfo{
				StartedAt:  startedAt,
				FinishedAt: nowFloat(),
				Status:     "error",
				Errors:     1,
				Message:    err.Error(),
			})
		}
		d.writeStatus(store, "error", "", "", err.Error())
		if attempts < transientNetworkNotifyThreshold {
			slog.Warn("transient network error during sync; will retry",
				"attempt", attempts,
				"retry_in", backoff,
				"err", err,
			)
		} else {
			slog.Error("sync cycle failed", "consecutive_network_errors", attempts, "err", err)
			if d.Config.NotifyOnError {
				d.Notifier.Send(
					"iCloud Sync Error",
					err.Error(),
					notify.UrgencyNormal,
					"sync_error",
				)
			}
		}
		return false, backoff
	}

	d.resetNetworkErrors()
	slog.Error("sync cycle failed", "err", err)
	if !engineRan {
		_ = store.RecordRun(state.SyncRunInfo{
			StartedAt:  startedAt,
			FinishedAt: nowFloat(),
			Status:     "error",
			Errors:     1,
			Message:    err.Error(),
		})
	}
	d.writeStatus(store, "error", "", "", err.Error())
	if d.Config.NotifyOnError {
		d.Notifier.Send(
			"iCloud Sync Error",
			err.Error(),
			notify.UrgencyNormal,
			"sync_error",
		)
	}
	backoff := pollInterval
	if backoff > 1800*time.Second {
		backoff = 1800 * time.Second
	}
	return false, backoff
}

// RunForever starts the recursive fsnotify watcher and runs the debounce + polling loop until stopped.
func (d *SyncDaemon) RunForever(ctx context.Context, installSignals bool) error {
	// Never recreate a missing local sync root when the state DB already tracks synced items
	// or exists and cannot be opened/counted (fail closed so a DB read error never bypasses the guard).
	if _, statErr := os.Stat(d.StateDBPath); statErr == nil {
		st, openErr := state.Open(d.StateDBPath)
		if openErr != nil {
			if _, dirErr := os.Stat(d.Config.LocalDir); errors.Is(dirErr, os.ErrNotExist) {
				return fmt.Errorf(
					"%w: local sync root %q does not exist and state database %s could not be opened (%v); refusing to recreate an empty directory",
					models.ErrICloudSync, d.Config.LocalDir, d.StateDBPath, openErr,
				)
			}
		} else {
			files, folders, countErr := st.CountItems()
			_ = st.Close()
			if countErr != nil {
				if _, dirErr := os.Stat(d.Config.LocalDir); errors.Is(dirErr, os.ErrNotExist) {
					return fmt.Errorf(
						"%w: local sync root %q does not exist and state database %s could not be read (%v); refusing to recreate an empty directory",
						models.ErrICloudSync, d.Config.LocalDir, d.StateDBPath, countErr,
					)
				}
			} else if (files + folders) > 0 {
				info, dirErr := os.Stat(d.Config.LocalDir)
				if dirErr != nil {
					if errors.Is(dirErr, os.ErrNotExist) {
						return fmt.Errorf(
							"%w: local sync root %q does not exist while state database %s tracks %d item(s); refusing to recreate an empty directory",
							models.ErrICloudSync, d.Config.LocalDir, d.StateDBPath, files+folders,
						)
					}
					return dirErr
				}
				if !info.IsDir() {
					return fmt.Errorf("%w: local sync root %q is not a directory", models.ErrICloudSync, d.Config.LocalDir)
				}
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		if _, dirErr := os.Stat(d.Config.LocalDir); errors.Is(dirErr, os.ErrNotExist) {
			return fmt.Errorf(
				"%w: local sync root %q does not exist and state database %s could not be checked (%v); refusing to recreate an empty directory",
				models.ErrICloudSync, d.Config.LocalDir, d.StateDBPath, statErr,
			)
		}
	}
	if _, err := os.Stat(d.Config.LocalDir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(d.Config.LocalDir, 0o755); err != nil {
			return err
		}
	}
	localRoot, err := filepath.Abs(d.Config.LocalDir)
	if err != nil {
		localRoot = d.Config.LocalDir
	}
	localRoot, err = filepath.EvalSymlinks(localRoot)
	if err != nil {
		return err
	}
	pathFilter, err := engine.SyncPathFilter(d.Config, d.StateDBPath)
	if err != nil {
		return err
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer watcher.Close()

	addWatchTree := func(root string) {
		_ = filepath.WalkDir(root, func(p string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || !entry.IsDir() {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return filepath.SkipDir
			}
			if p != localRoot {
				relOS, err := filepath.Rel(localRoot, p)
				if err != nil {
					return filepath.SkipDir
				}
				rel := filepath.ToSlash(relOS)
				if !pathFilter.ShouldSync(rel, true) {
					return filepath.SkipDir
				}
			}
			if err := watcher.Add(p); err != nil {
				slog.Debug("failed to watch directory", "path", p, "err", err)
			}
			return nil
		})
	}
	addWatchTree(localRoot)

	// Watch event goroutine
	go func() {
		for {
			select {
			case <-d.stopCh:
				return
			case <-ctx.Done():
				return
			case ev, ok := <-watcher.Events:
				if !ok {
					return
				}
				if ev.Op == fsnotify.Chmod {
					continue
				}
				info, statErr := os.Lstat(ev.Name)
				isDir := statErr == nil && info.IsDir()
				if isDir && ev.Has(fsnotify.Create) {
					addWatchTree(ev.Name)
				}
				relOS, err := filepath.Rel(localRoot, ev.Name)
				if err != nil {
					continue
				}
				rel := filepath.ToSlash(relOS)
				if rel == "" || rel == "." || !filepath.IsLocal(relOS) {
					continue
				}
				if rel == ".icloudignore" {
					if updated, err := engine.SyncPathFilter(d.Config, d.StateDBPath); err == nil {
						pathFilter = updated
						addWatchTree(localRoot)
					}
					d.markDirty()
					continue
				}
				if pathFilter.ShouldSync(rel, isDir) || (statErr != nil && pathFilter.ShouldSync(rel, true)) {
					slog.Debug("local fs event", "op", ev.Op.String(), "path", rel)
					d.markDirty()
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				slog.Warn("fsnotify watcher error", "err", err)
			}
		}
	}()

	if installSignals {
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGUSR1)
		defer signal.Stop(sigCh)
		go func() {
			for {
				select {
				case <-d.stopCh:
					return
				case <-ctx.Done():
					return
				case sig := <-sigCh:
					if sig == syscall.SIGUSR1 {
						slog.Info("received SIGUSR1; scheduling immediate sync")
						d.RequestImmediateSync()
					} else {
						slog.Info("received signal; shutting down daemon", "signal", sig)
						d.RequestStop()
						return
					}
				}
			}
		}()
	}

	runCtx, runCancel := context.WithCancel(ctx)
	d.mu.Lock()
	d.cancelActive = runCancel
	d.mu.Unlock()
	defer func() {
		runCancel()
		d.mu.Lock()
		d.cancelActive = nil
		d.mu.Unlock()
		d.writeStoppedStatus()
	}()

	// Check if RequestStop was already called before RunForever set cancelActive.
	select {
	case <-d.stopCh:
		runCancel()
		return nil
	default:
	}

	slog.Info("started icloud-sync daemon",
		"local_dir", d.Config.LocalDir,
		"poll_seconds", d.Config.PollIntervalSeconds,
		"debounce_seconds", d.Config.DebounceSeconds,
	)

	ok, nextInterval := d.RunOnce(runCtx)
	lastSync := time.Now()
	var backoffUntil time.Time
	if !ok {
		backoffUntil = lastSync.Add(nextInterval)
	}
	debounce := time.Duration(d.Config.DebounceSeconds) * time.Second
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-d.stopCh:
			slog.Info("stopped icloud-sync daemon")
			return nil
		case <-runCtx.Done():
			slog.Info("stopped icloud-sync daemon")
			return nil
		case <-d.wakeCh:
		case <-ticker.C:
		}

		now := time.Now()
		shouldRun := false
		d.mu.Lock()
		if d.forceSync {
			d.forceSync = false
			d.dirty = false
			backoffUntil = time.Time{}
			shouldRun = true
		} else if d.dirty && now.Sub(d.lastFSEvent) >= debounce && !now.Before(backoffUntil) {
			d.dirty = false
			shouldRun = true
		}
		d.mu.Unlock()

		if !shouldRun && now.Sub(lastSync) >= nextInterval {
			shouldRun = true
		}

		if shouldRun {
			ok, nextInterval = d.RunOnce(runCtx)
			lastSync = time.Now()
			if !ok {
				backoffUntil = lastSync.Add(nextInterval)
			} else {
				backoffUntil = time.Time{}
			}
		}
	}
}
