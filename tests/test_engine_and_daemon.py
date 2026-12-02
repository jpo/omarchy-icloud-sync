"""End-to-end integration tests for SyncEngine, trash, locking, and SyncDaemon."""

from __future__ import annotations

import os
import time
from dataclasses import dataclass
from pathlib import Path

import pytest

from icloud_sync.config import SyncConfig
from icloud_sync.daemon import SyncDaemon
from icloud_sync.engine import SyncEngine, SyncProgress, acquire_sync_lock
from icloud_sync.ignore import PathFilter
from icloud_sync.models import AuthRequiredError, RemoteItem, SyncLockedError
from icloud_sync.state import StateStore


@dataclass
class _FakeNode:
    item_type: str  # "file" | "folder"
    content: bytes = b""
    mtime: float = 1000.0
    doc_id: str = ""
    etag: str = ""


class FakeRemoteDrive:
    """In-memory RemoteDriveBackend for realistic two-way sync testing."""

    def __init__(self) -> None:
        self.nodes: dict[str, _FakeNode] = {}
        self.trashed: list[str] = []
        self.deleted_permanent: list[str] = []
        self._seq = 0

    def _next_id(self) -> tuple[str, str]:
        self._seq += 1
        return f"doc-{self._seq}", f"etag-{self._seq}"

    def put_folder(self, rel_path: str) -> None:
        doc_id, etag = self._next_id()
        self.nodes[rel_path.strip("/")] = _FakeNode("folder", doc_id=doc_id, etag=etag)

    def put_file(self, rel_path: str, content: bytes, mtime: float | None = None) -> None:
        norm = rel_path.strip("/")
        parts = norm.split("/")
        for idx in range(1, len(parts)):
            parent = "/".join(parts[:idx])
            if parent not in self.nodes:
                self.put_folder(parent)
        doc_id, etag = self._next_id()
        self.nodes[norm] = _FakeNode(
            "file",
            content=content,
            mtime=mtime if mtime is not None else time.time(),
            doc_id=doc_id,
            etag=etag,
        )

    def _to_item(self, rel_path: str, node: _FakeNode) -> RemoteItem:
        return RemoteItem(
            rel_path=rel_path,
            item_type=node.item_type,  # type: ignore[arg-type]
            remote_id=node.doc_id,
            drivewsid=f"{node.item_type.upper()}::{node.doc_id}",
            etag=node.etag,
            size=len(node.content) if node.item_type == "file" else 0,
            mtime=node.mtime,
        )

    def list_tree(
        self,
        path_filter: PathFilter,
        *,
        on_progress=None,
        folder_cache=None,
        cached_baseline=None,
    ) -> dict[str, RemoteItem]:
        out: dict[str, RemoteItem] = {}
        folders = 0
        for rel_path, node in sorted(self.nodes.items()):
            if path_filter.should_sync(rel_path, is_dir=(node.item_type == "folder")):
                out[rel_path] = self._to_item(rel_path, node)
                if node.item_type == "folder":
                    folders += 1
                    if on_progress is not None:
                        on_progress(folders, len(out), rel_path)
        return out

    def download_file(self, remote: RemoteItem, dest_path: Path) -> None:
        node = self.nodes[remote.rel_path]
        dest_path.parent.mkdir(parents=True, exist_ok=True)
        dest_path.write_bytes(node.content)

    def upload_file(
        self, rel_path: str, local_path: Path, existing: RemoteItem | None
    ) -> RemoteItem:
        data = local_path.read_bytes()
        st = local_path.stat()
        self.put_file(rel_path, data, mtime=st.st_mtime)
        return self._to_item(rel_path, self.nodes[rel_path])

    def mkdir(self, rel_path: str) -> RemoteItem:
        norm = rel_path.strip("/")
        parts = norm.split("/")
        for idx in range(1, len(parts) + 1):
            sub = "/".join(parts[:idx])
            if sub not in self.nodes:
                self.put_folder(sub)
        return self._to_item(norm, self.nodes[norm])

    def delete(self, remote: RemoteItem, *, use_trash: bool = True) -> None:
        self.nodes.pop(remote.rel_path, None)
        if use_trash:
            self.trashed.append(remote.rel_path)
        else:
            self.deleted_permanent.append(remote.rel_path)


