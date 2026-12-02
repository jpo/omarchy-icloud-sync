"""Local filesystem scanning, safe trashing, locking, and sync plan execution."""

from __future__ import annotations

import fcntl
import hashlib
import logging
import os
import shutil
import socket
import time
from collections.abc import Callable, Iterator
from concurrent.futures import FIRST_COMPLETED, Future, ThreadPoolExecutor, wait
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path, PurePosixPath
from typing import Protocol
from urllib.parse import quote

from icloud_sync.config import SyncConfig, ensure_private_dir, get_lock_path
from icloud_sync.ignore import PathFilter
from icloud_sync.models import (
    ActionKind,
    LocalItem,
    RemoteItem,
    SyncAction,
    SyncLockedError,
    SyncResult,
)
from icloud_sync.planner import plan_sync
from icloud_sync.state import FolderFingerprint, StateStore, SyncRecord, SyncRunInfo

LOGGER = logging.getLogger(__name__)


ScanProgressCallback = Callable[[int, int, str], None]
StatusCallback = Callable[[str], None]

EXPAND_SUBTREE_THRESHOLD = 500


@dataclass(slots=True)
class SyncProgress:
    """Optional progress callbacks invoked during a sync run."""

    on_phase: Callable[[str], None] | None = None
    on_scan_remote: ScanProgressCallback | None = None
    on_status: StatusCallback | None = None
    on_plan_ready: Callable[[int, int, list[SyncAction]], None] | None = None
    on_action_start: Callable[[int, int, SyncAction], None] | None = None
    on_action_done: Callable[[int, int, SyncAction, str | None], None] | None = None
    on_subtree_start: Callable[[int, int, str, int | None], None] | None = None
    on_subtree_done: Callable[[int, int, str, SyncResult], None] | None = None


class RemoteDriveBackend(Protocol):
    """Protocol implemented by PyiCloudDriveAdapter and test fakes."""

    def list_tree(
        self,
        path_filter: PathFilter,
        *,
        on_progress: ScanProgressCallback | None = None,
        folder_cache: dict[str, FolderFingerprint] | None = None,
        cached_baseline: dict[str, SyncRecord] | None = None,
    ) -> dict[str, RemoteItem]:
        """Return all synced remote items keyed by normalized POSIX rel_path."""
        ...

    def download_file(self, remote: RemoteItem, dest_path: Path) -> None:
        """Download remote file atomically to dest_path."""
        ...

    def upload_file(
        self, rel_path: str, local_path: Path, existing: RemoteItem | None
    ) -> RemoteItem:
        """Upload local_path to rel_path and return the refreshed RemoteItem metadata."""
        ...

    def mkdir(self, rel_path: str) -> RemoteItem:
        """Create remote folder at rel_path (ensuring parents exist) and return RemoteItem."""
        ...

    def delete(self, remote: RemoteItem, *, use_trash: bool = True) -> None:
        """Delete or move to iCloud Trash a remote file or folder."""
        ...


def compute_sha256(path: Path, chunk_size: int = 1024 * 1024) -> str:
    """Compute SHA-256 hex digest of a local file."""
    hasher = hashlib.sha256()
    with path.open("rb") as f:
        while chunk := f.read(chunk_size):
            hasher.update(chunk)
    return hasher.hexdigest()


def scan_local_tree(local_dir: Path, path_filter: PathFilter) -> dict[str, LocalItem]:
    """Walk local_dir and return filtered LocalItem snapshots."""
    items: dict[str, LocalItem] = {}
    if not local_dir.exists():
        return items

    for root, dirs, files in os.walk(local_dir, followlinks=False):
        root_path = Path(root)
        rel_root = root_path.relative_to(local_dir)

        # Prune ignored or unincluded directories in-place so we don't descend into them
        kept_dirs: list[str] = []
        for dname in sorted(dirs):
            dpath = root_path / dname
            if dpath.is_symlink():
                continue
            rel = (rel_root / dname).as_posix() if rel_root != Path(".") else dname
            if not path_filter.should_sync(rel, is_dir=True):
                continue
            kept_dirs.append(dname)
            st = dpath.stat()
            items[rel] = LocalItem(
                rel_path=rel,
                item_type="folder",
                abs_path=dpath,
                size=0,
                mtime=st.st_mtime,
            )
        dirs[:] = kept_dirs

        for fname in sorted(files):
            fpath = root_path / fname
            if fpath.is_symlink() or not fpath.is_file():
                continue
            rel = (rel_root / fname).as_posix() if rel_root != Path(".") else fname
            if not path_filter.should_sync(rel, is_dir=False):
                continue
            st = fpath.stat()
            items[rel] = LocalItem(
                rel_path=rel,
                item_type="file",
                abs_path=fpath,
                size=st.st_size,
                mtime=st.st_mtime,
            )

    return items


