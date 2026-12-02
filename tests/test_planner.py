"""Unit tests for the 3-way sync planner."""

from __future__ import annotations

from pathlib import Path

from icloud_sync.models import ActionKind, LocalItem, RemoteItem
from icloud_sync.planner import plan_sync
from icloud_sync.state import SyncRecord


def _local(rel: str, *, kind: str = "file", size: int = 10, mtime: float = 1000.0) -> LocalItem:
    return LocalItem(
        rel_path=rel, item_type=kind, abs_path=Path("/tmp") / rel, size=size, mtime=mtime
    )  # type: ignore[arg-type]


def _remote(
    rel: str,
    *,
    kind: str = "file",
    size: int = 10,
    mtime: float = 1000.0,
    etag: str = "e1",
    doc_id: str = "doc1",
    is_app_library: bool = False,
) -> RemoteItem:
    return RemoteItem(
        rel_path=rel,
        item_type=kind,  # type: ignore[arg-type]
        remote_id=doc_id,
        drivewsid=f"FILE::{doc_id}",
        etag=etag,
        size=size,
        mtime=mtime,
        is_app_library=is_app_library,
    )


def _base(
    rel: str,
    *,
    kind: str = "file",
    size: int = 10,
    mtime: float = 1000.0,
    etag: str = "e1",
    doc_id: str = "doc1",
    sha: str = "abc",
) -> SyncRecord:
    return SyncRecord(
        rel_path=rel,
        item_type=kind,  # type: ignore[arg-type]
        remote_id=doc_id,
        remote_drivewsid=f"FILE::{doc_id}",
        remote_etag=etag,
        remote_mtime=mtime,
        remote_size=size,
        local_mtime=mtime,
        local_size=size,
        local_sha256=sha,
        last_synced_at=mtime,
    )


def test_new_items_and_ordering() -> None:
    actions = plan_sync(
        baseline={},
        local_items={
            "a/b/file.txt": _local("a/b/file.txt"),
            "a/b": _local("a/b", kind="folder", size=0),
            "a": _local("a", kind="folder", size=0),
        },
        remote_items={
            "r/sub": _remote("r/sub", kind="folder", size=0),
            "r": _remote("r", kind="folder", size=0),
            "r/sub/doc.pdf": _remote("r/sub/doc.pdf"),
        },
    )

    kinds_and_paths = [(a.kind, a.rel_path) for a in actions]
    # Parent dirs come before child dirs, and all mkdirs precede file transfers
    assert kinds_and_paths.index((ActionKind.MKDIR_REMOTE, "a")) < kinds_and_paths.index(
        (ActionKind.MKDIR_REMOTE, "a/b")
    )
    assert kinds_and_paths.index((ActionKind.MKDIR_REMOTE, "a/b")) < kinds_and_paths.index(
        (ActionKind.UPLOAD, "a/b/file.txt")
    )
    assert kinds_and_paths.index((ActionKind.MKDIR_LOCAL, "r")) < kinds_and_paths.index(
        (ActionKind.MKDIR_LOCAL, "r/sub")
    )
    assert kinds_and_paths.index((ActionKind.MKDIR_LOCAL, "r/sub")) < kinds_and_paths.index(
        (ActionKind.DOWNLOAD, "r/sub/doc.pdf")
    )


def test_mtime_drift_with_same_sha256_is_noop() -> None:
    actions = plan_sync(
        baseline={"note.md": _base("note.md", size=20, mtime=1000.0, sha="deadbeef")},
        local_items={"note.md": _local("note.md", size=20, mtime=2000.0)},
        remote_items={"note.md": _remote("note.md", size=20, mtime=1000.0, etag="e1")},
        hash_fn=lambda _: "deadbeef",
    )
    assert actions == []


def test_local_only_and_remote_only_edits() -> None:
    actions = plan_sync(
        baseline={
            "local_edit.txt": _base("local_edit.txt", size=10, etag="e1", sha="old"),
            "remote_edit.txt": _base("remote_edit.txt", size=10, etag="e1", sha="same"),
        },
        local_items={
            "local_edit.txt": _local("local_edit.txt", size=15, mtime=1050.0),
            "remote_edit.txt": _local("remote_edit.txt", size=10, mtime=1000.0),
        },
        remote_items={
            "local_edit.txt": _remote("local_edit.txt", size=10, etag="e1"),
            "remote_edit.txt": _remote("remote_edit.txt", size=12, etag="e2"),
        },
    )
    assert [(a.kind, a.rel_path) for a in actions] == [
        (ActionKind.UPLOAD, "local_edit.txt"),
        (ActionKind.DOWNLOAD, "remote_edit.txt"),
    ]


def test_conflict_policies() -> None:
    base = {"both.txt": _base("both.txt", size=10, etag="e1")}
    local = {"both.txt": _local("both.txt", size=20, mtime=1100.0)}
    remote = {"both.txt": _remote("both.txt", size=30, mtime=1100.0, etag="e2")}

    assert (
        plan_sync(base, local, remote, conflict_policy="keep-both")[0].kind
        == ActionKind.CONFLICT_KEEP_BOTH
    )
    assert (
        plan_sync(base, local, remote, conflict_policy="prefer-local")[0].kind == ActionKind.UPLOAD
    )
    assert (
        plan_sync(base, local, remote, conflict_policy="prefer-remote")[0].kind
        == ActionKind.DOWNLOAD
    )


def test_delete_vs_modify_preserves_modified_data() -> None:
    actions = plan_sync(
        baseline={
            "del_local_mod_remote.txt": _base("del_local_mod_remote.txt", etag="e1"),
            "del_remote_mod_local.txt": _base("del_remote_mod_local.txt", size=10, etag="e1"),
            "del_both.txt": _base("del_both.txt"),
        },
        local_items={
            "del_remote_mod_local.txt": _local("del_remote_mod_local.txt", size=99, mtime=1500.0),
        },
        remote_items={
            "del_local_mod_remote.txt": _remote("del_local_mod_remote.txt", size=50, etag="e2"),
        },
    )
    assert [(a.kind, a.rel_path) for a in actions] == [
        (ActionKind.DOWNLOAD, "del_local_mod_remote.txt"),
        (ActionKind.UPLOAD, "del_remote_mod_local.txt"),
        (ActionKind.FORGET_BASELINE, "del_both.txt"),
    ]


def test_delete_ordering_and_app_library_protection() -> None:
    actions = plan_sync(
        baseline={
            "old_dir": _base("old_dir", kind="folder", size=0),
            "old_dir/child.txt": _base("old_dir/child.txt"),
            "Obsidian": _base("Obsidian", kind="folder", size=0),
        },
        local_items={},
        remote_items={
            "old_dir": _remote("old_dir", kind="folder", size=0),
            "old_dir/child.txt": _remote("old_dir/child.txt"),
            "Obsidian": _remote("Obsidian", kind="folder", size=0, is_app_library=True),
        },
        delete_policy="trash",
    )
    assert [(a.kind, a.rel_path) for a in actions] == [
        (ActionKind.DELETE_REMOTE, "old_dir/child.txt"),
        (ActionKind.DELETE_REMOTE, "old_dir"),
    ]


def test_delete_policy_ignore_skips_deletions() -> None:
    actions = plan_sync(
        baseline={
            "a.txt": _base("a.txt"),
            "b.txt": _base("b.txt"),
        },
        local_items={"b.txt": _local("b.txt")},
        remote_items={"a.txt": _remote("a.txt")},
        delete_policy="ignore",
    )
    assert actions == []
