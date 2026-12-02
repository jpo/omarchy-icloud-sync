"""XDG-compliant configuration management for icloud-sync."""

from __future__ import annotations

import contextlib
import os
import tomllib
from dataclasses import dataclass, field
from pathlib import Path
from typing import Literal

import tomli_w

APP_NAME = "icloud-sync"

ConflictPolicy = Literal["keep-both", "prefer-local", "prefer-remote"]
DeletePolicy = Literal["trash", "delete", "ignore"]

VALID_CONFLICT_POLICIES: tuple[ConflictPolicy, ...] = (
    "keep-both",
    "prefer-local",
    "prefer-remote",
)
VALID_DELETE_POLICIES: tuple[DeletePolicy, ...] = ("trash", "delete", "ignore")

DEFAULT_IGNORE_PATTERNS: list[str] = [
    ".DS_Store",
    "Thumbs.db",
    "desktop.ini",
    "*.swp",
    "*.swo",
    "*~",
    ".git/**",
    "node_modules/**",
    ".venv/**",
    "venv/**",
    "__pycache__/**",
    "*.pyc",
    ".icloud-sync-*",
    ".icloudignore",
]


def get_config_dir() -> Path:
    """Return the XDG config directory for icloud-sync."""
    base = Path(os.environ.get("XDG_CONFIG_HOME") or (Path.home() / ".config"))
    return base / APP_NAME


def get_state_dir() -> Path:
    """Return the XDG state directory for icloud-sync."""
    base = Path(os.environ.get("XDG_STATE_HOME") or (Path.home() / ".local" / "state"))
    return base / APP_NAME


def get_config_path() -> Path:
    """Return the default config.toml path."""
    return get_config_dir() / "config.toml"


def get_state_db_path() -> Path:
    """Return the default SQLite state database path."""
    return get_state_dir() / "state.db"


def get_session_dir() -> Path:
    """Return the directory where pyicloud session cookies are stored."""
    return get_state_dir() / "session"


def get_lock_path() -> Path:
    """Return the path to the sync lock file."""
    return get_state_dir() / "sync.lock"


def ensure_private_dir(path: Path) -> Path:
    """Create directory with 0700 permissions for sensitive state/cookies."""
    path.mkdir(parents=True, exist_ok=True)
    with contextlib.suppress(OSError):
        os.chmod(path, 0o700)
    return path


