"""Tests for batched and concurrent remote iCloud Drive tree scanning."""

from __future__ import annotations

import threading
from types import SimpleNamespace
from typing import Any

from pyicloud.exceptions import PyiCloudAPIResponseException
from pyicloud.services.drive import DriveNode

from icloud_sync.ignore import PathFilter
from icloud_sync.remote import PyiCloudDriveAdapter
from icloud_sync.state import FolderFingerprint, SyncRecord


class _FakeResponse:
    def __init__(self, body: Any, status_code: int = 200) -> None:
        self._body = body
        self.status_code = status_code
        self.ok = 200 <= status_code < 300
        self.reason = "OK" if self.ok else "Bad Request"

    def json(self) -> Any:
        return self._body


class _FakeDriveService:
    """Minimal DriveService fake implementing batched /retrieveItemDetailsInFolders."""

    def __init__(
        self, tree: dict[str, dict[str, Any]], *, fail_batch_ids: set[str] | None = None
    ) -> None:
        self.service_root = "https://p99-drivews.icloud.com"
        self.params = {"clientId": "test"}
        self._tree = tree
        self._fail_batch_ids = fail_batch_ids or set()
        self._lock = threading.Lock()
        self.batch_calls: list[list[str]] = []
        self.single_calls: list[str] = []
        self._root: DriveNode | None = None
        self.session = SimpleNamespace(post=self._post, request=lambda *a, **kw: None)

    def _raise_if_error(self, response: _FakeResponse) -> None:
        if not response.ok:
            raise PyiCloudAPIResponseException(response.reason, response.status_code)

    def _post(self, _url: str, *, json: list[dict[str, Any]], **_kwargs: Any) -> _FakeResponse:
        ids = [entry["drivewsid"] for entry in json]
        with self._lock:
            self.batch_calls.append(ids)
        if len(ids) > 1 and any(i in self._fail_batch_ids for i in ids):
            return _FakeResponse({"error": "bad item in batch"}, status_code=400)
        return _FakeResponse([self._tree[i] for i in ids])

    def get_node_data(
        self, drivewsid: str, _share_id: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        with self._lock:
            self.single_calls.append(drivewsid)
        if drivewsid in self._fail_batch_ids:
            raise PyiCloudAPIResponseException("Not Found", 404)
        return self._tree[drivewsid]

    def refresh_root(self) -> None:
        self._root = DriveNode(self, dict(self._tree["FOLDER::root"]))  # type: ignore[arg-type]

    @property
    def root(self) -> DriveNode:
        if self._root is None:
            self.refresh_root()
        assert self._root is not None
        return self._root


def _folder_entry(wsid: str, name: str, children: list[dict[str, Any]]) -> dict[str, Any]:
    return {
        "drivewsid": wsid,
        "docwsid": wsid,
        "name": name,
        "type": "FOLDER",
        "etag": f"etag-{wsid}",
        "zone": "com.apple.CloudDocs",
        "items": children,
    }


def _file_entry(wsid: str, name: str, size: int = 42) -> dict[str, Any]:
    return {
        "drivewsid": wsid,
        "docwsid": wsid,
        "name": name,
        "type": "FILE",
        "etag": f"etag-{wsid}",
        "size": size,
        "dateModified": "2026-11-01T12:00:00Z",
        "zone": "com.apple.CloudDocs",
    }


def _make_api(drive: _FakeDriveService) -> Any:
    return SimpleNamespace(
        requires_2fa=False,
        requires_2sa=False,
        session=drive.session,
        drive=drive,
    )


def test_api_drive_property_is_only_accessed_once_during_scan() -> None:
    tree = {
        "FOLDER::root": _folder_entry(
            "FOLDER::root",
            "root",
            [
                {"drivewsid": "FOLDER::a", "docwsid": "a", "name": "A", "type": "FOLDER"},
                _file_entry("FILE::root_file", "root.txt"),
            ],
        ),
        "FOLDER::a": _folder_entry(
            "FOLDER::a",
            "A",
            [_file_entry(f"FILE::f{i}", f"f{i}.txt") for i in range(10)],
        ),
    }
    drive = _FakeDriveService(tree)
    access_count = 0

    class CountingAPI:
        requires_2fa = False
        requires_2sa = False

        def __init__(self, svc: _FakeDriveService) -> None:
            self._svc = svc
            self.session = svc.session

        @property
        def drive(self) -> _FakeDriveService:
            nonlocal access_count
            access_count += 1
            return self._svc

    adapter = PyiCloudDriveAdapter(CountingAPI(drive), scan_workers=2, scan_batch_size=10)  # type: ignore[arg-type]
    items = adapter.list_tree(PathFilter())

    assert len(items) == 12
    assert access_count == 1


def test_batched_concurrent_scan_fetches_all_items_in_few_requests() -> None:
    tree: dict[str, dict[str, Any]] = {}
    root_children: list[dict[str, Any]] = []

    for i in range(12):
        sub_id = f"FOLDER::d{i}"
        child_id = f"FOLDER::d{i}_sub"
        leaf_file = _file_entry(f"FILE::f{i}", f"file_{i}.txt", size=100 + i)
        tree[child_id] = _folder_entry(child_id, "sub", [leaf_file])
        sub_ref = {k: v for k, v in tree[child_id].items() if k != "items"}
        tree[sub_id] = _folder_entry(sub_id, f"dir_{i}", [sub_ref])
        root_children.append({k: v for k, v in tree[sub_id].items() if k != "items"})

    tree["FOLDER::root"] = _folder_entry("FOLDER::root", "root", root_children)
    drive = _FakeDriveService(tree)

    adapter = PyiCloudDriveAdapter(_make_api(drive), scan_workers=4, scan_batch_size=5)
    progress_updates: list[tuple[int, int, str]] = []
    items = adapter.list_tree(
        PathFilter(),
        on_progress=lambda f, n, p: progress_updates.append((f, n, p)),
    )

    # 12 top dirs + 12 sub dirs + 12 files = 36 items total
    assert len(items) == 36
    assert "dir_0/sub/file_0.txt" in items
    assert "dir_11/sub/file_11.txt" in items
    # 24 subfolders fetched in batches of 5 -> way fewer than 24 HTTP calls!
    assert len(drive.batch_calls) <= 6
    assert drive.single_calls == []
    # Progress counts monotonically increase
    folder_counts = [u[0] for u in progress_updates]
    assert folder_counts == sorted(folder_counts)
    assert folder_counts[-1] == 25  # root + 24 subfolders


def test_batch_failure_splits_fast_and_recovers_healthy_folders() -> None:
    tree = {
        "FOLDER::root": _folder_entry(
            "FOLDER::root",
            "root",
            [
                {"drivewsid": "FOLDER::good1", "docwsid": "g1", "name": "Good1", "type": "FOLDER"},
                {"drivewsid": "FOLDER::good2", "docwsid": "g2", "name": "Good2", "type": "FOLDER"},
                {"drivewsid": "FOLDER::bad", "docwsid": "bad", "name": "Bad", "type": "FOLDER"},
                {"drivewsid": "FOLDER::good3", "docwsid": "g3", "name": "Good3", "type": "FOLDER"},
            ],
        ),
        "FOLDER::good1": _folder_entry("FOLDER::good1", "Good1", [_file_entry("FILE::1", "1.txt")]),
        "FOLDER::good2": _folder_entry("FOLDER::good2", "Good2", [_file_entry("FILE::2", "2.txt")]),
        "FOLDER::bad": _folder_entry("FOLDER::bad", "Bad", []),
        "FOLDER::good3": _folder_entry("FOLDER::good3", "Good3", [_file_entry("FILE::3", "3.txt")]),
    }
    drive = _FakeDriveService(tree, fail_batch_ids={"FOLDER::bad"})
    adapter = PyiCloudDriveAdapter(_make_api(drive), scan_workers=1, scan_batch_size=10)

    statuses: list[str] = []
    items = adapter.list_tree(PathFilter(), on_status=statuses.append)
    assert "Good1/1.txt" in items
    assert "Good2/2.txt" in items
    assert "Good3/3.txt" in items
    assert any("Splitting" in s for s in statuses)


def test_weight_aware_batching_splits_heavy_folders() -> None:
    tree = {
        "FOLDER::root": _folder_entry(
            "FOLDER::root",
            "root",
            [
                {
                    "drivewsid": "FOLDER::heavy1",
                    "docwsid": "h1",
                    "name": "Heavy1",
                    "type": "FOLDER",
                    "directChildrenCount": 250,
                },
                {
                    "drivewsid": "FOLDER::heavy2",
                    "docwsid": "h2",
                    "name": "Heavy2",
                    "type": "FOLDER",
                    "directChildrenCount": 250,
                },
            ],
        ),
        "FOLDER::heavy1": _folder_entry(
            "FOLDER::heavy1", "Heavy1", [_file_entry("FILE::h1", "a.txt")]
        ),
        "FOLDER::heavy2": _folder_entry(
            "FOLDER::heavy2", "Heavy2", [_file_entry("FILE::h2", "b.txt")]
        ),
    }
    drive = _FakeDriveService(tree)
    adapter = PyiCloudDriveAdapter(
        _make_api(drive), scan_workers=1, scan_batch_size=10, batch_max_children=300
    )

    items = adapter.list_tree(PathFilter())
    assert "Heavy1/a.txt" in items
    assert "Heavy2/b.txt" in items
    # Each 250-child folder gets its own solo batch because 250 + 250 > 300
    assert drive.batch_calls == [["FOLDER::heavy1"], ["FOLDER::heavy2"]]


def test_scan_prunes_excluded_folders_and_guards_cycles() -> None:
    tree = {
        "FOLDER::root": _folder_entry(
            "FOLDER::root",
            "root",
            [
                {"drivewsid": "FOLDER::keep", "docwsid": "keep", "name": "Keep", "type": "FOLDER"},
                {"drivewsid": "FOLDER::skip", "docwsid": "skip", "name": "Skip", "type": "FOLDER"},
            ],
        ),
        "FOLDER::keep": _folder_entry(
            "FOLDER::keep",
            "Keep",
            [
                _file_entry("FILE::doc", "doc.md"),
                # Cyclic reference back to Keep itself
                {"drivewsid": "FOLDER::keep", "docwsid": "keep", "name": "Loop", "type": "FOLDER"},
            ],
        ),
        "FOLDER::skip": _folder_entry("FOLDER::skip", "Skip", [_file_entry("FILE::x", "x.txt")]),
    }
    drive = _FakeDriveService(tree)
    adapter = PyiCloudDriveAdapter(_make_api(drive), scan_workers=2, scan_batch_size=10)

    items = adapter.list_tree(PathFilter(include_folders=["Keep"]))
    assert "Keep" in items
    assert "Keep/doc.md" in items
    assert "Skip" not in items
    fetched_ids = [wsid for batch in drive.batch_calls for wsid in batch]
    assert "FOLDER::skip" not in fetched_ids
    assert fetched_ids.count("FOLDER::keep") == 1


def test_empty_folders_are_not_fetched_over_network() -> None:
    tree = {
        "FOLDER::root": _folder_entry(
            "FOLDER::root",
            "root",
            [
                {
                    "drivewsid": "FOLDER::empty",
                    "docwsid": "empty",
                    "name": "Empty",
                    "type": "FOLDER",
                    "directChildrenCount": 0,
                    "fileCount": 0,
                    "assetQuota": 0,
                },
                {
                    "drivewsid": "FOLDER::nonempty",
                    "docwsid": "nonempty",
                    "name": "NonEmpty",
                    "type": "FOLDER",
                    "directChildrenCount": 1,
                    "fileCount": 1,
                    "assetQuota": 42,
                },
            ],
        ),
        "FOLDER::nonempty": _folder_entry(
            "FOLDER::nonempty", "NonEmpty", [_file_entry("FILE::f1", "a.txt")]
        ),
    }
    drive = _FakeDriveService(tree)
    adapter = PyiCloudDriveAdapter(_make_api(drive), scan_workers=2, scan_batch_size=10)

    items = adapter.list_tree(PathFilter())
    assert "Empty" in items
    assert "NonEmpty/a.txt" in items
    assert adapter.last_scan_empty_folders == 1
    fetched_ids = [wsid for batch in drive.batch_calls for wsid in batch]
    assert "FOLDER::empty" not in fetched_ids
    assert fetched_ids == ["FOLDER::nonempty"]


def test_fast_incremental_scan_hydrates_unchanged_subtrees_from_cache() -> None:
    tree = {
        "FOLDER::root": _folder_entry(
            "FOLDER::root",
            "root",
            [
                {
                    "drivewsid": "FOLDER::huge",
                    "docwsid": "huge",
                    "name": "Huge",
                    "type": "FOLDER",
                    "etag": "etag-huge-1",
                    "directChildrenCount": 1,
                    "fileCount": 2,
                    "assetQuota": 500,
                },
                {
                    "drivewsid": "FOLDER::changed",
                    "docwsid": "changed",
                    "name": "Changed",
                    "type": "FOLDER",
                    "etag": "etag-changed-2",
                    "directChildrenCount": 1,
                    "fileCount": 1,
                    "assetQuota": 99,
                },
            ],
        ),
        "FOLDER::changed": _folder_entry(
            "FOLDER::changed", "Changed", [_file_entry("FILE::new", "new.txt", size=99)]
        ),
    }
    drive = _FakeDriveService(tree)
    adapter = PyiCloudDriveAdapter(_make_api(drive), scan_workers=2, scan_batch_size=10)

    folder_cache = {
        "Huge": FolderFingerprint(
            rel_path="Huge",
            drivewsid="FOLDER::huge",
            etag="etag-huge-1",
            direct_children_count=1,
            file_count=2,
            asset_quota=500,
        ),
        "Changed": FolderFingerprint(
            rel_path="Changed",
            drivewsid="FOLDER::changed",
            etag="etag-changed-1",
            direct_children_count=1,
            file_count=1,
            asset_quota=50,
        ),
    }
    cached_baseline = {
        "Huge": SyncRecord(rel_path="Huge", item_type="folder", remote_drivewsid="FOLDER::huge"),
        "Huge/sub": SyncRecord(
            rel_path="Huge/sub", item_type="folder", remote_drivewsid="FOLDER::sub"
        ),
        "Huge/sub/a.txt": SyncRecord(
            rel_path="Huge/sub/a.txt",
            item_type="file",
            remote_id="doc-a",
            remote_drivewsid="FILE::a",
            remote_etag="e-a",
            remote_size=250,
            remote_mtime=1700000000.0,
        ),
    }

    items = adapter.list_tree(
        PathFilter(),
        folder_cache=folder_cache,
        cached_baseline=cached_baseline,
    )

    assert adapter.last_scan_skipped_folders == 1
    assert "Huge/sub" in items
    assert "Huge/sub/a.txt" in items
    assert items["Huge/sub/a.txt"].size == 250
    assert "Changed/new.txt" in items
    fetched_ids = [wsid for batch in drive.batch_calls for wsid in batch]
    assert "FOLDER::huge" not in fetched_ids
    assert fetched_ids == ["FOLDER::changed"]
