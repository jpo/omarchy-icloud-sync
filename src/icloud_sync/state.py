"""SQLite state store tracking the 3-way sync baseline and run metadata."""

from __future__ import annotations

import sqlite3
import time
from dataclasses import dataclass
from pathlib import Path
from typing import Literal

ItemType = Literal["file", "folder"]


@dataclass(slots=True)
class SyncRecord:
    """Baseline metadata for a single synced path."""

    rel_path: str
    item_type: ItemType
    remote_id: str | None = None
    remote_drivewsid: str | None = None
    remote_etag: str | None = None
    remote_mtime: float | None = None
    remote_size: int | None = None
    local_mtime: float | None = None
    local_size: int | None = None
    local_sha256: str | None = None
    last_synced_at: float = 0.0


@dataclass(slots=True)
class SyncRunInfo:
    """Summary of the most recent sync run."""

    started_at: float
    finished_at: float
    status: str  # "ok" | "auth_required" | "error"
    uploaded: int = 0
    downloaded: int = 0
    deleted_local: int = 0
    deleted_remote: int = 0
    conflicts: int = 0
    errors: int = 0
    message: str = ""


@dataclass(slots=True)
class FolderFingerprint:
    """Server-side folder stats cached for fast incremental subtree skipping."""

    rel_path: str
    drivewsid: str
    etag: str | None = None
    direct_children_count: int | None = None
    file_count: int | None = None
    asset_quota: int | None = None
    cached_at: float = 0.0


SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS items (
    rel_path TEXT PRIMARY KEY,
    item_type TEXT NOT NULL,
    remote_id TEXT,
    remote_drivewsid TEXT,
    remote_etag TEXT,
    remote_mtime REAL,
    remote_size INTEGER,
    local_mtime REAL,
    local_size INTEGER,
    local_sha256 TEXT,
    last_synced_at REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    started_at REAL NOT NULL,
    finished_at REAL NOT NULL,
    status TEXT NOT NULL,
    uploaded INTEGER NOT NULL DEFAULT 0,
    downloaded INTEGER NOT NULL DEFAULT 0,
    deleted_local INTEGER NOT NULL DEFAULT 0,
    deleted_remote INTEGER NOT NULL DEFAULT 0,
    conflicts INTEGER NOT NULL DEFAULT 0,
    errors INTEGER NOT NULL DEFAULT 0,
    message TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS folder_cache (
    rel_path TEXT PRIMARY KEY,
    drivewsid TEXT NOT NULL,
    etag TEXT,
    direct_children_count INTEGER,
    file_count INTEGER,
    asset_quota INTEGER,
    cached_at REAL NOT NULL
);
"""


class StateStore:
    """SQLite-backed baseline store for 3-way sync state."""

    def __init__(self, db_path: Path) -> None:
        self.db_path = db_path
        db_path.parent.mkdir(parents=True, exist_ok=True)
        self._conn = sqlite3.connect(db_path, timeout=30.0)
        self._conn.row_factory = sqlite3.Row
        self._conn.execute("PRAGMA journal_mode=WAL;")
        self._conn.execute("PRAGMA synchronous=NORMAL;")
        self._conn.executescript(SCHEMA_SQL)
        self._conn.commit()

    def close(self) -> None:
        self._conn.close()

    def __enter__(self) -> StateStore:
        return self

    def __exit__(self, *args: object) -> None:
        self.close()

    def get_all(self) -> dict[str, SyncRecord]:
        """Return all tracked baseline items keyed by normalized rel_path."""
        rows = self._conn.execute("SELECT * FROM items").fetchall()
        return {
            row["rel_path"]: SyncRecord(
                rel_path=row["rel_path"],
                item_type=row["item_type"],
                remote_id=row["remote_id"],
                remote_drivewsid=row["remote_drivewsid"],
                remote_etag=row["remote_etag"],
                remote_mtime=row["remote_mtime"],
                remote_size=row["remote_size"],
                local_mtime=row["local_mtime"],
                local_size=row["local_size"],
                local_sha256=row["local_sha256"],
                last_synced_at=row["last_synced_at"],
            )
            for row in rows
        }

    def upsert(self, record: SyncRecord) -> None:
        """Insert or update a single baseline record immediately."""
        now = record.last_synced_at or time.time()
        self._conn.execute(
            """
            INSERT INTO items (
                rel_path, item_type, remote_id, remote_drivewsid, remote_etag,
                remote_mtime, remote_size, local_mtime, local_size, local_sha256,
                last_synced_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(rel_path) DO UPDATE SET
                item_type=excluded.item_type,
                remote_id=excluded.remote_id,
                remote_drivewsid=excluded.remote_drivewsid,
                remote_etag=excluded.remote_etag,
                remote_mtime=excluded.remote_mtime,
                remote_size=excluded.remote_size,
                local_mtime=excluded.local_mtime,
                local_size=excluded.local_size,
                local_sha256=excluded.local_sha256,
                last_synced_at=excluded.last_synced_at
            """,
            (
                record.rel_path,
                record.item_type,
                record.remote_id,
                record.remote_drivewsid,
                record.remote_etag,
                record.remote_mtime,
                record.remote_size,
                record.local_mtime,
                record.local_size,
                record.local_sha256,
                now,
            ),
        )
        self._conn.commit()

    def delete(self, rel_path: str) -> None:
        """Remove a path from the baseline."""
        self._conn.execute("DELETE FROM items WHERE rel_path = ?", (rel_path,))
        self._conn.commit()

    def count_items(self) -> tuple[int, int]:
        """Return (file_count, folder_count) currently tracked."""
        row = self._conn.execute(
            """
            SELECT
                COALESCE(SUM(CASE WHEN item_type = 'file' THEN 1 ELSE 0 END), 0) AS files,
                COALESCE(SUM(CASE WHEN item_type = 'folder' THEN 1 ELSE 0 END), 0) AS folders
            FROM items
            """
        ).fetchone()
        return int(row["files"]), int(row["folders"])

    def record_run(self, run: SyncRunInfo) -> None:
        """Persist a sync run summary and retain the latest 100 runs."""
        self._conn.execute(
            """
            INSERT INTO runs (
                started_at, finished_at, status, uploaded, downloaded,
                deleted_local, deleted_remote, conflicts, errors, message
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            """,
            (
                run.started_at,
                run.finished_at,
                run.status,
                run.uploaded,
                run.downloaded,
                run.deleted_local,
                run.deleted_remote,
                run.conflicts,
                run.errors,
                run.message,
            ),
        )
        self._conn.execute(
            "DELETE FROM runs WHERE id NOT IN (SELECT id FROM runs ORDER BY id DESC LIMIT 100)"
        )
        self._conn.commit()

    def get_last_run(self) -> SyncRunInfo | None:
        """Return the most recent recorded sync run, or None."""
        row = self._conn.execute("SELECT * FROM runs ORDER BY id DESC LIMIT 1").fetchone()
        if row is None:
            return None
        return SyncRunInfo(
            started_at=row["started_at"],
            finished_at=row["finished_at"],
            status=row["status"],
            uploaded=row["uploaded"],
            downloaded=row["downloaded"],
            deleted_local=row["deleted_local"],
            deleted_remote=row["deleted_remote"],
            conflicts=row["conflicts"],
            errors=row["errors"],
            message=row["message"],
        )

    def set_meta(self, key: str, value: str) -> None:
        """Persist a key-value metadata entry."""
        self._conn.execute(
            """
            INSERT INTO meta (key, value) VALUES (?, ?)
            ON CONFLICT(key) DO UPDATE SET value = excluded.value
            """,
            (key, value),
        )
        self._conn.commit()

    def get_meta(self, key: str) -> str | None:
        """Read a metadata entry by key, or None if absent."""
        row = self._conn.execute("SELECT value FROM meta WHERE key = ?", (key,)).fetchone()
        return str(row["value"]) if row is not None else None

    def delete_meta(self, key: str) -> None:
        """Delete a metadata entry if present."""
        self._conn.execute("DELETE FROM meta WHERE key = ?", (key,))
        self._conn.commit()

    def record_auth_time(self, ts: float | None = None) -> float:
        """Record the timestamp of the most recent interactive auth / 2FA refresh."""
        value = ts if ts is not None else time.time()
        self.set_meta("last_auth_at", f"{value:.3f}")
        return value

    def get_last_auth_time(self) -> float | None:
        """Return the Unix timestamp of the last recorded auth refresh, or None."""
        raw = self.get_meta("last_auth_at")
        if raw is None:
            return None
        try:
            return float(raw)
        except ValueError:
            return None

    def record_full_scan_time(self, ts: float | None = None) -> float:
        """Record the timestamp of the most recent full remote scan."""
        value = ts if ts is not None else time.time()
        self.set_meta("last_full_scan_at", f"{value:.3f}")
        return value

    def get_last_full_scan_time(self) -> float | None:
        """Return the Unix timestamp of the last full remote scan, or None."""
        raw = self.get_meta("last_full_scan_at")
        if raw is None:
            return None
        try:
            return float(raw)
        except ValueError:
            return None

    def get_folder_cache(self) -> dict[str, FolderFingerprint]:
        """Return all cached folder fingerprints keyed by rel_path."""
        rows = self._conn.execute("SELECT * FROM folder_cache").fetchall()
        return {
            row["rel_path"]: FolderFingerprint(
                rel_path=row["rel_path"],
                drivewsid=row["drivewsid"],
                etag=row["etag"],
                direct_children_count=row["direct_children_count"],
                file_count=row["file_count"],
                asset_quota=row["asset_quota"],
                cached_at=row["cached_at"],
            )
            for row in rows
        }

    def save_folder_cache(self, fingerprints: list[FolderFingerprint]) -> None:
        """Upsert folder fingerprints in a single transaction."""
        now = time.time()
        self._conn.executemany(
            """
            INSERT INTO folder_cache (
                rel_path, drivewsid, etag, direct_children_count,
                file_count, asset_quota, cached_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?)
            ON CONFLICT(rel_path) DO UPDATE SET
                drivewsid=excluded.drivewsid,
                etag=excluded.etag,
                direct_children_count=excluded.direct_children_count,
                file_count=excluded.file_count,
                asset_quota=excluded.asset_quota,
                cached_at=excluded.cached_at
            """,
            [
                (
                    fp.rel_path,
                    fp.drivewsid,
                    fp.etag,
                    fp.direct_children_count,
                    fp.file_count,
                    fp.asset_quota,
                    fp.cached_at or now,
                )
                for fp in fingerprints
            ],
        )
        self._conn.commit()

    def invalidate_folder_cache(self, rel_paths: set[str]) -> None:
        """Remove specific folders and all their ancestor folders from folder_cache."""
        if not rel_paths:
            return
        to_delete: set[str] = set()
        for rel in rel_paths:
            parts = rel.strip("/").split("/")
            for i in range(1, len(parts) + 1):
                to_delete.add("/".join(parts[:i]))
        self._conn.executemany(
            "DELETE FROM folder_cache WHERE rel_path = ?",
            [(p,) for p in to_delete],
        )
        self._conn.commit()

    def prune_folder_cache(self, valid_folder_paths: set[str]) -> None:
        """Remove cached folder entries that no longer exist."""
        existing = {
            row["rel_path"]
            for row in self._conn.execute("SELECT rel_path FROM folder_cache").fetchall()
        }
        stale = existing - valid_folder_paths
        if stale:
            self._conn.executemany(
                "DELETE FROM folder_cache WHERE rel_path = ?",
                [(p,) for p in stale],
            )
            self._conn.commit()
