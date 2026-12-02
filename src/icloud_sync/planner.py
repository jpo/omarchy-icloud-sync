"""Deterministic 3-way synchronization planner."""

from __future__ import annotations

from collections.abc import Callable

from icloud_sync.config import ConflictPolicy, DeletePolicy
from icloud_sync.models import ActionKind, LocalItem, RemoteItem, SyncAction
from icloud_sync.state import SyncRecord

MTIME_TOLERANCE_SECONDS = 2.0

HashFunc = Callable[[LocalItem], str]


def _local_changed(
    local: LocalItem,
    base: SyncRecord,
    hash_fn: HashFunc | None,
) -> bool:
    """Determine whether a local item changed relative to the baseline."""
    if local.item_type != base.item_type:
        return True
    if local.item_type == "folder":
        return False
    if base.local_size is None or local.size != base.local_size:
        return True
    if base.local_mtime is None or abs(local.mtime - base.local_mtime) > MTIME_TOLERANCE_SECONDS:
        # Confirm via content hash if available to avoid false positives from touch/mtime drift
        if hash_fn is not None and base.local_sha256:
            return hash_fn(local) != base.local_sha256
        return True
    return False


def _remote_changed(remote: RemoteItem, base: SyncRecord) -> bool:
    """Determine whether a remote item changed relative to the baseline."""
    if remote.item_type != base.item_type:
        return True
    if remote.item_type == "folder":
        return False
    if base.remote_id and remote.remote_id != base.remote_id:
        return True
    if remote.etag and base.remote_etag:
        if remote.etag != base.remote_etag:
            return True
        return bool(base.remote_size is not None and remote.size != base.remote_size)
    if base.remote_size is None or remote.size != base.remote_size:
        return True
    return bool(
        base.remote_mtime is None or abs(remote.mtime - base.remote_mtime) > MTIME_TOLERANCE_SECONDS
    )


def _action_sort_key(action: SyncAction) -> tuple[int, int, str]:
    """Order actions so parent dirs exist before writes and children delete before parents."""
    depth = action.rel_path.count("/")
    if action.kind in (ActionKind.MKDIR_LOCAL, ActionKind.MKDIR_REMOTE):
        return (0, depth, action.rel_path)
    if action.kind in (
        ActionKind.CONFLICT_KEEP_BOTH,
        ActionKind.DOWNLOAD,
        ActionKind.UPLOAD,
        ActionKind.RECORD_ONLY,
    ):
        return (1, depth, action.rel_path)
    if action.kind in (ActionKind.DELETE_LOCAL, ActionKind.DELETE_REMOTE):
        # Delete files before folders at the same depth, deepest paths first
        type_order = 0 if action.item_type == "file" else 1
        return (2, -(depth * 2 - type_order), action.rel_path)
    return (3, depth, action.rel_path)


