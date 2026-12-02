"""Tests for configuration loading/saving and path filtering."""

from __future__ import annotations

from pathlib import Path

import pytest

from icloud_sync.config import SyncConfig, load_config, save_config
from icloud_sync.ignore import PathFilter


def test_config_roundtrip(tmp_path: Path) -> None:
    cfg_path = tmp_path / "config.toml"
    cfg = SyncConfig(
        apple_id="alice@icloud.com",
        password_ref="op://Personal/Apple ID/password",
        local_dir=tmp_path / "iCloud",
        poll_interval_seconds=180,
        debounce_seconds=4,
        conflict_policy="prefer-local",
        delete_policy="trash",
        include_folders=["Documents", "Notes/Work"],
        max_file_size_mb=256,
    )
    save_config(cfg, cfg_path)
    loaded = load_config(cfg_path)

    assert loaded.apple_id == "alice@icloud.com"
    assert loaded.password_ref == "op://Personal/Apple ID/password"
    assert loaded.local_dir == tmp_path / "iCloud"
    assert loaded.poll_interval_seconds == 180
    assert loaded.debounce_seconds == 4
    assert loaded.conflict_policy == "prefer-local"
    assert loaded.delete_policy == "trash"
    assert loaded.include_folders == ["Documents", "Notes/Work"]
    assert loaded.max_file_size_mb == 256


def test_config_validation_rejects_bad_values() -> None:
    with pytest.raises(ValueError, match="password_ref"):
        SyncConfig(password_ref="plaintext-password").validate()

    with pytest.raises(ValueError, match="poll_interval_seconds"):
        SyncConfig(poll_interval_seconds=5).validate()

    with pytest.raises(ValueError, match="conflict_policy"):
        SyncConfig(conflict_policy="bogus").validate()  # type: ignore[arg-type]

    with pytest.raises(ValueError, match="delete_policy"):
        SyncConfig(delete_policy="nuke").validate()  # type: ignore[arg-type]


def test_path_filter_ignore_and_include(tmp_path: Path) -> None:
    (tmp_path / ".icloudignore").write_text(
        "# comment\n*.log\nsecret/private.txt\n", encoding="utf-8"
    )

    pf = PathFilter.from_local_dir(
        tmp_path,
        ignore_patterns=[".DS_Store", "*.swp", ".git/**"],
        include_folders=["Documents/Work"],
    )

    # Ancestor folder is allowed for traversal, sibling folder is excluded
    assert pf.should_sync("Documents", is_dir=True) is True
    assert pf.should_sync("Documents/Work", is_dir=True) is True
    assert pf.should_sync("Documents/Work/spec.md", is_dir=False) is True
    assert pf.should_sync("Photos", is_dir=True) is False
    assert pf.should_sync("Documents/Personal", is_dir=True) is False

    # Ignore rules apply inside included folders
    assert pf.should_sync("Documents/Work/.DS_Store", is_dir=False) is False
    assert pf.should_sync("Documents/Work/debug.log", is_dir=False) is False
    assert pf.should_sync("Documents/Work/.git/HEAD", is_dir=False) is False
    assert pf.should_sync("Documents/Work/.icloud-sync-tmp-abc", is_dir=False) is False


def test_path_filter_relative_pattern() -> None:
    pf = PathFilter(ignore_patterns=["cache/*.tmp", "node_modules/**"])
    assert pf.is_ignored("cache/a.tmp") is True
    assert pf.is_ignored("other/a.tmp") is False
    assert pf.is_ignored("app/node_modules/pkg/index.js") is True
