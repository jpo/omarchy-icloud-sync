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

LOGGER = logging.getLogger(__name__)

DEFAULT_CONNECT_TIMEOUT = 15.0
DEFAULT_READ_TIMEOUT = 60.0

ScanProgressCallback = Callable[[int, int, str], None]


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
    )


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
        scan_batch_size: int = 25,
    ) -> None:
        if api.requires_2fa or api.requires_2sa:
            raise AuthRequiredError(
                "iCloud session requires Two-Factor Authentication. Run 'icloud-sync reauth'."
            )
        enforce_session_timeout(api)
        self.api = api
        self.scan_workers = max(1, scan_workers)
        self.scan_batch_size = max(1, scan_batch_size)
        self._drive_service: Any | None = None
        self._node_cache: dict[str, DriveNode] = {}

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

    def list_tree(
        self,
        path_filter: PathFilter,
        *,
        on_progress: ScanProgressCallback | None = None,
    ) -> dict[str, RemoteItem]:
        """Traverse iCloud Drive using batched + concurrent BFS folder fetches."""
        self._node_cache.clear()
        root = self._get_root(refresh=True)
        items: dict[str, RemoteItem] = {}
        seen_drivewsids: set[str] = set()
        pending: deque[tuple[str, DriveNode]] = deque()
        folders_scanned = 0

        root_id = str(root.data.get("drivewsid") or "")
        if root_id:
            seen_drivewsids.add(root_id)

        drive = self._drive

        def _process_children(prefix: str, raw_children: list[dict[str, Any]]) -> None:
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

                self._node_cache[rel_path] = child
                items[rel_path] = _node_to_remote_item(rel_path, child)
                if is_folder:
                    child_id = str(child.data.get("drivewsid") or "")
                    if child_id and child_id in seen_drivewsids:
                        continue
                    if child_id:
                        seen_drivewsids.add(child_id)
                    pending.append((rel_path, child))

        # Root already contains its direct items from refresh_root()
        folders_scanned += 1
        if on_progress is not None:
            on_progress(folders_scanned, len(items), "/")
        root_items = root.data.get("items")
        if isinstance(root_items, list):
            _process_children("", list(root_items))
        else:
            pending.append(("", root))

        if not pending:
            return items

        with ThreadPoolExecutor(max_workers=self.scan_workers) as pool:
            in_flight: dict[
                Future[list[tuple[str, DriveNode, dict[str, Any] | None]]],
                list[tuple[str, DriveNode]],
            ] = {}

            while pending or in_flight:
                while pending and len(in_flight) < self.scan_workers:
                    batch: list[tuple[str, DriveNode]] = []
                    while pending and len(batch) < self.scan_batch_size:
                        batch.append(pending.popleft())
                    future = pool.submit(self._fetch_folders_batch, batch)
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
                        _process_children(prefix, list(raw_items))
                    if on_progress is not None:
                        on_progress(folders_scanned, len(items), last_path)

        return items

    def _fetch_folders_batch(
        self,
        batch: list[tuple[str, DriveNode]],
    ) -> list[tuple[str, DriveNode, dict[str, Any] | None]]:
        """Fetch folder inventories for a batch in one /retrieveItemDetailsInFolders call."""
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

        def _batch_op() -> list[dict[str, Any]]:
            response = drive.session.post(
                drive.service_root + "/retrieveItemDetailsInFolders",
                params=drive.params,
                json=payload,
                allow_redirects=False,
            )
            drive._raise_if_error(response)
            body = response.json()
            if not isinstance(body, list):
                raise ValueError("Unexpected non-list response from retrieveItemDetailsInFolders")
            return body

        try:
            raw_results = _with_retry(_batch_op)
        except AuthRequiredError:
            raise
        except Exception as exc:
            if len(batch) == 1:
                LOGGER.warning("Failed to fetch folder %s: %s", batch[0][0], exc)
                return [(batch[0][0], batch[0][1], None)]
            LOGGER.warning(
                "Batch folder fetch (%d folders) failed (%s); falling back to single requests",
                len(batch),
                exc,
            )
            return self._fetch_folders_individually(batch)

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

    def _fetch_folders_individually(
        self,
        batch: list[tuple[str, DriveNode]],
    ) -> list[tuple[str, DriveNode, dict[str, Any] | None]]:
        """Fallback path fetching each folder in a failed batch individually."""
        drive = self._drive
        results: list[tuple[str, DriveNode, dict[str, Any] | None]] = []
        for prefix, node in batch:
            try:
                data = _with_retry(
                    lambda n=node: drive.get_node_data(n.data["drivewsid"], n.data.get("shareID"))
                )
                results.append((prefix, node, data))
            except AuthRequiredError:
                raise
            except Exception as exc:
                LOGGER.warning("Skipping remote folder %s after error: %s", prefix, exc)
                results.append((prefix, node, None))
        return results

    def download_file(self, remote: RemoteItem, dest_path: Path) -> None:
        """Download a remote file atomically to dest_path."""
        node = self._node_cache.get(remote.rel_path) or self._resolve_node(remote.rel_path)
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
            cached = self._node_cache.get(built)
            if cached is not None and cached.type in ("folder", "app_library"):
                current = cached
                continue

            existing = self._find_child(current, part, force=False)
            if existing is None:
                _with_retry(lambda cur=current, p=part: cur.mkdir(p))
                existing = self._find_child(current, part, force=True)
            if existing is None:
                raise ICloudSyncError(f"Created remote folder {built!r} but could not resolve it.")
            self._node_cache[built] = existing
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

        if parent_rel in ("", "."):
            parent_node = self._get_root(refresh=False)
        else:
            parent_node = self._node_cache.get(parent_rel)
            if parent_node is None:
                self.mkdir(parent_rel)
                parent_node = self._node_cache[parent_rel]

        # If replacing an existing remote file, move the previous version to iCloud Trash first
        # so pyicloud's add_file (allow_conflict=True) doesn't create duplicate "name 2.ext" files.
        old_node: DriveNode | None = None
        if existing is not None:
            old_node = self._node_cache.get(norm) or self._find_child(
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

        self._node_cache[norm] = uploaded_node
        return _node_to_remote_item(norm, uploaded_node)

    def delete(self, remote: RemoteItem, *, use_trash: bool = True) -> None:
        """Delete or move a remote item to iCloud Trash."""
        node = self._node_cache.get(remote.rel_path) or self._resolve_node(remote.rel_path)
        if node is None:
            LOGGER.info("Remote item %s already absent; nothing to delete", remote.rel_path)
            return

        if use_trash:
            _with_retry(lambda: node.move_to_trash())
        else:
            _with_retry(lambda: node.delete())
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
        self._node_cache[norm] = current
        return current
