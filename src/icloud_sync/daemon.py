"""Continuous local watcher + periodic remote poller daemon."""

from __future__ import annotations

import logging
import signal
import threading
import time
from collections.abc import Callable
from pathlib import Path

from watchdog.events import FileSystemEvent, FileSystemEventHandler
from watchdog.observers import Observer

from icloud_sync.config import SyncConfig, get_lock_path, get_state_db_path
from icloud_sync.engine import RemoteDriveBackend, SyncEngine, acquire_sync_lock
from icloud_sync.ignore import PathFilter
from icloud_sync.models import AuthRequiredError, RateLimitError, SyncLockedError
from icloud_sync.notify import Notifier
from icloud_sync.remote import PyiCloudDriveAdapter
from icloud_sync.state import StateStore, SyncRunInfo

LOGGER = logging.getLogger(__name__)


class _LocalChangeHandler(FileSystemEventHandler):
    """Watchdog event handler that marks the daemon dirty when relevant files change."""

    def __init__(
        self,
        local_dir: Path,
        path_filter: PathFilter,
        on_change: Callable[[], None],
        is_suppressed: Callable[[], bool],
    ) -> None:
        super().__init__()
        self.local_dir = local_dir.resolve()
        self.path_filter = path_filter
        self.on_change = on_change
        self.is_suppressed = is_suppressed

    def on_any_event(self, event: FileSystemEvent) -> None:
        if self.is_suppressed():
            return
        if event.event_type in ("opened", "closed_no_write"):
            return

        paths = [event.src_path]
        dest_path = getattr(event, "dest_path", None)
        if dest_path:
            paths.append(dest_path)

        for raw in paths:
            try:
                rel = Path(os_fsdecode(raw)).resolve().relative_to(self.local_dir).as_posix()
            except ValueError:
                continue
            if rel in ("", "."):
                continue
            if self.path_filter.should_sync(rel, is_dir=event.is_directory):
                LOGGER.debug("Local fs event (%s): %s", event.event_type, rel)
                self.on_change()
                return


def os_fsdecode(path: str | bytes) -> str:
    return path.decode("utf-8", errors="surrogateescape") if isinstance(path, bytes) else path


