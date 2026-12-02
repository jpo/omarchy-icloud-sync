"""Shared data models and exceptions for icloud-sync."""

from __future__ import annotations

from dataclasses import dataclass, field
from enum import StrEnum
from pathlib import Path

from icloud_sync.state import ItemType


class ICloudSyncError(Exception):
    """Base exception for icloud-sync errors."""


class AuthRequiredError(ICloudSyncError):
    """Raised when iCloud authentication or 2FA re-verification is required."""


class SyncLockedError(ICloudSyncError):
    """Raised when another sync process already holds the sync lock."""


class RateLimitError(ICloudSyncError):
    """Raised when Apple rate-limits API requests."""


@dataclass(slots=True)
class LocalItem:
    """Snapshot of a file or directory on the local filesystem."""

    rel_path: str
    item_type: ItemType
    abs_path: Path
    size: int = 0
    mtime: float = 0.0


@dataclass(slots=True)
class RemoteItem:
    """Snapshot of a file or folder in iCloud Drive."""

    rel_path: str
    item_type: ItemType
    remote_id: str  # docwsid
    drivewsid: str
    etag: str | None = None
    size: int = 0
    mtime: float = 0.0
    zone: str = "com.apple.CloudDocs"
    is_app_library: bool = False
    direct_children_count: int | None = None
    file_count: int | None = None
    asset_quota: int | None = None


class ActionKind(StrEnum):
    """Ordered operation kinds emitted by the 3-way sync planner."""

    MKDIR_LOCAL = "mkdir_local"
    MKDIR_REMOTE = "mkdir_remote"
    DOWNLOAD = "download"
    UPLOAD = "upload"
    CONFLICT_KEEP_BOTH = "conflict_keep_both"
    DELETE_LOCAL = "delete_local"
    DELETE_REMOTE = "delete_remote"
    RECORD_ONLY = "record_only"
    FORGET_BASELINE = "forget_baseline"


@dataclass(slots=True)
class SyncAction:
    """A single planned synchronization operation."""

    kind: ActionKind
    rel_path: str
    item_type: ItemType
    reason: str
    local_item: LocalItem | None = None
    remote_item: RemoteItem | None = None


@dataclass(slots=True)
class SyncResult:
    """Outcome summary for a sync run."""

    dry_run: bool = False
    actions_planned: list[SyncAction] = field(default_factory=list)
    uploaded: list[str] = field(default_factory=list)
    downloaded: list[str] = field(default_factory=list)
    mkdir_local: list[str] = field(default_factory=list)
    mkdir_remote: list[str] = field(default_factory=list)
    deleted_local: list[str] = field(default_factory=list)
    deleted_remote: list[str] = field(default_factory=list)
    conflicts: list[tuple[str, str]] = field(default_factory=list)  # (original_path, conflict_copy)
    skipped: list[tuple[str, str]] = field(default_factory=list)  # (rel_path, reason)
    errors: list[tuple[str, str]] = field(default_factory=list)  # (rel_path, error_msg)

    @property
    def has_changes(self) -> bool:
        return bool(
            self.uploaded
            or self.downloaded
            or self.mkdir_local
            or self.mkdir_remote
            or self.deleted_local
            or self.deleted_remote
            or self.conflicts
        )
