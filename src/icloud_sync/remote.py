"""iCloud Drive remote adapter built on pyicloud + 1Password CLI (`op`)."""

from __future__ import annotations

import logging
import os
import shutil
import subprocess
import threading
import time
import uuid
from collections import deque
from collections.abc import Callable
from concurrent.futures import FIRST_COMPLETED, Future, ThreadPoolExecutor, wait
from datetime import UTC
from pathlib import Path, PurePosixPath
from typing import Any

import requests
from pyicloud import PyiCloudService
from pyicloud.exceptions import (
    PyiCloud2FARequiredException,
    PyiCloud2SARequiredException,
    PyiCloudAPIResponseException,
    PyiCloudAuthRequiredException,
    PyiCloudConnectionException,
    PyiCloudFailedLoginException,
    PyiCloudNoStoredPasswordAvailableException,
    PyiCloudPasswordException,
    PyiCloudServiceUnavailable,
    TokenException,
)
from pyicloud.services.drive import DriveNode

from icloud_sync.config import SyncConfig, ensure_private_dir, get_session_dir
from icloud_sync.ignore import PathFilter
from icloud_sync.models import AuthRequiredError, ICloudSyncError, RateLimitError, RemoteItem
from icloud_sync.state import FolderFingerprint, SyncRecord

LOGGER = logging.getLogger(__name__)

DEFAULT_CONNECT_TIMEOUT = 15.0
DEFAULT_READ_TIMEOUT = 60.0
DEFAULT_BATCH_READ_TIMEOUT = 25.0
DEFAULT_BATCH_MAX_CHILDREN = 300

ScanProgressCallback = Callable[[int, int, str], None]
StatusCallback = Callable[[str], None]


def enforce_session_timeout(
    api: PyiCloudService,
    *,
    connect_timeout: float = DEFAULT_CONNECT_TIMEOUT,
    read_timeout: float = DEFAULT_READ_TIMEOUT,
) -> None:
    """Wrap pyicloud's session for default HTTP timeouts and thread-safe cookie saving."""
    session = getattr(api, "session", None)
    if session is None or getattr(session, "_icloud_sync_timeout_patched", False):
        return

    original_request = session.request

    def _request_with_timeout(*args: Any, **kwargs: Any) -> Any:
        if kwargs.get("timeout") is None:
            kwargs["timeout"] = (connect_timeout, read_timeout)
        return original_request(*args, **kwargs)

    session.request = _request_with_timeout  # type: ignore[method-assign]

    # Serialize session metadata updates & cookie jar saves across worker threads
    session_lock = threading.Lock()
    for method_name in ("_update_session_data", "_save_session_data"):
        orig = getattr(session, method_name, None)
        if callable(orig):

            def _make_locked(fn: Callable[..., Any]) -> Callable[..., Any]:
                def _locked(*args: Any, **kwargs: Any) -> Any:
                    with session_lock:
                        return fn(*args, **kwargs)

                return _locked

            setattr(session, method_name, _make_locked(orig))

    session._icloud_sync_timeout_patched = True  # type: ignore[attr-defined]


def is_1password_available() -> bool:
    """Return True if the 1Password CLI (`op`) is installed on PATH."""
    return shutil.which("op") is not None


def read_password_from_1password(password_ref: str) -> str:
    """Fetch the Apple ID password on-demand via `op read <op://...>`."""
    ref = password_ref.strip()
    if not ref.startswith("op://"):
        raise ICloudSyncError(
            "password_ref must be a 1Password secret reference starting with 'op://'."
        )
    op_bin = shutil.which("op")
    if not op_bin:
        raise ICloudSyncError(
            "1Password CLI ('op') not found on PATH. "
            "Install 1Password CLI or use --prompt-password."
        )
    try:
        proc = subprocess.run(
            [op_bin, "read", "--no-newline", ref],
            capture_output=True,
            text=True,
            timeout=60,
            check=False,
        )
    except subprocess.TimeoutExpired as exc:
        raise ICloudSyncError(
            "Timed out waiting for 1Password CLI ('op read') authorization."
        ) from exc

    if proc.returncode != 0:
        err = (proc.stderr or "").strip() or f"exit status {proc.returncode}"
        raise ICloudSyncError(f"1Password CLI failed to read {ref!r}: {err}")

    password = proc.stdout.rstrip("\r\n")
    if not password:
        raise ICloudSyncError(f"1Password secret at {ref!r} was empty.")
    return password


def clear_session_cache(session_dir: Path | None = None) -> None:
    """Remove cached pyicloud cookies and session tokens."""
    target = session_dir or get_session_dir()
    if target.exists():
        shutil.rmtree(target)