def test_end_to_end_two_way_sync_lifecycle(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg_data"))

    local_dir = tmp_path / "iCloud"
    local_dir.mkdir()
    db_path = tmp_path / "state.db"

    # Seed initial local and remote files
    (local_dir / "local_only.txt").write_text("hello from linux", encoding="utf-8")
    (local_dir / "nested").mkdir()
    (local_dir / "nested" / "note.md").write_text("initial note", encoding="utf-8")

    remote = FakeRemoteDrive()
    remote.put_file("remote_only.txt", b"hello from mac", mtime=1700000000.0)
    remote.put_file("docs/guide.txt", b"remote guide", mtime=1700000010.0)

    cfg = SyncConfig(apple_id="test@icloud.com", local_dir=local_dir, delete_policy="trash")

    with StateStore(db_path) as state:
        engine = SyncEngine(cfg, state, remote)

        # 1. Dry-run makes zero changes
        dry = engine.run_sync(dry_run=True)
        assert dry.dry_run is True
        assert len(dry.actions_planned) == 6
        assert not (local_dir / "remote_only.txt").exists()
        assert "local_only.txt" not in remote.nodes

        # 2. Real initial sync
        res = engine.run_sync(dry_run=False)
        assert not res.errors
        assert set(res.uploaded) == {"local_only.txt", "nested/note.md"}
        assert set(res.downloaded) == {"remote_only.txt", "docs/guide.txt"}
        assert (local_dir / "remote_only.txt").read_bytes() == b"hello from mac"
        assert (local_dir / "docs" / "guide.txt").read_bytes() == b"remote guide"
        assert remote.nodes["local_only.txt"].content == b"hello from linux"

        # 3. Second sync is completely idempotent
        res2 = engine.run_sync(dry_run=False)
        assert not res2.has_changes
        assert res2.actions_planned == []

        # 4. Local edit uploads, remote edit downloads
        (local_dir / "local_only.txt").write_text("edited on linux", encoding="utf-8")
        os.utime(local_dir / "local_only.txt", (time.time() + 10, time.time() + 10))
        remote.put_file("remote_only.txt", b"edited on iphone", mtime=1700000500.0)

        res3 = engine.run_sync(dry_run=False)
        assert res3.uploaded == ["local_only.txt"]
        assert res3.downloaded == ["remote_only.txt"]
        assert remote.nodes["local_only.txt"].content == b"edited on linux"
        assert (local_dir / "remote_only.txt").read_bytes() == b"edited on iphone"

        # 5. Simultaneous edit triggers keep-both conflict without losing local work
        (local_dir / "nested" / "note.md").write_text("linux version", encoding="utf-8")
        os.utime(local_dir / "nested" / "note.md", (time.time() + 20, time.time() + 20))
        remote.put_file("nested/note.md", b"ipad version", mtime=1700000900.0)

        res4 = engine.run_sync(dry_run=False)
        assert len(res4.conflicts) == 1
        orig_rel, conflict_rel = res4.conflicts[0]
        assert orig_rel == "nested/note.md"
        assert (local_dir / "nested" / "note.md").read_bytes() == b"ipad version"
        assert (local_dir / conflict_rel).read_text(encoding="utf-8") == "linux version"

        # 6. Deletions propagate safely to Trash on both sides
        (local_dir / "local_only.txt").unlink()
        del remote.nodes["remote_only.txt"]

        res5 = engine.run_sync(dry_run=False)
        assert res5.deleted_remote == ["local_only.txt"]
        assert res5.deleted_local == ["remote_only.txt"]
        assert "local_only.txt" in remote.trashed
        assert not (local_dir / "remote_only.txt").exists()
        # Confirm local deleted file landed in FreeDesktop Trash
        trash_files = list((tmp_path / "xdg_data" / "Trash" / "files").iterdir())
        assert any(p.name == "remote_only.txt" for p in trash_files)


def test_max_file_size_skips_oversized_file(tmp_path: Path) -> None:
    local_dir = tmp_path / "iCloud"
    local_dir.mkdir()
    big_file = local_dir / "big.bin"
    big_file.write_bytes(b"x" * (2 * 1024 * 1024))

    remote = FakeRemoteDrive()
    cfg = SyncConfig(apple_id="test@icloud.com", local_dir=local_dir, max_file_size_mb=1)

    with StateStore(tmp_path / "state.db") as state:
        res = SyncEngine(cfg, state, remote).run_sync()
        assert res.uploaded == []
        assert len(res.skipped) == 1
        assert res.skipped[0][0] == "big.bin"


def test_sync_lock_blocks_concurrent_runs(tmp_path: Path) -> None:
    lock_path = tmp_path / "sync.lock"
    with (
        acquire_sync_lock(lock_path, blocking=False),
        pytest.raises(SyncLockedError),
        acquire_sync_lock(lock_path, blocking=False),
    ):
        pass


def test_daemon_handles_auth_required_and_notifies(tmp_path: Path) -> None:
    sent: list[tuple[str, str]] = []

    class DummyNotifier:
        def send(self, title: str, body: str, **kwargs: object) -> bool:
            sent.append((title, body))
            return True

    def failing_remote(_cfg: SyncConfig) -> FakeRemoteDrive:
        raise AuthRequiredError("2FA code expired")

    cfg = SyncConfig(apple_id="test@icloud.com", local_dir=tmp_path / "iCloud")
    db_path = tmp_path / "state.db"
    daemon = SyncDaemon(
        cfg,
        state_db_path=db_path,
        lock_path=tmp_path / "sync.lock",
        remote_factory=failing_remote,
        notifier=DummyNotifier(),  # type: ignore[arg-type]
    )

    ok, backoff = daemon.run_once()
    assert ok is False
    assert backoff >= 900.0
    assert len(sent) == 1
    assert "Re-authentication" in sent[0][0]

    with StateStore(db_path) as state:
        last = state.get_last_run()
        assert last is not None
        assert last.status == "auth_required"


def test_sync_engine_emits_progress_callbacks(tmp_path: Path) -> None:
    local_dir = tmp_path / "iCloud"
    local_dir.mkdir()
    remote = FakeRemoteDrive()
    remote.put_file("docs/hello.txt", b"hi", mtime=1700000000.0)

    cfg = SyncConfig(apple_id="test@icloud.com", local_dir=local_dir)
    phases: list[str] = []
    scan_events: list[tuple[int, int, str]] = []
    started: list[str] = []
    finished: list[tuple[str, str | None]] = []
    plan_summary: list[tuple[int, int, int]] = []

    progress = SyncProgress(
        on_phase=phases.append,
        on_scan_remote=lambda f, i, p: scan_events.append((f, i, p)),
        on_plan_ready=lambda lc, rc, actions: plan_summary.append((lc, rc, len(actions))),
        on_action_start=lambda _i, _t, a: started.append(a.rel_path),
        on_action_done=lambda _i, _t, a, err: finished.append((a.rel_path, err)),
    )

    with StateStore(tmp_path / "state.db") as state:
        res = SyncEngine(cfg, state, remote).run_sync(progress=progress)

    assert not res.errors
    assert phases == ["scan_local", "scan_remote", "plan"]
    assert scan_events == [(1, 1, "docs")]
    assert plan_summary == [(0, 2, 2)]
    assert started == ["docs", "docs/hello.txt"]
    assert finished == [("docs", None), ("docs/hello.txt", None)]


def test_parallel_transfers_download_and_upload_many_files(tmp_path: Path) -> None:
    local_dir = tmp_path / "iCloud"
    local_dir.mkdir()
    remote = FakeRemoteDrive()

    for i in range(12):
        remote.put_file(f"batch/r_{i}.txt", f"remote-{i}".encode(), mtime=1700000000.0 + i)
        (local_dir / f"l_{i}.txt").write_text(f"local-{i}", encoding="utf-8")

    cfg = SyncConfig(apple_id="test@icloud.com", local_dir=local_dir, transfer_workers=4)
    with StateStore(tmp_path / "state.db") as state:
        res = SyncEngine(cfg, state, remote).run_sync()
        assert not res.errors
        assert len(res.downloaded) == 12
        assert len(res.uploaded) == 12
        files, folders = state.count_items()
        assert files == 24
        assert folders == 1

    for i in range(12):
        assert (local_dir / "batch" / f"r_{i}.txt").read_text(encoding="utf-8") == f"remote-{i}"
        assert remote.nodes[f"l_{i}.txt"].content == f"local-{i}".encode()


def test_streaming_sync_processes_smallest_first_and_checkpoints(tmp_path: Path) -> None:
    class StreamingFakeRemote(FakeRemoteDrive):
        def __init__(self) -> None:
            super().__init__()
            self.folder_counts: dict[str, tuple[int, int, int]] = {}  # (direct, files, quota)

        def _to_item(self, rel_path: str, node: _FakeNode) -> RemoteItem:
            item = super()._to_item(rel_path, node)
            if node.item_type == "folder" and rel_path in self.folder_counts:
                direct, files, quota = self.folder_counts[rel_path]
                item.direct_children_count = direct
                item.file_count = files
                item.asset_quota = quota
            return item

        def list_root_entries(self, path_filter: PathFilter) -> dict[str, RemoteItem]:
            return {
                k: self._to_item(k, n)
                for k, n in sorted(self.nodes.items())
                if "/" not in k and path_filter.should_sync(k, is_dir=(n.item_type == "folder"))
            }

        def list_direct_children(
            self, rel_path: str, path_filter: PathFilter
        ) -> dict[str, RemoteItem]:
            prefix = f"{rel_path}/"
            return {
                k: self._to_item(k, n)
                for k, n in sorted(self.nodes.items())
                if k.startswith(prefix)
                and "/" not in k[len(prefix) :]
                and path_filter.should_sync(k, is_dir=(n.item_type == "folder"))
            }

        def list_subtree(
            self,
            root_rel_path: str,
            path_filter: PathFilter,
            **_kwargs: object,
        ) -> dict[str, RemoteItem]:
            prefix = f"{root_rel_path}/"
            return {
                k: self._to_item(k, n)
                for k, n in sorted(self.nodes.items())
                if (k == root_rel_path or k.startswith(prefix))
                and path_filter.should_sync(k, is_dir=(n.item_type == "folder"))
            }

    local_dir = tmp_path / "iCloud"
    local_dir.mkdir()
    remote = StreamingFakeRemote()
    remote.put_file("Big/b1.txt", b"big1", mtime=1700000000.0)
    remote.put_file("Small/s1.txt", b"small1", mtime=1700000000.0)
    remote.put_file("Huge/TinyChild/t1.txt", b"tiny", mtime=1700000000.0)
    remote.put_file("Huge/LargeChild/l1.txt", b"large", mtime=1700000000.0)

    remote.folder_counts = {
        "Small": (1, 1, 6),
        "Big": (1, 200, 50000),
        "Huge": (2, 1000, 900000),  # triggers 1-level expansion (>= 500)
        "Huge/TinyChild": (1, 2, 10),
        "Huge/LargeChild": (1, 998, 899990),
    }

    cfg = SyncConfig(apple_id="test@icloud.com", local_dir=local_dir, transfer_workers=2)
    order: list[str] = []
    checkpointed_mid_run: dict[str, bool] = {}

    with StateStore(tmp_path / "state.db") as state:

        def _on_subtree_start(_i: int, _t: int, rel: str, _est: int | None) -> None:
            order.append(rel)
            if rel == "Big":
                # Small must ALREADY be downloaded and checkpointed in folder_cache!
                checkpointed_mid_run["small_on_disk"] = (local_dir / "Small" / "s1.txt").exists()
                checkpointed_mid_run["small_cached"] = "Small" in state.get_folder_cache()

        res = SyncEngine(cfg, state, remote).run_sync(
            progress=SyncProgress(on_subtree_start=_on_subtree_start)
        )
        assert not res.errors
        assert order == ["Small", "Huge/TinyChild", "Big", "Huge/LargeChild"]
        assert checkpointed_mid_run == {"small_on_disk": True, "small_cached": True}
        assert set(res.downloaded) == {
            "Small/s1.txt",
            "Huge/TinyChild/t1.txt",
            "Big/b1.txt",
            "Huge/LargeChild/l1.txt",
        }