def move_to_local_trash(path: Path, local_dir: Path) -> Path:
    """Move a local file or directory to FreeDesktop Trash (or local fallback trash)."""
    xdg_data = Path(os.environ.get("XDG_DATA_HOME") or (Path.home() / ".local" / "share"))
    trash_files = xdg_data / "Trash" / "files"
    trash_info = xdg_data / "Trash" / "info"

    try:
        trash_files.mkdir(parents=True, exist_ok=True)
        trash_info.mkdir(parents=True, exist_ok=True)

        base_name = path.name
        candidate = base_name
        counter = 1
        while (trash_files / candidate).exists() or (
            trash_info / f"{candidate}.trashinfo"
        ).exists():
            stem = path.stem if path.is_file() else base_name
            suffix = path.suffix if path.is_file() else ""
            candidate = f"{stem}.{counter}{suffix}"
            counter += 1

        dest = trash_files / candidate
        info_path = trash_info / f"{candidate}.trashinfo"
        deletion_date = datetime.now().strftime("%Y-%m-%dT%H:%M:%S")
        encoded_path = quote(str(path.resolve()), safe="/")
        info_content = f"[Trash Info]\nPath={encoded_path}\nDeletionDate={deletion_date}\n"
        info_path.write_text(info_content, encoding="utf-8")
        shutil.move(str(path), str(dest))
        return dest
    except OSError as exc:
        LOGGER.warning(
            "FreeDesktop trash failed for %s (%s); falling back to .icloud-sync-trash", path, exc
        )
        fallback_dir = (
            local_dir / ".icloud-sync-trash" / datetime.now(UTC).strftime("%Y%m%d-%H%M%S")
        )
        fallback_dir.mkdir(parents=True, exist_ok=True)
        dest = fallback_dir / path.name
        shutil.move(str(path), str(dest))
        return dest


def make_conflict_path(local_path: Path) -> Path:
    """Generate a unique non-colliding conflict copy path beside local_path."""
    host = socket.gethostname().split(".")[0] or "linux"
    stamp = datetime.now(UTC).strftime("%Y%m%d-%H%M%S")
    if local_path.is_dir():
        base = f"{local_path.name}.conflict-{host}-{stamp}"
        candidate = local_path.parent / base
        idx = 1
        while candidate.exists():
            candidate = local_path.parent / f"{base}-{idx}"
            idx += 1
        return candidate

    stem = local_path.stem
    suffix = local_path.suffix
    base = f"{stem}.conflict-{host}-{stamp}"
    candidate = local_path.parent / f"{base}{suffix}"
    idx = 1
    while candidate.exists():
        candidate = local_path.parent / f"{base}-{idx}{suffix}"
        idx += 1
    return candidate


@contextmanager
def acquire_sync_lock(lock_path: Path | None = None, *, blocking: bool = False) -> Iterator[None]:
    """Acquire an exclusive process lock so daemon and CLI syncs never overlap."""
    path = lock_path or get_lock_path()
    ensure_private_dir(path.parent)
    lock_file = path.open("a+", encoding="utf-8")
    flags = fcntl.LOCK_EX if blocking else (fcntl.LOCK_EX | fcntl.LOCK_NB)
    try:
        fcntl.flock(lock_file.fileno(), flags)
    except BlockingIOError as exc:
        lock_file.close()
        raise SyncLockedError("Another icloud-sync operation is already running.") from exc

    try:
        lock_file.seek(0)
        lock_file.truncate()
        lock_file.write(f"{os.getpid()}\n")
        lock_file.flush()
        yield
    finally:
        try:
            fcntl.flock(lock_file.fileno(), fcntl.LOCK_UN)
        finally:
            lock_file.close()


@dataclass(slots=True)
class _TransferOutcome:
    """Result of executing a single transfer action on a worker thread (before SQLite commit)."""

    record: SyncRecord | None = None
    uploaded: str | None = None
    downloaded: str | None = None
    conflict: tuple[str, str] | None = None
    skipped: tuple[str, str] | None = None


_PARALLEL_KINDS = frozenset(
    {
        ActionKind.DOWNLOAD,
        ActionKind.UPLOAD,
        ActionKind.CONFLICT_KEEP_BOTH,
        ActionKind.RECORD_ONLY,
    }
)