def has_cached_session(session_dir: Path | None = None) -> bool:
    """Return True if any cached pyicloud session files exist."""
    target = session_dir or get_session_dir()
    if not target.is_dir():
        return False
    return any(target.iterdir())


def _is_auth_error(exc: Exception) -> bool:
    if isinstance(
        exc,
        (
            PyiCloud2FARequiredException,
            PyiCloud2SARequiredException,
            PyiCloudAuthRequiredException,
            PyiCloudFailedLoginException,
            PyiCloudNoStoredPasswordAvailableException,
            PyiCloudPasswordException,
            TokenException,
        ),
    ):
        return True
    if isinstance(exc, PyiCloudAPIResponseException):
        code = getattr(exc, "code", None)
        if code in (401, 421, 450):
            return True
        msg = str(exc).lower()
        if "authentication" in msg or "missing apple_id" in msg or "token" in msg:
            return True
    return False


def _is_retryable_error(exc: Exception) -> bool:
    if isinstance(
        exc,
        (
            PyiCloudConnectionException,
            PyiCloudServiceUnavailable,
            requests.exceptions.Timeout,
            requests.exceptions.ConnectionError,
            requests.exceptions.ChunkedEncodingError,
            ConnectionError,
            TimeoutError,
        ),
    ):
        return True
    if isinstance(exc, PyiCloudAPIResponseException):
        code = getattr(exc, "code", None)
        if code in (429, 500, 502, 503, 504):
            return True
    return False


def _with_retry[T](fn: Callable[[], T], *, max_attempts: int = 4, base_delay: float = 2.0) -> T:
    """Execute an iCloud API call with exponential backoff on transient failures."""
    attempt = 0
    while True:
        attempt += 1
        try:
            return fn()
        except Exception as exc:
            if _is_auth_error(exc):
                raise AuthRequiredError(
                    f"iCloud authentication or 2FA re-verification required: {exc}"
                ) from exc
            if not _is_retryable_error(exc) or attempt >= max_attempts:
                if (
                    isinstance(exc, PyiCloudAPIResponseException)
                    and getattr(exc, "code", None) == 429
                ):
                    raise RateLimitError(f"iCloud rate-limited request: {exc}") from exc
                raise
            delay = base_delay * (2 ** (attempt - 1))
            LOGGER.warning(
                "Transient iCloud API error (%s); retrying in %.1fs (attempt %d/%d)",
                exc,
                delay,
                attempt,
                max_attempts,
            )
            time.sleep(delay)


def _node_mtime_ts(node: DriveNode) -> float:
    """Convert DriveNode.date_modified (naive UTC datetime) to Unix timestamp."""
    dt = node.date_modified or node.date_changed
    if dt is None:
        return 0.0
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=UTC)
    return dt.timestamp()


def _opt_int(val: Any) -> int | None:
    if val is None or isinstance(val, bool):
        return None
    try:
        return int(val)
    except (TypeError, ValueError):
        return None


def _node_to_remote_item(rel_path: str, node: DriveNode) -> RemoteItem:
    node_type = node.type
    is_folder = node_type in ("folder", "app_library")
    size_raw = node.data.get("size")
    size = (
        int(size_raw)
        if (not is_folder and size_raw is not None and not isinstance(size_raw, bool))
        else 0
    )
    return RemoteItem(
        rel_path=rel_path,
        item_type="folder" if is_folder else "file",
        remote_id=str(node.data.get("docwsid") or node.data.get("drivewsid") or ""),
        drivewsid=str(node.data.get("drivewsid") or ""),
        etag=node.data.get("etag"),
        size=size,
        mtime=_node_mtime_ts(node),
        zone=str(node.data.get("zone") or "com.apple.CloudDocs"),
        is_app_library=(node_type == "app_library"),
        direct_children_count=_opt_int(node.data.get("directChildrenCount")) if is_folder else None,
        file_count=_opt_int(node.data.get("fileCount")) if is_folder else None,
        asset_quota=_opt_int(node.data.get("assetQuota")) if is_folder else None,
    )


def _folder_fingerprint_matches(remote: RemoteItem, cached: FolderFingerprint) -> bool:
    """Return True only when all server-side subtree stats match the cached fingerprint."""
    return (
        remote.drivewsid == cached.drivewsid
        and remote.etag is not None
        and cached.etag is not None
        and remote.etag == cached.etag
        and remote.direct_children_count is not None
        and remote.direct_children_count == cached.direct_children_count
        and remote.file_count is not None
        and remote.file_count == cached.file_count
        and remote.asset_quota is not None
        and remote.asset_quota == cached.asset_quota
    )