@dataclass(slots=True)
class SyncConfig:
    """User configuration for icloud-sync."""

    apple_id: str = ""
    password_ref: str = ""  # Optional 1Password reference, e.g. "op://Personal/Apple ID/password"
    local_dir: Path = field(default_factory=lambda: Path.home() / "iCloud")
    poll_interval_seconds: int = 300
    debounce_seconds: int = 5
    conflict_policy: ConflictPolicy = "keep-both"
    delete_policy: DeletePolicy = "trash"
    include_folders: list[str] = field(default_factory=list)
    ignore_patterns: list[str] = field(default_factory=lambda: list(DEFAULT_IGNORE_PATTERNS))
    max_file_size_mb: int = 512
    scan_workers: int = 4
    scan_batch_size: int = 12
    transfer_workers: int = 4
    notify_on_auth_required: bool = True
    notify_on_conflict: bool = True
    notify_on_error: bool = True
    china_mainland: bool = False

    def validate(self) -> None:
        """Validate configuration values and raise ValueError on invalid settings."""
        if self.password_ref and not self.password_ref.startswith("op://"):
            raise ValueError(
                "password_ref must be a 1Password secret reference starting with 'op://' "
                "(never store a plaintext password in config.toml)."
            )
        if self.poll_interval_seconds < 30:
            raise ValueError(
                "poll_interval_seconds must be at least 30 seconds to avoid rate limits."
            )
        if self.debounce_seconds < 1:
            raise ValueError("debounce_seconds must be at least 1 second.")
        if self.conflict_policy not in VALID_CONFLICT_POLICIES:
            raise ValueError(
                f"Invalid conflict_policy {self.conflict_policy!r}; "
                f"expected one of {VALID_CONFLICT_POLICIES}."
            )
        if self.delete_policy not in VALID_DELETE_POLICIES:
            raise ValueError(
                f"Invalid delete_policy {self.delete_policy!r}; "
                f"expected one of {VALID_DELETE_POLICIES}."
            )
        if self.max_file_size_mb < 0:
            raise ValueError("max_file_size_mb must be >= 0 (0 means unlimited).")
        if not 1 <= self.scan_workers <= 16:
            raise ValueError("scan_workers must be between 1 and 16.")
        if not 1 <= self.scan_batch_size <= 50:
            raise ValueError("scan_batch_size must be between 1 and 50.")
        if not 1 <= self.transfer_workers <= 16:
            raise ValueError("transfer_workers must be between 1 and 16.")

    @property
    def max_file_size_bytes(self) -> int | None:
        """Return max file size in bytes, or None when unlimited."""
        if self.max_file_size_mb <= 0:
            return None
        return self.max_file_size_mb * 1024 * 1024

    def to_toml_dict(self) -> dict[str, object]:
        """Serialize configuration to a TOML-compatible dictionary."""
        return {
            "apple_id": self.apple_id,
            "password_ref": self.password_ref,
            "local_dir": str(self.local_dir),
            "poll_interval_seconds": self.poll_interval_seconds,
            "debounce_seconds": self.debounce_seconds,
            "conflict_policy": self.conflict_policy,
            "delete_policy": self.delete_policy,
            "include_folders": list(self.include_folders),
            "ignore_patterns": list(self.ignore_patterns),
            "max_file_size_mb": self.max_file_size_mb,
            "scan_workers": self.scan_workers,
            "scan_batch_size": self.scan_batch_size,
            "transfer_workers": self.transfer_workers,
            "notify_on_auth_required": self.notify_on_auth_required,
            "notify_on_conflict": self.notify_on_conflict,
            "notify_on_error": self.notify_on_error,
            "china_mainland": self.china_mainland,
        }

    @classmethod
    def from_toml_dict(cls, data: dict[str, object]) -> SyncConfig:
        """Parse a SyncConfig from a loaded TOML dictionary."""
        local_dir_raw = data.get("local_dir")
        local_dir = (
            Path(str(local_dir_raw)).expanduser() if local_dir_raw else Path.home() / "iCloud"
        )
        include_raw = data.get("include_folders", [])
        ignore_raw = data.get("ignore_patterns", DEFAULT_IGNORE_PATTERNS)

        cfg = cls(
            apple_id=str(data.get("apple_id", "")).strip(),
            password_ref=str(data.get("password_ref", "")).strip(),
            local_dir=local_dir,
            poll_interval_seconds=int(data.get("poll_interval_seconds", 300)),
            debounce_seconds=int(data.get("debounce_seconds", 5)),
            conflict_policy=str(data.get("conflict_policy", "keep-both")),  # type: ignore[arg-type]
            delete_policy=str(data.get("delete_policy", "trash")),  # type: ignore[arg-type]
            include_folders=[str(x).strip("/") for x in include_raw if str(x).strip("/")],  # type: ignore[union-attr]
            ignore_patterns=[str(x) for x in ignore_raw],  # type: ignore[union-attr]
            max_file_size_mb=int(data.get("max_file_size_mb", 512)),
            scan_workers=int(data.get("scan_workers", 4)),
            scan_batch_size=int(data.get("scan_batch_size", 12)),
            transfer_workers=int(data.get("transfer_workers", 4)),
            notify_on_auth_required=bool(data.get("notify_on_auth_required", True)),
            notify_on_conflict=bool(data.get("notify_on_conflict", True)),
            notify_on_error=bool(data.get("notify_on_error", True)),
            china_mainland=bool(data.get("china_mainland", False)),
        )
        cfg.validate()
        return cfg


def load_config(path: Path | None = None) -> SyncConfig:
    """Load configuration from TOML file."""
    cfg_path = path or get_config_path()
    if not cfg_path.exists():
        raise FileNotFoundError(
            f"Configuration not found at {cfg_path}. Run 'icloud-sync init' first."
        )
    with cfg_path.open("rb") as f:
        raw = tomllib.load(f)
    return SyncConfig.from_toml_dict(raw)


def save_config(config: SyncConfig, path: Path | None = None) -> Path:
    """Validate and save configuration to TOML file."""
    config.validate()
    cfg_path = path or get_config_path()
    cfg_path.parent.mkdir(parents=True, exist_ok=True)
    content = tomli_w.dumps(config.to_toml_dict())
    cfg_path.write_text(content, encoding="utf-8")
    with contextlib.suppress(OSError):
        os.chmod(cfg_path, 0o600)
    return cfg_path