class SyncDaemon:
    """Background daemon combining inotify/watchdog local watching with remote polling."""

    def __init__(
        self,
        config: SyncConfig,
        *,
        state_db_path: Path | None = None,
        lock_path: Path | None = None,
        remote_factory: Callable[[SyncConfig], RemoteDriveBackend] | None = None,
        notifier: Notifier | None = None,
    ) -> None:
        self.config = config
        self.state_db_path = state_db_path or get_state_db_path()
        self.lock_path = lock_path or get_lock_path()
        self.remote_factory = remote_factory or (lambda cfg: PyiCloudDriveAdapter.connect(cfg))
        self.notifier = notifier or Notifier(min_interval_seconds=3600.0)

        self._stop_event = threading.Event()
        self._wake_event = threading.Event()
        self._lock = threading.Lock()
        self._dirty = False
        self._last_fs_event = 0.0
        self._force_sync = False
        self._suppress_until = 0.0
        self._is_syncing = False

    def request_stop(self) -> None:
        """Signal the daemon loop to exit cleanly."""
        self._stop_event.set()
        self._wake_event.set()

    def request_immediate_sync(self) -> None:
        """Trigger an immediate sync cycle (e.g. from SIGUSR1)."""
        with self._lock:
            self._force_sync = True
        self._wake_event.set()

    def _mark_dirty(self) -> None:
        with self._lock:
            self._dirty = True
            self._last_fs_event = time.monotonic()
        self._wake_event.set()

    def _is_suppressed(self) -> bool:
        return self._is_syncing or time.monotonic() < self._suppress_until

    def _install_signal_handlers(self) -> None:
        def _handle_stop(signum: int, _frame: object) -> None:
            LOGGER.info("Received signal %d; shutting down daemon.", signum)
            self.request_stop()

        def _handle_usr1(_signum: int, _frame: object) -> None:
            LOGGER.info("Received SIGUSR1; scheduling immediate sync.")
            self.request_immediate_sync()

        signal.signal(signal.SIGTERM, _handle_stop)
        signal.signal(signal.SIGINT, _handle_stop)
        if hasattr(signal, "SIGUSR1"):
            signal.signal(signal.SIGUSR1, _handle_usr1)

    def run_once(self) -> tuple[bool, float]:
        """Run a single sync attempt; returns (succeeded, recommended_backoff_seconds)."""
        started_at = time.time()
        self._is_syncing = True
        try:
            with (
                acquire_sync_lock(self.lock_path, blocking=False),
                StateStore(self.state_db_path) as state,
            ):
                try:
                    remote = self.remote_factory(self.config)
                    engine = SyncEngine(self.config, state, remote)
                    last_full = state.get_last_full_scan_time()
                    need_full = last_full is None or (time.time() - last_full) >= 86400.0
                    result = engine.run_sync(dry_run=False, full_scan=need_full)
                except AuthRequiredError as exc:
                    LOGGER.error("Authentication required: %s", exc)
                    state.record_run(
                        SyncRunInfo(
                            started_at=started_at,
                            finished_at=time.time(),
                            status="auth_required",
                            errors=1,
                            message=str(exc),
                        )
                    )
                    if self.config.notify_on_auth_required:
                        self.notifier.send(
                            "iCloud Sync: Re-authentication Required",
                            "Apple requires 2FA verification. "
                            "Run 'icloud-sync reauth' in a terminal.",
                            urgency="critical",
                            category_key="auth_required",
                        )
                    return False, max(900.0, float(self.config.poll_interval_seconds))
                except RateLimitError as exc:
                    LOGGER.warning("Rate limited by Apple: %s", exc)
                    state.record_run(
                        SyncRunInfo(
                            started_at=started_at,
                            finished_at=time.time(),
                            status="error",
                            errors=1,
                            message=str(exc),
                        )
                    )
                    return False, max(900.0, float(self.config.poll_interval_seconds) * 2)
                except Exception as exc:
                    LOGGER.exception("Sync cycle failed: %s", exc)
                    state.record_run(
                        SyncRunInfo(
                            started_at=started_at,
                            finished_at=time.time(),
                            status="error",
                            errors=1,
                            message=str(exc),
                        )
                    )
                    if self.config.notify_on_error:
                        self.notifier.send(
                            "iCloud Sync Error",
                            str(exc),
                            urgency="normal",
                            category_key="sync_error",
                        )
                    return False, min(1800.0, float(self.config.poll_interval_seconds))

                LOGGER.info(
                    "Sync finished: +%d uploaded, +%d downloaded, -%d local, -%d remote, "
                    "%d conflicts, %d errors",
                    len(result.uploaded),
                    len(result.downloaded),
                    len(result.deleted_local),
                    len(result.deleted_remote),
                    len(result.conflicts),
                    len(result.errors),
                )
                if result.conflicts and self.config.notify_on_conflict:
                    names = ", ".join(orig for orig, _ in result.conflicts[:3])
                    self.notifier.send(
                        "iCloud Sync Conflict",
                        f"Kept both versions for: {names}",
                        urgency="normal",
                        category_key=f"conflict:{names}",
                    )
                if result.errors and self.config.notify_on_error:
                    self.notifier.send(
                        "iCloud Sync Completed with Errors",
                        f"{len(result.errors)} item(s) failed to sync. "
                        "Run 'icloud-sync service logs' for details.",
                        urgency="normal",
                        category_key="partial_error",
                    )
                return not result.errors, float(self.config.poll_interval_seconds)
        except SyncLockedError:
            LOGGER.info("Another sync is already in progress; skipping cycle.")
            return True, float(self.config.poll_interval_seconds)
        finally:
            self._suppress_until = time.monotonic() + 1.5
            self._is_syncing = False

    def run_forever(self, *, install_signals: bool = True) -> None:
        """Start watchdog observer and run the main debounce + polling loop until stopped."""
        if install_signals:
            self._install_signal_handlers()

        self.config.local_dir.mkdir(parents=True, exist_ok=True)
        path_filter = PathFilter.from_local_dir(
            self.config.local_dir,
            ignore_patterns=self.config.ignore_patterns,
            include_folders=self.config.include_folders,
        )

        handler = _LocalChangeHandler(
            self.config.local_dir,
            path_filter,
            on_change=self._mark_dirty,
            is_suppressed=self._is_suppressed,
        )
        observer = Observer()
        observer.schedule(handler, str(self.config.local_dir), recursive=True)
        observer.start()
        LOGGER.info(
            "Started icloud-sync daemon watching %s (poll=%ds, debounce=%ds)",
            self.config.local_dir,
            self.config.poll_interval_seconds,
            self.config.debounce_seconds,
        )

        try:
            # Perform an initial sync on startup
            _, next_interval = self.run_once()
            last_sync = time.monotonic()

            while not self._stop_event.is_set():
                self._wake_event.wait(timeout=0.5)
                self._wake_event.clear()
                if self._stop_event.is_set():
                    break

                now = time.monotonic()
                should_run = False
                with self._lock:
                    if self._force_sync:
                        self._force_sync = False
                        self._dirty = False
                        should_run = True
                    elif (
                        self._dirty and (now - self._last_fs_event) >= self.config.debounce_seconds
                    ):
                        self._dirty = False
                        should_run = True

                if not should_run and (now - last_sync) >= next_interval:
                    should_run = True

                if should_run:
                    _, next_interval = self.run_once()
                    last_sync = time.monotonic()
        finally:
            observer.stop()
            observer.join(timeout=5.0)
            LOGGER.info("Stopped icloud-sync daemon.")