def _build_baseline_children_index(
    baseline: dict[str, SyncRecord],
) -> dict[str, list[SyncRecord]]:
    by_parent: dict[str, list[SyncRecord]] = {}
    for rel_path, rec in baseline.items():
        parent = rel_path.rsplit("/", 1)[0] if "/" in rel_path else ""
        by_parent.setdefault(parent, []).append(rec)
    return by_parent


def create_pyicloud_service(
    apple_id: str,
    password: str | None = None,
    *,
    session_dir: Path | None = None,
    china_mainland: bool = False,
    pause_2fa: bool = True,
) -> PyiCloudService:
    """Instantiate a PyiCloudService using cached session cookies (password-free) or credentials.

    When ``password`` is ``None``, we pass ``authenticate=False`` so pyicloud never
    touches GNOME Keyring, then validate and reuse the cached trusted session token.
    If the session has expired, we raise ``AuthRequiredError`` cleanly.
    """
    cookie_dir = ensure_private_dir(session_dir or get_session_dir())

    if password is None:
        if not has_cached_session(cookie_dir):
            raise AuthRequiredError(
                "No cached iCloud session found. Run 'icloud-sync login' first."
            )
        try:
            api = PyiCloudService(
                apple_id=apple_id,
                password=None,
                cookie_directory=str(cookie_dir),
                china_mainland=china_mainland,
                authenticate=False,
                pause_2fa=True,
            )
            enforce_session_timeout(api)
            api.authenticate(pause_2fa=True)
            return api
        except Exception as exc:
            if _is_auth_error(exc):
                raise AuthRequiredError(
                    "Cached iCloud session expired or requires 2FA. Run 'icloud-sync reauth'."
                ) from exc
            raise ICloudSyncError(f"Failed to connect to iCloud: {exc}") from exc

    try:
        api = PyiCloudService(
            apple_id=apple_id,
            password=password,
            cookie_directory=str(cookie_dir),
            china_mainland=china_mainland,
            authenticate=False,
            pause_2fa=pause_2fa,
        )
        enforce_session_timeout(api)
        api.authenticate(pause_2fa=pause_2fa)
        return api
    except Exception as exc:
        if _is_auth_error(exc):
            raise AuthRequiredError(f"iCloud login failed or requires 2FA: {exc}") from exc
        raise ICloudSyncError(f"Failed to connect to iCloud: {exc}") from exc