def plan_sync(
    baseline: dict[str, SyncRecord],
    local_items: dict[str, LocalItem],
    remote_items: dict[str, RemoteItem],
    *,
    conflict_policy: ConflictPolicy = "keep-both",
    delete_policy: DeletePolicy = "trash",
    hash_fn: HashFunc | None = None,
) -> list[SyncAction]:
    """Compute an ordered list of SyncActions via 3-way comparison."""
    all_paths = set(baseline) | set(local_items) | set(remote_items)
    actions: list[SyncAction] = []

    for rel_path in sorted(all_paths):
        base = baseline.get(rel_path)
        local = local_items.get(rel_path)
        remote = remote_items.get(rel_path)

        # Case 1: Untracked path (not in baseline)
        if base is None:
            if local is not None and remote is None:
                kind = ActionKind.MKDIR_REMOTE if local.item_type == "folder" else ActionKind.UPLOAD
                actions.append(
                    SyncAction(kind, rel_path, local.item_type, "new local item", local, None)
                )
            elif remote is not None and local is None:
                kind = (
                    ActionKind.MKDIR_LOCAL if remote.item_type == "folder" else ActionKind.DOWNLOAD
                )
                actions.append(
                    SyncAction(kind, rel_path, remote.item_type, "new remote item", None, remote)
                )
            elif local is not None and remote is not None:
                if local.item_type == "folder" and remote.item_type == "folder":
                    actions.append(
                        SyncAction(
                            ActionKind.RECORD_ONLY,
                            rel_path,
                            "folder",
                            "folder exists on both sides",
                            local,
                            remote,
                        )
                    )
                elif local.item_type == "file" and remote.item_type == "file":
                    same_size = local.size == remote.size
                    same_mtime = abs(local.mtime - remote.mtime) <= MTIME_TOLERANCE_SECONDS
                    if same_size and same_mtime:
                        actions.append(
                            SyncAction(
                                ActionKind.RECORD_ONLY,
                                rel_path,
                                "file",
                                "identical metadata on initial sync",
                                local,
                                remote,
                            )
                        )
                    else:
                        actions.append(
                            _resolve_file_conflict(
                                rel_path,
                                local,
                                remote,
                                conflict_policy,
                                "both sides have untracked file with differing metadata",
                            )
                        )
                else:
                    # Type mismatch (file vs folder): preserve local file via conflict if file,
                    # or prefer remote folder cleanly.
                    if local.item_type == "file" and remote.item_type == "folder":
                        actions.append(
                            SyncAction(
                                ActionKind.CONFLICT_KEEP_BOTH,
                                rel_path,
                                "folder",
                                "type mismatch: local file vs remote folder",
                                local,
                                remote,
                            )
                        )
                    else:
                        # Local folder vs remote file: keep folder, save remote as conflict
                        actions.append(
                            SyncAction(
                                ActionKind.CONFLICT_KEEP_BOTH,
                                rel_path,
                                "file",
                                "type mismatch: local folder vs remote file",
                                local,
                                remote,
                            )
                        )
            continue

        # Case 2: Both deleted since baseline
        if local is None and remote is None:
            actions.append(
                SyncAction(
                    ActionKind.FORGET_BASELINE,
                    rel_path,
                    base.item_type,
                    "deleted on both sides",
                    None,
                    None,
                )
            )
            continue

        # Case 3: Deleted locally, still present remotely
        if local is None and remote is not None:
            if _remote_changed(remote, base):
                # Remote was modified after baseline — preserve it!
                kind = (
                    ActionKind.MKDIR_LOCAL if remote.item_type == "folder" else ActionKind.DOWNLOAD
                )
                actions.append(
                    SyncAction(
                        kind,
                        rel_path,
                        remote.item_type,
                        "deleted locally but modified remotely; preserving remote",
                        None,
                        remote,
                    )
                )
            elif delete_policy != "ignore" and not remote.is_app_library:
                # Do not delete top-level iCloud App Libraries from remote
                actions.append(
                    SyncAction(
                        ActionKind.DELETE_REMOTE,
                        rel_path,
                        remote.item_type,
                        "deleted locally",
                        None,
                        remote,
                    )
                )
            continue

        # Case 4: Deleted remotely, still present locally
        if remote is None and local is not None:
            if _local_changed(local, base, hash_fn):
                # Local was modified after baseline — preserve it!
                kind = ActionKind.MKDIR_REMOTE if local.item_type == "folder" else ActionKind.UPLOAD
                actions.append(
                    SyncAction(
                        kind,
                        rel_path,
                        local.item_type,
                        "deleted remotely but modified locally; preserving local",
                        local,
                        None,
                    )
                )
            elif delete_policy != "ignore":
                actions.append(
                    SyncAction(
                        ActionKind.DELETE_LOCAL,
                        rel_path,
                        local.item_type,
                        "deleted remotely",
                        local,
                        None,
                    )
                )
            continue

        # Case 5: Present on both sides AND in baseline
        assert local is not None and remote is not None
        l_changed = _local_changed(local, base, hash_fn)
        r_changed = _remote_changed(remote, base)

        if not l_changed and not r_changed:
            continue

        if l_changed and not r_changed:
            if local.item_type == "file" and remote.item_type == "file":
                actions.append(
                    SyncAction(
                        ActionKind.UPLOAD,
                        rel_path,
                        "file",
                        "modified locally",
                        local,
                        remote,
                    )
                )
            elif local.item_type != remote.item_type:
                actions.append(
                    SyncAction(
                        ActionKind.CONFLICT_KEEP_BOTH,
                        rel_path,
                        remote.item_type,
                        "local type changed",
                        local,
                        remote,
                    )
                )
            continue

        if r_changed and not l_changed:
            if local.item_type == "file" and remote.item_type == "file":
                actions.append(
                    SyncAction(
                        ActionKind.DOWNLOAD,
                        rel_path,
                        "file",
                        "modified remotely",
                        local,
                        remote,
                    )
                )
            elif local.item_type != remote.item_type:
                actions.append(
                    SyncAction(
                        ActionKind.CONFLICT_KEEP_BOTH,
                        rel_path,
                        remote.item_type,
                        "remote type changed",
                        local,
                        remote,
                    )
                )
            continue

        # Both changed -> conflict
        if local.item_type == "file" and remote.item_type == "file":
            actions.append(
                _resolve_file_conflict(
                    rel_path,
                    local,
                    remote,
                    conflict_policy,
                    "modified on both local and remote",
                )
            )
        else:
            actions.append(
                SyncAction(
                    ActionKind.CONFLICT_KEEP_BOTH,
                    rel_path,
                    remote.item_type,
                    "conflicting type change on both sides",
                    local,
                    remote,
                )
            )

    actions.sort(key=_action_sort_key)
    return actions


def _resolve_file_conflict(
    rel_path: str,
    local: LocalItem,
    remote: RemoteItem,
    policy: ConflictPolicy,
    reason: str,
) -> SyncAction:
    if policy == "prefer-local":
        return SyncAction(
            ActionKind.UPLOAD, rel_path, "file", f"{reason} (prefer-local)", local, remote
        )
    if policy == "prefer-remote":
        return SyncAction(
            ActionKind.DOWNLOAD, rel_path, "file", f"{reason} (prefer-remote)", local, remote
        )
    return SyncAction(
        ActionKind.CONFLICT_KEEP_BOTH, rel_path, "file", f"{reason} (keep-both)", local, remote
    )