class SyncEngine:
    """Executes two-way sync cycles between a local directory and a RemoteDriveBackend."""

    def __init__(
        self,
        config: SyncConfig,
        state: StateStore,
        remote: RemoteDriveBackend,
    ) -> None:
        self.config = config
        self.state = state
        self.remote = remote

    def run_sync(
        self,
        *,
        dry_run: bool = False,
        full_scan: bool = False,
        progress: SyncProgress | None = None,
    ) -> SyncResult:
        """Perform one complete 3-way sync pass."""
        started_at = time.time()
        local_dir = self.config.local_dir
        if not dry_run:
            local_dir.mkdir(parents=True, exist_ok=True)

        path_filter = PathFilter.from_local_dir(
            local_dir,
            ignore_patterns=self.config.ignore_patterns,
            include_folders=self.config.include_folders,
        )

        baseline = self.state.get_all()
        folder_cache = {} if full_scan else self.state.get_folder_cache()

        if progress and progress.on_phase:
            progress.on_phase("scan_local")
        local_items = scan_local_tree(local_dir, path_filter)

        # Use streaming smallest-first per-subtree sync when supported by the backend
        if hasattr(self.remote, "list_root_entries") and hasattr(self.remote, "list_subtree"):
            return self._run_streaming_sync(
                started_at=started_at,
                local_dir=local_dir,
                path_filter=path_filter,
                baseline=baseline,
                local_items=local_items,
                folder_cache=folder_cache,
                dry_run=dry_run,
                full_scan=full_scan,
                progress=progress,
            )

        if progress and progress.on_phase:
            progress.on_phase("scan_remote")
        remote_items = self.remote.list_tree(
            path_filter,
            on_progress=progress.on_scan_remote if progress else None,
            folder_cache=folder_cache if folder_cache else None,
            cached_baseline=baseline if folder_cache else None,
        )

        if progress and progress.on_phase:
            progress.on_phase("plan")
        actions = plan_sync(
            baseline,
            local_items,
            remote_items,
            conflict_policy=self.config.conflict_policy,
            delete_policy=self.config.delete_policy,
            hash_fn=lambda item: compute_sha256(item.abs_path),
        )
        if progress and progress.on_plan_ready:
            progress.on_plan_ready(len(local_items), len(remote_items), actions)

        result = SyncResult(dry_run=dry_run, actions_planned=actions)
        if dry_run:
            return result

        self._execute_plan(actions, local_dir, result, progress=progress)

        # Update folder fingerprint cache for fast subsequent scans
        self._update_folder_cache(remote_items, result, full_scan=(full_scan or not folder_cache))
        self._record_run_summary(started_at, result)
        return result

    def _run_streaming_sync(
        self,
        *,
        started_at: float,
        local_dir: Path,
        path_filter: PathFilter,
        baseline: dict[str, SyncRecord],
        local_items: dict[str, LocalItem],
        folder_cache: dict[str, FolderFingerprint],
        dry_run: bool,
        full_scan: bool,
        progress: SyncProgress | None,
    ) -> SyncResult:
        """Sync smallest folders first, executing & checkpointing each subtree immediately."""
        if progress and progress.on_phase:
            progress.on_phase("scan_remote")

        remote: object = self.remote
        root_remote: dict[str, RemoteItem] = remote.list_root_entries(path_filter)  # type: ignore[attr-defined]
        result = SyncResult(dry_run=dry_run)
        all_remote_folders: set[str] = set()
        expanded_parents: dict[str, RemoteItem] = {}

        # 1. Sync root-level files immediately
        root_files_base = {
            k: v for k, v in baseline.items() if "/" not in k and v.item_type == "file"
        }
        root_files_local = {
            k: v for k, v in local_items.items() if "/" not in k and v.item_type == "file"
        }
        root_files_remote = {
            k: v for k, v in root_remote.items() if "/" not in k and v.item_type == "file"
        }
        if root_files_base or root_files_local or root_files_remote:
            root_actions = plan_sync(
                root_files_base,
                root_files_local,
                root_files_remote,
                conflict_policy=self.config.conflict_policy,
                delete_policy=self.config.delete_policy,
                hash_fn=lambda item: compute_sha256(item.abs_path),
            )
            result.actions_planned.extend(root_actions)
            if not dry_run and root_actions:
                self._execute_plan(root_actions, local_dir, result, progress=progress)

        # 2. Collect top-level folders, expanding huge folders (>= 500 files) by 1 level
        top_folders: set[str] = set()
        for k, rec in baseline.items():
            if "/" not in k and rec.item_type == "folder":
                top_folders.add(k)
        for k, loc in local_items.items():
            if "/" not in k and loc.item_type == "folder":
                top_folders.add(k)
        for k, rem in root_remote.items():
            if "/" not in k and rem.item_type == "folder":
                top_folders.add(k)
                all_remote_folders.add(k)

        # Units: (rel_path, estimated_files, estimated_bytes, remote_item_or_none)
        units: list[tuple[str, int, int, RemoteItem | None]] = []

        for folder_name in sorted(top_folders):
            rem = root_remote.get(folder_name)
            est_files = rem.file_count if (rem and rem.file_count is not None) else 0
            cached_fp = folder_cache.get(folder_name)
            is_unchanged_cached = bool(
                rem
                and cached_fp
                and rem.drivewsid == cached_fp.drivewsid
                and rem.etag is not None
                and rem.etag == cached_fp.etag
                and rem.direct_children_count is not None
                and rem.direct_children_count == cached_fp.direct_children_count
                and rem.file_count is not None
                and rem.file_count == cached_fp.file_count
                and rem.asset_quota is not None
                and rem.asset_quota == cached_fp.asset_quota
            )

            can_expand = (
                rem is not None
                and est_files >= EXPAND_SUBTREE_THRESHOLD
                and not is_unchanged_cached
                and hasattr(remote, "list_direct_children")
            )
            if can_expand and rem is not None:
                # Ensure parent folder itself exists locally/baseline before child subtrees run
                expanded_parents[folder_name] = rem
                parent_actions = plan_sync(
                    {folder_name: baseline[folder_name]} if folder_name in baseline else {},
                    {folder_name: local_items[folder_name]} if folder_name in local_items else {},
                    {folder_name: rem},
                    conflict_policy=self.config.conflict_policy,
                    delete_policy=self.config.delete_policy,
                )
                result.actions_planned.extend(parent_actions)
                if not dry_run and parent_actions:
                    self._execute_plan(parent_actions, local_dir, result, progress=progress)

                direct_children: dict[str, RemoteItem] = remote.list_direct_children(  # type: ignore[attr-defined]
                    folder_name, path_filter
                )

                # Sync direct files inside the expanded parent folder right away
                prefix = f"{folder_name}/"
                dir_files_base = {
                    k: v
                    for k, v in baseline.items()
                    if k.startswith(prefix)
                    and "/" not in k[len(prefix) :]
                    and v.item_type == "file"
                }
                dir_files_local = {
                    k: v
                    for k, v in local_items.items()
                    if k.startswith(prefix)
                    and "/" not in k[len(prefix) :]
                    and v.item_type == "file"
                }
                dir_files_remote = {
                    k: v for k, v in direct_children.items() if v.item_type == "file"
                }
                if dir_files_base or dir_files_local or dir_files_remote:
                    df_actions = plan_sync(
                        dir_files_base,
                        dir_files_local,
                        dir_files_remote,
                        conflict_policy=self.config.conflict_policy,
                        delete_policy=self.config.delete_policy,
                        hash_fn=lambda item: compute_sha256(item.abs_path),
                    )
                    result.actions_planned.extend(df_actions)
                    if not dry_run and df_actions:
                        self._execute_plan(df_actions, local_dir, result, progress=progress)

                # Collect direct child folders as independent smallest-first units
                child_folders: set[str] = {
                    k for k, v in direct_children.items() if v.item_type == "folder"
                }
                for k, rec in baseline.items():
                    if (
                        k.startswith(prefix)
                        and "/" not in k[len(prefix) :]
                        and rec.item_type == "folder"
                    ):
                        child_folders.add(k)
                for k, loc in local_items.items():
                    if (
                        k.startswith(prefix)
                        and "/" not in k[len(prefix) :]
                        and loc.item_type == "folder"
                    ):
                        child_folders.add(k)

                for child_rel in sorted(child_folders):
                    crem = direct_children.get(child_rel)
                    if crem is not None:
                        all_remote_folders.add(child_rel)
                    c_files = crem.file_count if (crem and crem.file_count is not None) else 0
                    c_bytes = (crem.asset_quota or 0) if crem else 0
                    units.append((child_rel, c_files, c_bytes, crem))
            else:
                est_bytes = (rem.asset_quota or 0) if rem else 0
                units.append((folder_name, est_files, est_bytes, rem))

        # Sort smallest-first so small folders sync & checkpoint within seconds
        units.sort(key=lambda u: (u[1], u[2], u[0].lower()))
        total_units = len(units)

        for unit_idx, (unit_rel, est_files, _est_bytes, unit_remote_root) in enumerate(
            units, start=1
        ):
            if progress and progress.on_subtree_start:
                progress.on_subtree_start(
                    unit_idx,
                    total_units,
                    unit_rel,
                    est_files
                    if (unit_remote_root and unit_remote_root.file_count is not None)
                    else None,
                )

            prefix = f"{unit_rel}/"
            sub_base = {k: v for k, v in baseline.items() if k == unit_rel or k.startswith(prefix)}
            sub_local = {
                k: v for k, v in local_items.items() if k == unit_rel or k.startswith(prefix)
            }
            if unit_remote_root is not None:
                sub_remote: dict[str, RemoteItem] = remote.list_subtree(  # type: ignore[attr-defined]
                    unit_rel,
                    path_filter,
                    on_progress=progress.on_scan_remote if progress else None,
                    on_status=progress.on_status if progress else None,
                    folder_cache=folder_cache if folder_cache else None,
                    cached_baseline=sub_base if folder_cache else None,
                )
            else:
                sub_remote = {}

            for k, item in sub_remote.items():
                if item.item_type == "folder":
                    all_remote_folders.add(k)

            sub_actions = plan_sync(
                sub_base,
                sub_local,
                sub_remote,
                conflict_policy=self.config.conflict_policy,
                delete_policy=self.config.delete_policy,
                hash_fn=lambda item: compute_sha256(item.abs_path),
            )
            result.actions_planned.extend(sub_actions)

            unit_result = SyncResult(dry_run=dry_run, actions_planned=sub_actions)
            if not dry_run:
                if sub_actions:
                    self._execute_plan(sub_actions, local_dir, unit_result, progress=progress)
                    self._merge_result(result, unit_result)
                # Checkpoint this subtree's folder fingerprints immediately
                self._checkpoint_subtree_cache(sub_remote, unit_result)

            if progress and progress.on_subtree_done:
                progress.on_subtree_done(unit_idx, total_units, unit_rel, unit_result)

        if dry_run:
            return result

        # Save expanded parent folder fingerprints (if clean) and prune stale cache entries
        if expanded_parents:
            self._checkpoint_subtree_cache(expanded_parents, result)
        self.state.prune_folder_cache(all_remote_folders)

        if (full_scan or not folder_cache) and not result.errors:
            self.state.record_full_scan_time()

        self._record_run_summary(started_at, result)
        return result

    @staticmethod
    def _merge_result(total: SyncResult, sub: SyncResult) -> None:
        total.uploaded.extend(sub.uploaded)
        total.downloaded.extend(sub.downloaded)
        total.mkdir_local.extend(sub.mkdir_local)
        total.mkdir_remote.extend(sub.mkdir_remote)
        total.deleted_local.extend(sub.deleted_local)
        total.deleted_remote.extend(sub.deleted_remote)
        total.conflicts.extend(sub.conflicts)
        total.skipped.extend(sub.skipped)
        total.errors.extend(sub.errors)

    def _execute_plan(
        self,
        actions: list[SyncAction],
        local_dir: Path,
        result: SyncResult,
        *,
        progress: SyncProgress | None = None,
    ) -> None:
        max_bytes = self.config.max_file_size_bytes
        total = len(actions)
        completed = 0

        phase_mkdirs = [
            a for a in actions if a.kind in (ActionKind.MKDIR_LOCAL, ActionKind.MKDIR_REMOTE)
        ]
        phase_transfers = [a for a in actions if a.kind in _PARALLEL_KINDS]
        phase_deletes = [
            a
            for a in actions
            if a.kind
            in (ActionKind.DELETE_LOCAL, ActionKind.DELETE_REMOTE, ActionKind.FORGET_BASELINE)
        ]

        # Phase 1: Create parent directories sequentially shallowest-first
        for action in phase_mkdirs:
            completed += 1
            if progress and progress.on_action_start:
                progress.on_action_start(completed, total, action)
            err_msg: str | None = None
            try:
                self._execute_action(action, local_dir, max_bytes, result)
            except Exception as exc:
                LOGGER.exception("Sync action %s failed for %s", action.kind, action.rel_path)
                err_msg = str(exc)
                result.errors.append((action.rel_path, err_msg))
            if progress and progress.on_action_done:
                progress.on_action_done(completed, total, action, err_msg)

        # Phase 2: Run file transfers in parallel (SQLite commits stay on main thread)
        transfer_workers = max(1, self.config.transfer_workers)
        if transfer_workers == 1 or len(phase_transfers) <= 1:
            for action in phase_transfers:
                completed += 1
                if progress and progress.on_action_start:
                    progress.on_action_start(completed, total, action)
                err_msg = None
                try:
                    outcome = self._run_transfer_io(action, local_dir, max_bytes)
                    self._commit_transfer_outcome(outcome, result)
                except Exception as exc:
                    LOGGER.exception("Sync action %s failed for %s", action.kind, action.rel_path)
                    err_msg = str(exc)
                    result.errors.append((action.rel_path, err_msg))
                if progress and progress.on_action_done:
                    progress.on_action_done(completed, total, action, err_msg)
        else:
            max_queued = transfer_workers * 4
            pending_iter = iter(phase_transfers)
            in_flight: dict[Future[_TransferOutcome], SyncAction] = {}
            started_idx = completed

            with ThreadPoolExecutor(max_workers=transfer_workers) as pool:
                while True:
                    while len(in_flight) < max_queued:
                        nxt = next(pending_iter, None)
                        if nxt is None:
                            break
                        started_idx += 1
                        if progress and progress.on_action_start:
                            progress.on_action_start(started_idx, total, nxt)
                        fut = pool.submit(self._run_transfer_io, nxt, local_dir, max_bytes)
                        in_flight[fut] = nxt

                    if not in_flight:
                        break

                    done, _ = wait(in_flight, return_when=FIRST_COMPLETED)
                    for fut in done:
                        action = in_flight.pop(fut)
                        completed += 1
                        err_msg = None
                        try:
                            outcome = fut.result()
                            self._commit_transfer_outcome(outcome, result)
                        except Exception as exc:
                            LOGGER.exception(
                                "Sync action %s failed for %s", action.kind, action.rel_path
                            )
                            err_msg = str(exc)
                            result.errors.append((action.rel_path, err_msg))
                        if progress and progress.on_action_done:
                            progress.on_action_done(completed, total, action, err_msg)

        # Phase 3: Execute deletions sequentially deepest-first
        for action in phase_deletes:
            completed += 1
            if progress and progress.on_action_start:
                progress.on_action_start(completed, total, action)
            err_msg = None
            try:
                self._execute_action(action, local_dir, max_bytes, result)
            except Exception as exc:
                LOGGER.exception("Sync action %s failed for %s", action.kind, action.rel_path)
                err_msg = str(exc)
                result.errors.append((action.rel_path, err_msg))
            if progress and progress.on_action_done:
                progress.on_action_done(completed, total, action, err_msg)

    def _record_run_summary(self, started_at: float, result: SyncResult) -> None:
        status = "ok" if not result.errors else "error"
        error_msg = "; ".join(f"{p}: {m}" for p, m in result.errors[:5])
        self.state.record_run(
            SyncRunInfo(
                started_at=started_at,
                finished_at=time.time(),
                status=status,
                uploaded=len(result.uploaded),
                downloaded=len(result.downloaded),
                deleted_local=len(result.deleted_local),
                deleted_remote=len(result.deleted_remote),
                conflicts=len(result.conflicts),
                errors=len(result.errors),
                message=error_msg,
            )
        )

    def _checkpoint_subtree_cache(
        self,
        remote_items: dict[str, RemoteItem],
        result: SyncResult,
    ) -> None:
        """Persist fresh folder fingerprints for a completed subtree and invalidate mutated ones."""
        fingerprints: list[FolderFingerprint] = []
        now = time.time()

        for rel_path, item in remote_items.items():
            if item.item_type != "folder":
                continue
            if (
                item.etag is not None
                and item.direct_children_count is not None
                and item.file_count is not None
                and item.asset_quota is not None
            ):
                fingerprints.append(
                    FolderFingerprint(
                        rel_path=rel_path,
                        drivewsid=item.drivewsid,
                        etag=item.etag,
                        direct_children_count=item.direct_children_count,
                        file_count=item.file_count,
                        asset_quota=item.asset_quota,
                        cached_at=now,
                    )
                )

        if fingerprints:
            self.state.save_folder_cache(fingerprints)

        dirty_paths: set[str] = set()
        for rel in (
            *result.uploaded,
            *result.mkdir_remote,
            *result.deleted_remote,
            *(p for p, _ in result.errors),
            *(p for p, _ in result.skipped),
        ):
            dirty_paths.add(rel)
        if dirty_paths:
            self.state.invalidate_folder_cache(dirty_paths)

    def _update_folder_cache(
        self,
        remote_items: dict[str, RemoteItem],
        result: SyncResult,
        *,
        full_scan: bool,
    ) -> None:
        """Persist fresh folder fingerprints and invalidate any folders mutated remotely."""
        valid_folders = {
            rel_path for rel_path, item in remote_items.items() if item.item_type == "folder"
        }
        self._checkpoint_subtree_cache(remote_items, result)
        self.state.prune_folder_cache(valid_folders)

        if full_scan and not result.errors:
            self.state.record_full_scan_time()

    def _run_transfer_io(
        self,
        action: SyncAction,
        local_dir: Path,
        max_bytes: int | None,
    ) -> _TransferOutcome:
        """Execute a file transfer or metadata-only action without touching SQLite."""
        rel_path = action.rel_path
        local_path = local_dir / PurePosixPath(rel_path)

        if action.kind == ActionKind.DOWNLOAD:
            assert action.remote_item is not None
            if max_bytes is not None and action.remote_item.size > max_bytes:
                return _TransferOutcome(
                    skipped=(
                        rel_path,
                        f"remote size {action.remote_item.size} exceeds max_file_size_mb",
                    )
                )
            local_path.parent.mkdir(parents=True, exist_ok=True)
            self.remote.download_file(action.remote_item, local_path)
            if action.remote_item.mtime > 0:
                os.utime(local_path, (action.remote_item.mtime, action.remote_item.mtime))
            st = local_path.stat()
            return _TransferOutcome(
                record=self._build_record(
                    rel_path=rel_path,
                    item_type="file",
                    remote=action.remote_item,
                    local_stat=st,
                    sha256=compute_sha256(local_path),
                ),
                downloaded=rel_path,
            )

        if action.kind == ActionKind.UPLOAD:
            assert action.local_item is not None
            if max_bytes is not None and action.local_item.size > max_bytes:
                return _TransferOutcome(
                    skipped=(
                        rel_path,
                        f"local size {action.local_item.size} exceeds max_file_size_mb",
                    )
                )
            remote_item = self.remote.upload_file(rel_path, local_path, action.remote_item)
            st = local_path.stat()
            return _TransferOutcome(
                record=self._build_record(
                    rel_path=rel_path,
                    item_type="file",
                    remote=remote_item,
                    local_stat=st,
                    sha256=compute_sha256(local_path),
                ),
                uploaded=rel_path,
            )

        if action.kind == ActionKind.CONFLICT_KEEP_BOTH:
            assert action.remote_item is not None
            if local_path.exists():
                conflict_path = make_conflict_path(local_path)
                shutil.move(str(local_path), str(conflict_path))
                conflict_rel = conflict_path.relative_to(local_dir).as_posix()
            else:
                conflict_rel = ""

            if action.remote_item.item_type == "folder":
                local_path.mkdir(parents=True, exist_ok=True)
                st = local_path.stat()
                rec = self._build_record(
                    rel_path=rel_path,
                    item_type="folder",
                    remote=action.remote_item,
                    local_stat=st,
                )
            else:
                local_path.parent.mkdir(parents=True, exist_ok=True)
                self.remote.download_file(action.remote_item, local_path)
                if action.remote_item.mtime > 0:
                    os.utime(local_path, (action.remote_item.mtime, action.remote_item.mtime))
                st = local_path.stat()
                rec = self._build_record(
                    rel_path=rel_path,
                    item_type="file",
                    remote=action.remote_item,
                    local_stat=st,
                    sha256=compute_sha256(local_path),
                )
            return _TransferOutcome(record=rec, conflict=(rel_path, conflict_rel))

        if action.kind == ActionKind.RECORD_ONLY:
            assert action.remote_item is not None
            st = local_path.stat() if local_path.exists() else None
            sha = (
                compute_sha256(local_path)
                if (action.item_type == "file" and local_path.is_file())
                else None
            )
            return _TransferOutcome(
                record=self._build_record(
                    rel_path=rel_path,
                    item_type=action.item_type,
                    remote=action.remote_item,
                    local_stat=st,
                    sha256=sha,
                )
            )

        raise ValueError(f"Unsupported transfer action: {action.kind}")

    def _commit_transfer_outcome(self, outcome: _TransferOutcome, result: SyncResult) -> None:
        if outcome.record is not None:
            self.state.upsert(outcome.record)
        if outcome.uploaded is not None:
            result.uploaded.append(outcome.uploaded)
        if outcome.downloaded is not None:
            result.downloaded.append(outcome.downloaded)
        if outcome.conflict is not None:
            result.conflicts.append(outcome.conflict)
        if outcome.skipped is not None:
            result.skipped.append(outcome.skipped)

    @staticmethod
    def _build_record(
        *,
        rel_path: str,
        item_type: str,
        remote: RemoteItem,
        local_stat: os.stat_result | None,
        sha256: str | None = None,
    ) -> SyncRecord:
        return SyncRecord(
            rel_path=rel_path,
            item_type=item_type,  # type: ignore[arg-type]
            remote_id=remote.remote_id,
            remote_drivewsid=remote.drivewsid,
            remote_etag=remote.etag,
            remote_mtime=remote.mtime,
            remote_size=remote.size,
            local_mtime=local_stat.st_mtime if local_stat else None,
            local_size=local_stat.st_size if (local_stat and item_type == "file") else 0,
            local_sha256=sha256,
            last_synced_at=time.time(),
        )

    def _execute_action(
        self,
        action: SyncAction,
        local_dir: Path,
        max_bytes: int | None,
        result: SyncResult,
    ) -> None:
        rel_path = action.rel_path
        local_path = local_dir / PurePosixPath(rel_path)

        if action.kind == ActionKind.MKDIR_LOCAL:
            assert action.remote_item is not None
            local_path.mkdir(parents=True, exist_ok=True)
            st = local_path.stat()
            self._save_record(
                rel_path=rel_path,
                item_type="folder",
                remote=action.remote_item,
                local_path=local_path,
                local_stat=st,
            )
            result.mkdir_local.append(rel_path)
            return

        if action.kind == ActionKind.MKDIR_REMOTE:
            remote_item = self.remote.mkdir(rel_path)
            st = local_path.stat() if local_path.exists() else None
            self._save_record(
                rel_path=rel_path,
                item_type="folder",
                remote=remote_item,
                local_path=local_path,
                local_stat=st,
            )
            result.mkdir_remote.append(rel_path)
            return

        if action.kind == ActionKind.DOWNLOAD:
            assert action.remote_item is not None
            if max_bytes is not None and action.remote_item.size > max_bytes:
                result.skipped.append(
                    (rel_path, f"remote size {action.remote_item.size} exceeds max_file_size_mb")
                )
                return
            local_path.parent.mkdir(parents=True, exist_ok=True)
            self.remote.download_file(action.remote_item, local_path)
            if action.remote_item.mtime > 0:
                os.utime(local_path, (action.remote_item.mtime, action.remote_item.mtime))
            st = local_path.stat()
            self._save_record(
                rel_path=rel_path,
                item_type="file",
                remote=action.remote_item,
                local_path=local_path,
                local_stat=st,
                sha256=compute_sha256(local_path),
            )
            result.downloaded.append(rel_path)
            return

        if action.kind == ActionKind.UPLOAD:
            assert action.local_item is not None
            if max_bytes is not None and action.local_item.size > max_bytes:
                result.skipped.append(
                    (rel_path, f"local size {action.local_item.size} exceeds max_file_size_mb")
                )
                return
            remote_item = self.remote.upload_file(rel_path, local_path, action.remote_item)
            st = local_path.stat()
            self._save_record(
                rel_path=rel_path,
                item_type="file",
                remote=remote_item,
                local_path=local_path,
                local_stat=st,
                sha256=compute_sha256(local_path),
            )
            result.uploaded.append(rel_path)
            return

        if action.kind == ActionKind.CONFLICT_KEEP_BOTH:
            assert action.remote_item is not None
            if local_path.exists():
                conflict_path = make_conflict_path(local_path)
                shutil.move(str(local_path), str(conflict_path))
                conflict_rel = conflict_path.relative_to(local_dir).as_posix()
            else:
                conflict_rel = ""

            if action.remote_item.item_type == "folder":
                local_path.mkdir(parents=True, exist_ok=True)
                st = local_path.stat()
                self._save_record(
                    rel_path=rel_path,
                    item_type="folder",
                    remote=action.remote_item,
                    local_path=local_path,
                    local_stat=st,
                )
            else:
                local_path.parent.mkdir(parents=True, exist_ok=True)
                self.remote.download_file(action.remote_item, local_path)
                if action.remote_item.mtime > 0:
                    os.utime(local_path, (action.remote_item.mtime, action.remote_item.mtime))
                st = local_path.stat()
                self._save_record(
                    rel_path=rel_path,
                    item_type="file",
                    remote=action.remote_item,
                    local_path=local_path,
                    local_stat=st,
                    sha256=compute_sha256(local_path),
                )
            result.conflicts.append((rel_path, conflict_rel))
            return

        if action.kind == ActionKind.DELETE_LOCAL:
            if local_path.exists():
                if local_path.is_dir():
                    # Only delete local directory if empty (children were handled deepest-first)
                    if any(local_path.iterdir()):
                        result.skipped.append(
                            (rel_path, "local directory not empty; skipping delete")
                        )
                        return
                    if self.config.delete_policy == "trash":
                        move_to_local_trash(local_path, local_dir)
                    else:
                        local_path.rmdir()
                else:
                    if self.config.delete_policy == "trash":
                        move_to_local_trash(local_path, local_dir)
                    else:
                        local_path.unlink()
            self.state.delete(rel_path)
            result.deleted_local.append(rel_path)
            return

        if action.kind == ActionKind.DELETE_REMOTE:
            assert action.remote_item is not None
            use_trash = self.config.delete_policy == "trash"
            self.remote.delete(action.remote_item, use_trash=use_trash)
            self.state.delete(rel_path)
            result.deleted_remote.append(rel_path)
            return

        if action.kind == ActionKind.RECORD_ONLY:
            assert action.remote_item is not None
            st = local_path.stat() if local_path.exists() else None
            sha = (
                compute_sha256(local_path)
                if (action.item_type == "file" and local_path.is_file())
                else None
            )
            self._save_record(
                rel_path=rel_path,
                item_type=action.item_type,
                remote=action.remote_item,
                local_path=local_path,
                local_stat=st,
                sha256=sha,
            )
            return

        if action.kind == ActionKind.FORGET_BASELINE:
            self.state.delete(rel_path)
            return

    def _save_record(
        self,
        *,
        rel_path: str,
        item_type: str,
        remote: RemoteItem,
        local_path: Path,
        local_stat: os.stat_result | None,
        sha256: str | None = None,
    ) -> None:
        self.state.upsert(
            SyncRecord(
                rel_path=rel_path,
                item_type=item_type,  # type: ignore[arg-type]
                remote_id=remote.remote_id,
                remote_drivewsid=remote.drivewsid,
                remote_etag=remote.etag,
                remote_mtime=remote.mtime,
                remote_size=remote.size,
                local_mtime=local_stat.st_mtime if local_stat else None,
                local_size=local_stat.st_size if (local_stat and item_type == "file") else 0,
                local_sha256=sha256,
                last_synced_at=time.time(),
            )
        )