class PyiCloudDriveAdapter:
    """RemoteDriveBackend implementation backed by pyicloud's DriveService."""

    def __init__(
        self,
        api: PyiCloudService,
        *,
        scan_workers: int = 4,
        scan_batch_size: int = 12,
        batch_max_children: int = DEFAULT_BATCH_MAX_CHILDREN,
    ) -> None:
        if api.requires_2fa or api.requires_2sa:
            raise AuthRequiredError(
                "iCloud session requires Two-Factor Authentication. Run 'icloud-sync reauth'."
            )
        enforce_session_timeout(api)
        self.api = api
        self.scan_workers = max(1, scan_workers)
        self.scan_batch_size = max(1, scan_batch_size)
        self.batch_max_children = max(1, batch_max_children)
        self._drive_service: Any | None = None
        self._node_cache: dict[str, DriveNode] = {}
        self._cache_lock = threading.Lock()
        self._upload_locks_guard = threading.Lock()
        self._upload_locks: dict[str, threading.Lock] = {}
        self.last_scan_skipped_folders: int = 0
        self.last_scan_empty_folders: int = 0

    @property
    def _drive(self) -> Any:
        """Cache api.drive once so pyicloud doesn't POST /requestWebAccessState on every access."""
        if self._drive_service is None:
            self._drive_service = self.api.drive
        return self._drive_service

    @classmethod
    def connect(
        cls,
        config: SyncConfig,
        *,
        session_dir: Path | None = None,
    ) -> PyiCloudDriveAdapter:
        """Connect non-interactively using only the cached trusted 2FA session."""
        if not config.apple_id:
            raise AuthRequiredError("apple_id is not configured. Run 'icloud-sync init' first.")
        api = create_pyicloud_service(
            config.apple_id,
            password=None,
            session_dir=session_dir,
            china_mainland=config.china_mainland,
            pause_2fa=True,
        )
        return cls(
            api,
            scan_workers=config.scan_workers,
            scan_batch_size=config.scan_batch_size,
        )

    def _get_root(self, *, refresh: bool = False) -> DriveNode:
        def _op() -> DriveNode:
            drive = self._drive
            if refresh:
                drive.refresh_root()
            return drive.root

        return _with_retry(_op)

    def list_dir(self, rel_path: str = "") -> list[RemoteItem]:
        """List direct children of a remote folder (used by 'icloud-sync ls')."""
        node = self._resolve_node(rel_path, refresh_root=True)
        if node is None:
            raise FileNotFoundError(f"Remote path not found: {rel_path or '/'}")
        if node.type == "file":
            return [_node_to_remote_item(rel_path.strip("/"), node)]

        children = _with_retry(lambda: node.get_children(force=True))
        prefix = rel_path.strip("/")
        items: list[RemoteItem] = []
        for child in children:
            if child.type == "trash":
                continue
            child_rel = f"{prefix}/{child.name}" if prefix else child.name
            items.append(_node_to_remote_item(child_rel, child))
        items.sort(key=lambda i: (i.item_type != "folder", i.rel_path.lower()))
        return items

    def list_root_entries(self, path_filter: PathFilter) -> dict[str, RemoteItem]:
        """Fetch only the direct top-level items in iCloud Drive (1 API call)."""
        with self._cache_lock:
            self._node_cache.clear()
        root = self._get_root(refresh=True)
        drive = self._drive
        raw_items = root.data.get("items")
        if not isinstance(raw_items, list):
            children = _with_retry(lambda: root.get_children(force=True))
            raw_items = [c.data for c in children]

        out: dict[str, RemoteItem] = {}
        for item_data in raw_items:
            child = DriveNode(drive, item_data)
            if child.type in ("trash", "unknown"):
                continue
            name = child.name
            if not name or "/" in name:
                continue
            is_folder = child.type in ("folder", "app_library")
            if not path_filter.should_sync(name, is_dir=is_folder):
                continue
            self._set_cached_node(name, child)
            out[name] = _node_to_remote_item(name, child)
        return out

    def list_direct_children(
        self,
        rel_path: str,
        path_filter: PathFilter,
    ) -> dict[str, RemoteItem]:
        """Fetch direct children of a single remote folder (1 API call)."""
        norm = rel_path.strip("/")
        node = self._get_cached_node(norm) or self._resolve_node(norm, refresh_root=False)
        if node is None:
            return {}
        children = _with_retry(lambda: node.get_children(force=True))
        out: dict[str, RemoteItem] = {}
        for child in children:
            if child.type in ("trash", "unknown"):
                continue
            name = child.name
            if not name or "/" in name:
                continue
            child_rel = f"{norm}/{name}" if norm else name
            is_folder = child.type in ("folder", "app_library")
            if not path_filter.should_sync(child_rel, is_dir=is_folder):
                continue
            self._set_cached_node(child_rel, child)
            out[child_rel] = _node_to_remote_item(child_rel, child)
        return out

    def list_subtree(
        self,
        root_rel_path: str,
        path_filter: PathFilter,
        *,
        on_progress: ScanProgressCallback | None = None,
        on_status: StatusCallback | None = None,
        folder_cache: dict[str, FolderFingerprint] | None = None,
        cached_baseline: dict[str, SyncRecord] | None = None,
    ) -> dict[str, RemoteItem]:
        """Scan a single remote folder subtree (including the root folder itself)."""
        norm = root_rel_path.strip("/")
        node = self._get_cached_node(norm) or self._resolve_node(norm, refresh_root=False)
        if node is None:
            return {}

        root_item = _node_to_remote_item(norm, node)
        items: dict[str, RemoteItem] = {norm: root_item}
        self._set_cached_node(norm, node)

        if root_item.item_type != "folder":
            return items
        if root_item.direct_children_count == 0:
            self.last_scan_empty_folders += 1
            return items

        use_fast_cache = bool(folder_cache and cached_baseline)
        baseline_children = (
            _build_baseline_children_index(cached_baseline)
            if use_fast_cache and cached_baseline is not None
            else {}
        )
        if (
            use_fast_cache
            and folder_cache is not None
            and norm in folder_cache
            and _folder_fingerprint_matches(root_item, folder_cache[norm])
        ):
            self.last_scan_skipped_folders += 1
            self._hydrate_cached_subtree(norm, baseline_children, path_filter, items)
            if on_progress is not None:
                on_progress(1, len(items), norm)
            return items

        return self._bfs_scan(
            initial_pending=[(norm, node)],
            items=items,
            path_filter=path_filter,
            on_progress=on_progress,
            on_status=on_status,
            folder_cache=folder_cache,
            baseline_children=baseline_children,
            use_fast_cache=use_fast_cache,
        )

    def list_tree(
        self,
        path_filter: PathFilter,
        *,
        on_progress: ScanProgressCallback | None = None,
        on_status: StatusCallback | None = None,
        folder_cache: dict[str, FolderFingerprint] | None = None,
        cached_baseline: dict[str, SyncRecord] | None = None,
    ) -> dict[str, RemoteItem]:
        """Traverse iCloud Drive using weight-aware batched BFS with empty & incremental skips."""
        with self._cache_lock:
            self._node_cache.clear()
        self.last_scan_skipped_folders = 0
        self.last_scan_empty_folders = 0

        root = self._get_root(refresh=True)
        items: dict[str, RemoteItem] = {}
        use_fast_cache = bool(folder_cache and cached_baseline)
        baseline_children = (
            _build_baseline_children_index(cached_baseline)
            if use_fast_cache and cached_baseline is not None
            else {}
        )

        initial_pending: list[tuple[str, DriveNode]] = []
        root_items = root.data.get("items")
        if isinstance(root_items, list):
            if on_progress is not None:
                on_progress(1, 0, "/")
            seen: set[str] = set()
            root_id = str(root.data.get("drivewsid") or "")
            if root_id:
                seen.add(root_id)
            self._ingest_raw_children(
                prefix="",
                raw_children=list(root_items),
                path_filter=path_filter,
                items=items,
                pending=initial_pending,
                seen_drivewsids=seen,
                folder_cache=folder_cache,
                baseline_children=baseline_children,
                use_fast_cache=use_fast_cache,
            )
            if not initial_pending:
                if on_progress is not None:
                    on_progress(1, len(items), "/")
                return items
            return self._bfs_scan(
                initial_pending=initial_pending,
                items=items,
                path_filter=path_filter,
                on_progress=on_progress,
                on_status=on_status,
                folder_cache=folder_cache,
                baseline_children=baseline_children,
                use_fast_cache=use_fast_cache,
                initial_folders_scanned=1,
                seen_drivewsids=seen,
            )

        return self._bfs_scan(
            initial_pending=[("", root)],
            items=items,
            path_filter=path_filter,
            on_progress=on_progress,
            on_status=on_status,
            folder_cache=folder_cache,
            baseline_children=baseline_children,
            use_fast_cache=use_fast_cache,
        )

    def _hydrate_cached_subtree(
        self,
        folder_rel: str,
        baseline_children: dict[str, list[SyncRecord]],
        path_filter: PathFilter,
        items: dict[str, RemoteItem],
    ) -> None:
        queue = deque([folder_rel])
        while queue:
            parent_rel = queue.popleft()
            for rec in baseline_children.get(parent_rel, ()):
                is_dir = rec.item_type == "folder"
                if not path_filter.should_sync(rec.rel_path, is_dir=is_dir):
                    continue
                items[rec.rel_path] = RemoteItem(
                    rel_path=rec.rel_path,
                    item_type=rec.item_type,
                    remote_id=rec.remote_id or "",
                    drivewsid=rec.remote_drivewsid or "",
                    etag=rec.remote_etag,
                    size=rec.remote_size or 0,
                    mtime=rec.remote_mtime or 0.0,
                )
                if is_dir:
                    queue.append(rec.rel_path)

    def _ingest_raw_children(
        self,
        *,
        prefix: str,
        raw_children: list[dict[str, Any]],
        path_filter: PathFilter,
        items: dict[str, RemoteItem],
        pending: list[tuple[str, DriveNode]] | deque[tuple[str, DriveNode]],
        seen_drivewsids: set[str],
        folder_cache: dict[str, FolderFingerprint] | None,
        baseline_children: dict[str, list[SyncRecord]],
        use_fast_cache: bool,
    ) -> None:
        drive = self._drive
        for item_data in raw_children:
            child = DriveNode(drive, item_data)
            if child.type in ("trash", "unknown"):
                continue
            name = child.name
            if not name or "/" in name:
                LOGGER.warning("Skipping remote item with unsafe name: %r", name)
                continue

            rel_path = f"{prefix}/{name}" if prefix else name
            is_folder = child.type in ("folder", "app_library")
            if not path_filter.should_sync(rel_path, is_dir=is_folder):
                continue

            remote_item = _node_to_remote_item(rel_path, child)
            self._set_cached_node(rel_path, child)
            items[rel_path] = remote_item
            if is_folder:
                if remote_item.direct_children_count == 0:
                    self.last_scan_empty_folders += 1
                    continue
                if (
                    use_fast_cache
                    and folder_cache is not None
                    and rel_path in folder_cache
                    and _folder_fingerprint_matches(remote_item, folder_cache[rel_path])
                ):
                    self.last_scan_skipped_folders += 1
                    self._hydrate_cached_subtree(rel_path, baseline_children, path_filter, items)
                    continue
                child_id = str(child.data.get("drivewsid") or "")
                if child_id and child_id in seen_drivewsids:
                    continue
                if child_id:
                    seen_drivewsids.add(child_id)
                pending.append((rel_path, child))

    def _pop_weighted_batch(
        self, pending: deque[tuple[str, DriveNode]]
    ) -> list[tuple[str, DriveNode]]:
        """Pack folders up to scan_batch_size AND batch_max_children to avoid slow responses."""
        batch: list[tuple[str, DriveNode]] = []
        total_children = 0
        while pending and len(batch) < self.scan_batch_size:
            rel, node = pending[0]
            weight = _opt_int(node.data.get("directChildrenCount")) or 10
            if batch and (total_children + weight) > self.batch_max_children:
                break
            pending.popleft()
            batch.append((rel, node))
            total_children += weight
        return batch

    def _bfs_scan(
        self,
        *,
        initial_pending: list[tuple[str, DriveNode]],
        items: dict[str, RemoteItem],
        path_filter: PathFilter,
        on_progress: ScanProgressCallback | None,
        on_status: StatusCallback | None,
        folder_cache: dict[str, FolderFingerprint] | None,
        baseline_children: dict[str, list[SyncRecord]],
        use_fast_cache: bool,
        initial_folders_scanned: int = 0,
        seen_drivewsids: set[str] | None = None,
    ) -> dict[str, RemoteItem]:
        seen = seen_drivewsids if seen_drivewsids is not None else set()
        pending: deque[tuple[str, DriveNode]] = deque()
        for rel, node in initial_pending:
            wsid = str(node.data.get("drivewsid") or "")
            if wsid:
                seen.add(wsid)
            pending.append((rel, node))

        folders_scanned = initial_folders_scanned

        with ThreadPoolExecutor(max_workers=self.scan_workers) as pool:
            in_flight: dict[
                Future[list[tuple[str, DriveNode, dict[str, Any] | None]]],
                list[tuple[str, DriveNode]],
            ] = {}

            while pending or in_flight:
                while pending and len(in_flight) < self.scan_workers:
                    batch = self._pop_weighted_batch(pending)
                    future = pool.submit(self._fetch_folders_batch, batch, on_status)
                    in_flight[future] = batch

                done, _ = wait(in_flight, return_when=FIRST_COMPLETED)
                for fut in done:
                    in_flight.pop(fut)
                    results = fut.result()
                    last_path = "/"
                    for prefix, folder_node, node_data in results:
                        folders_scanned += 1
                        last_path = prefix or "/"
                        if not node_data or "items" not in node_data:
                            LOGGER.debug("Skipping unreadable remote folder %s", last_path)
                            continue
                        raw_items = node_data.get("items")
                        if not isinstance(raw_items, list):
                            continue
                        folder_node.data = {**folder_node.data, **node_data}
                        self._ingest_raw_children(
                            prefix=prefix,
                            raw_children=list(raw_items),
                            path_filter=path_filter,
                            items=items,
                            pending=pending,
                            seen_drivewsids=seen,
                            folder_cache=folder_cache,
                            baseline_children=baseline_children,
                            use_fast_cache=use_fast_cache,
                        )
                    if on_progress is not None:
                        on_progress(folders_scanned, len(items), last_path)

        return items

    def _fetch_folders_batch(
        self,
        batch: list[tuple[str, DriveNode]],
        on_status: StatusCallback | None = None,
    ) -> list[tuple[str, DriveNode, dict[str, Any] | None]]:
        """Fetch folder inventories in one call, splitting fast on slow or failed batches."""
        drive = self._drive
        payload: list[dict[str, Any]] = []
        for _, node in batch:
            entry: dict[str, Any] = {
                "drivewsid": node.data["drivewsid"],
                "partialData": False,
            }
            if node.data.get("shareID"):
                entry["shareID"] = node.data["shareID"]
            payload.append(entry)

        is_multi = len(batch) > 1
        req_timeout = (
            (DEFAULT_CONNECT_TIMEOUT, DEFAULT_BATCH_READ_TIMEOUT)
            if is_multi
            else (DEFAULT_CONNECT_TIMEOUT, DEFAULT_READ_TIMEOUT)
        )

        def _batch_op() -> list[dict[str, Any]]:
            response = drive.session.post(
                drive.service_root + "/retrieveItemDetailsInFolders",
                params=drive.params,
                json=payload,
                allow_redirects=False,
                timeout=req_timeout,
            )
            drive._raise_if_error(response)
            body = response.json()
            if not isinstance(body, list):
                raise ValueError("Unexpected non-list response from retrieveItemDetailsInFolders")
            return body

        try:
            # Fail fast on multi-folder batches (1 attempt -> split in half), retry single folders
            raw_results = _with_retry(_batch_op, max_attempts=1 if is_multi else 3)
        except AuthRequiredError:
            raise
        except Exception as exc:
            if not is_multi:
                LOGGER.warning("Failed to fetch folder %s: %s", batch[0][0], exc)
                return [(batch[0][0], batch[0][1], None)]
            mid = len(batch) // 2
            msg = f"Splitting slow/failed batch ({len(batch)} -> {mid}+{len(batch) - mid}): {exc}"
            LOGGER.warning(msg)
            if on_status is not None:
                on_status(msg)
            left = self._fetch_folders_batch(batch[:mid], on_status)
            right = self._fetch_folders_batch(batch[mid:], on_status)
            return left + right

        by_id: dict[str, dict[str, Any]] = {
            str(entry["drivewsid"]): entry
            for entry in raw_results
            if isinstance(entry, dict) and entry.get("drivewsid")
        }

        matched: list[tuple[str, DriveNode, dict[str, Any] | None]] = []
        for idx, (prefix, node) in enumerate(batch):
            wsid = str(node.data.get("drivewsid") or "")
            node_data = by_id.get(wsid)
            if node_data is None and idx < len(raw_results) and isinstance(raw_results[idx], dict):
                node_data = raw_results[idx]
            matched.append((prefix, node, node_data))
        return matched

    def _get_cached_node(self, rel_path: str) -> DriveNode | None:
        with self._cache_lock:
            return self._node_cache.get(rel_path)

    def _set_cached_node(self, rel_path: str, node: DriveNode) -> None:
        with self._cache_lock:
            self._node_cache[rel_path] = node

    def _get_parent_lock(self, parent_rel: str) -> threading.Lock:
        with self._upload_locks_guard:
            lock = self._upload_locks.get(parent_rel)
            if lock is None:
                lock = threading.Lock()
                self._upload_locks[parent_rel] = lock
            return lock

    def download_file(self, remote: RemoteItem, dest_path: Path) -> None:
        """Download a remote file atomically to dest_path."""
        node = self._get_cached_node(remote.rel_path) or self._resolve_node(remote.rel_path)
        if node is None:
            raise FileNotFoundError(f"Remote file not found: {remote.rel_path}")

        dest_path.parent.mkdir(parents=True, exist_ok=True)
        tmp_path = dest_path.parent / f".icloud-sync-tmp-{uuid.uuid4().hex}"

        def _op() -> None:
            response = node.open(stream=True)
            try:
                with tmp_path.open("wb") as out_f:
                    if hasattr(response, "iter_content"):
                        for chunk in response.iter_content(chunk_size=256 * 1024):
                            if chunk:
                                out_f.write(chunk)
                    elif hasattr(response, "raw") and response.raw is not None:
                        shutil.copyfileobj(response.raw, out_f)
                    out_f.flush()
            finally:
                if hasattr(response, "close"):
                    response.close()

        try:
            _with_retry(_op)
            os.replace(tmp_path, dest_path)
        except Exception:
            if tmp_path.exists():
                tmp_path.unlink(missing_ok=True)
            raise

    def mkdir(self, rel_path: str) -> RemoteItem:
        """Ensure remote folder rel_path exists (creating parents if needed)."""
        norm = rel_path.strip("/")
        parts = PurePosixPath(norm).parts
        current = self._get_root(refresh=False)
        built = ""

        for part in parts:
            built = f"{built}/{part}" if built else part
            cached = self._get_cached_node(built)
            if cached is not None and cached.type in ("folder", "app_library"):
                current = cached
                continue

            existing = self._find_child(current, part, force=False)
            if existing is None:
                _with_retry(lambda cur=current, p=part: cur.mkdir(p))
                existing = self._find_child(current, part, force=True)
            if existing is None:
                raise ICloudSyncError(f"Created remote folder {built!r} but could not resolve it.")
            self._set_cached_node(built, existing)
            current = existing

        return _node_to_remote_item(norm, current)

    def upload_file(
        self,
        rel_path: str,
        local_path: Path,
        existing: RemoteItem | None,
    ) -> RemoteItem:
        """Upload local_path to rel_path, replacing any existing remote file cleanly."""
        norm = rel_path.strip("/")
        parent_rel = PurePosixPath(norm).parent.as_posix()
        filename = PurePosixPath(norm).name
        parent_key = "" if parent_rel in ("", ".") else parent_rel

        with self._get_parent_lock(parent_key):
            if not parent_key:
                parent_node = self._get_root(refresh=False)
            else:
                parent_node = self._get_cached_node(parent_key)
                if parent_node is None:
                    self.mkdir(parent_key)
                    parent_node = self._get_cached_node(parent_key)
                if parent_node is None:
                    raise ICloudSyncError(f"Could not resolve remote parent folder {parent_key!r}")

            # If replacing an existing remote file, move the old version to iCloud Trash first
            # so pyicloud's add_file (allow_conflict=True) avoids duplicate "name 2.ext" files.
            old_node: DriveNode | None = None
            if existing is not None:
                old_node = self._get_cached_node(norm) or self._find_child(
                    parent_node, filename, force=True
                )
            else:
                old_node = self._find_child(parent_node, filename, force=False)

            trashed_info: tuple[str, str] | None = None
            if old_node is not None and old_node.type == "file":
                resp: Any = _with_retry(lambda n=old_node: n.move_to_trash())
                trashed_id = str(old_node.data.get("drivewsid") or "")
                trashed_etag = str(old_node.data.get("etag") or "")
                if isinstance(resp, dict):
                    items = resp.get("items") or []
                    if items and isinstance(items[0], dict):
                        trashed_id = str(items[0].get("drivewsid") or trashed_id)
                        trashed_etag = str(items[0].get("etag") or trashed_etag)
                if trashed_id and trashed_etag:
                    trashed_info = (trashed_id, trashed_etag)

            st = local_path.stat()

            def _upload_op() -> None:
                with local_path.open("rb") as f:
                    parent_node.upload(f, mtime=st.st_mtime, ctime=st.st_ctime)

            try:
                _with_retry(_upload_op)
            except Exception:
                # Attempt best-effort recovery of the previous remote version on upload failure
                if trashed_info is not None:
                    try:
                        self._drive.recover_items_from_trash(trashed_info[0], trashed_info[1])
                    except Exception:
                        LOGGER.warning(
                            "Failed to recover previous remote version of %s from iCloud Trash",
                            norm,
                        )
                raise

            # Refresh parent to retrieve fresh docwsid/etag/mtime metadata
            uploaded_node = self._find_child(parent_node, filename, force=True)
            if uploaded_node is None:
                # Small hydration retry if iCloud metadata lags briefly behind upload commit
                time.sleep(1.5)
                uploaded_node = self._find_child(parent_node, filename, force=True)

            if uploaded_node is None:
                return RemoteItem(
                    rel_path=norm,
                    item_type="file",
                    remote_id=existing.remote_id if existing else "",
                    drivewsid=existing.drivewsid if existing else "",
                    etag=None,
                    size=st.st_size,
                    mtime=st.st_mtime,
                    zone=str(parent_node.data.get("zone") or "com.apple.CloudDocs"),
                )

            self._set_cached_node(norm, uploaded_node)
            return _node_to_remote_item(norm, uploaded_node)

    def delete(self, remote: RemoteItem, *, use_trash: bool = True) -> None:
        """Delete or move a remote item to iCloud Trash."""
        node = self._get_cached_node(remote.rel_path) or self._resolve_node(remote.rel_path)
        if node is None:
            LOGGER.info("Remote item %s already absent; nothing to delete", remote.rel_path)
            return

        if use_trash:
            _with_retry(lambda: node.move_to_trash())
        else:
            _with_retry(lambda: node.delete())
        with self._cache_lock:
            self._node_cache.pop(remote.rel_path, None)

    def _find_child(self, parent: DriveNode, name: str, *, force: bool) -> DriveNode | None:
        try:
            children = _with_retry(lambda: parent.get_children(force=force))
        except KeyError:
            return None
        for child in children:
            if child.name == name:
                return child
        return None

    def _resolve_node(self, rel_path: str, *, refresh_root: bool = False) -> DriveNode | None:
        norm = rel_path.strip("/")
        if not norm:
            return self._get_root(refresh=refresh_root)
        current = self._get_root(refresh=refresh_root)
        for part in PurePosixPath(norm).parts:
            child = self._find_child(current, part, force=False)
            if child is None:
                return None
            current = child
        self._set_cached_node(norm, current)
        return current
