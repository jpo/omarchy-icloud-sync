"""Tests for CLI commands, 1Password integration, and systemd unit rendering."""

from __future__ import annotations

import subprocess
from pathlib import Path
from types import SimpleNamespace

import pytest
from typer.testing import CliRunner

from icloud_sync import cli, remote
from icloud_sync.cli import app
from icloud_sync.models import AuthRequiredError, ICloudSyncError, RemoteItem
from icloud_sync.state import StateStore
from icloud_sync.systemd import render_unit_file

runner = CliRunner()


def test_cli_version() -> None:
    res = runner.invoke(app, ["version"])
    assert res.exit_code == 0
    assert "icloud-sync" in res.stdout


def test_cli_init_and_status(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "config"))
    monkeypatch.setenv("XDG_STATE_HOME", str(tmp_path / "state"))

    cfg_path = tmp_path / "config" / "icloud-sync" / "config.toml"
    local_dir = tmp_path / "iCloud"

    res = runner.invoke(
        app,
        [
            "init",
            "--apple-id",
            "user@icloud.com",
            "--password-ref",
            "op://Personal/Apple ID/password",
            "--local-dir",
            str(local_dir),
            "--conflict-policy",
            "keep-both",
            "--delete-policy",
            "trash",
            "--poll-interval",
            "300",
            "--include-folder",
            "Documents",
        ],
    )
    assert res.exit_code == 0, res.stdout
    assert cfg_path.exists()
    assert local_dir.is_dir()

    status_res = runner.invoke(app, ["status"])
    assert status_res.exit_code == 0, status_res.stdout
    assert "user@icloud.com" in status_res.stdout
    assert "op://Personal/Apple ID/password" in status_res.stdout
    assert "Documents" in status_res.stdout


def test_cli_reauth_reads_1password_and_records_auth_time(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "config"))
    monkeypatch.setenv("XDG_STATE_HOME", str(tmp_path / "state"))

    local_dir = tmp_path / "iCloud"
    init_res = runner.invoke(
        app,
        [
            "init",
            "--apple-id",
            "user@icloud.com",
            "--password-ref",
            "op://Personal/Apple ID/password",
            "--local-dir",
            str(local_dir),
            "--conflict-policy",
            "keep-both",
            "--delete-policy",
            "trash",
            "--poll-interval",
            "300",
            "--include-folder",
            "",
        ],
    )
    assert init_res.exit_code == 0, init_res.stdout

    events: dict[str, object] = {
        "cleared": False,
        "signaled": False,
        "validated_code": None,
        "op_ref": None,
    }

    class FakeAPI:
        requires_2fa = True
        requires_2sa = False
        is_trusted_session = False

        def validate_2fa_code(self, code: str) -> bool:
            events["validated_code"] = code
            self.requires_2fa = False
            return code == "123456"

        def trust_session(self) -> bool:
            self.is_trusted_session = True
            return True

    class FakeAdapter:
        def __init__(self, _api: object) -> None:
            pass

        def list_dir(self, _path: str) -> list[object]:
            return [SimpleNamespace(rel_path="Documents")]

    def fake_op_read(ref: str) -> str:
        events["op_ref"] = ref
        return "secret-from-1password"

    monkeypatch.setattr(cli, "read_password_from_1password", fake_op_read)
    monkeypatch.setattr(cli, "clear_session_cache", lambda: events.__setitem__("cleared", True))
    monkeypatch.setattr(cli, "create_pyicloud_service", lambda *a, **kw: FakeAPI())
    monkeypatch.setattr(cli, "PyiCloudDriveAdapter", FakeAdapter)
    monkeypatch.setattr(
        cli,
        "signal_service_sync",
        lambda: events.__setitem__("signaled", True) or True,
    )

    reauth_res = runner.invoke(app, ["reauth"], input="123456\n")
    assert reauth_res.exit_code == 0, reauth_res.stdout
    assert events["op_ref"] == "op://Personal/Apple ID/password"
    assert events["cleared"] is True
    assert events["validated_code"] == "123456"
    assert events["signaled"] is True
    assert "Fetching password from 1Password" in reauth_res.stdout
    assert "Signaled running icloud-sync daemon" in reauth_res.stdout

    db_path = tmp_path / "state" / "icloud-sync" / "state.db"
    with StateStore(db_path) as state:
        assert state.get_last_auth_time() is not None

    status_res = runner.invoke(app, ["status"])
    assert status_res.exit_code == 0, status_res.stdout
    assert "Last auth refresh" in status_res.stdout
    assert "~30d left" in status_res.stdout


def test_read_password_from_1password(monkeypatch: pytest.MonkeyPatch) -> None:
    with pytest.raises(ICloudSyncError, match="op://"):
        remote.read_password_from_1password("not-a-secret-ref")

    seen_cmd: list[str] = []

    def fake_run(cmd: list[str], **_kwargs: object) -> subprocess.CompletedProcess[str]:
        seen_cmd.extend(cmd)
        return subprocess.CompletedProcess(cmd, 0, stdout="s3cr3t\n", stderr="")

    monkeypatch.setattr(remote.shutil, "which", lambda _name: "/usr/sbin/op")
    monkeypatch.setattr(remote.subprocess, "run", fake_run)

    pw = remote.read_password_from_1password("op://Personal/Apple ID/password")
    assert pw == "s3cr3t"
    assert seen_cmd == ["/usr/sbin/op", "read", "--no-newline", "op://Personal/Apple ID/password"]


def test_passwordless_connect_requires_cached_session(tmp_path: Path) -> None:
    with pytest.raises(AuthRequiredError, match="No cached iCloud session"):
        remote.create_pyicloud_service(
            "user@icloud.com",
            password=None,
            session_dir=tmp_path / "empty_session",
        )


def test_enforce_session_timeout_injects_default_and_is_idempotent() -> None:
    recorded: list[object] = []

    class DummySession:
        def request(self, *args: object, **kwargs: object) -> str:
            recorded.append(kwargs.get("timeout"))
            return "ok"

    api = SimpleNamespace(session=DummySession())
    remote.enforce_session_timeout(api, connect_timeout=10.0, read_timeout=30.0)  # type: ignore[arg-type]
    # Calling twice must not double-wrap
    remote.enforce_session_timeout(api, connect_timeout=99.0, read_timeout=99.0)  # type: ignore[arg-type]

    assert api.session.request("GET", "https://example.com") == "ok"
    assert api.session.request("GET", "https://example.com", timeout=5.0) == "ok"
    assert recorded == [(10.0, 30.0), 5.0]


def test_cli_du_sorts_and_displays_usage(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "config"))
    monkeypatch.setenv("XDG_STATE_HOME", str(tmp_path / "state"))

    runner.invoke(
        app,
        [
            "init",
            "--apple-id",
            "user@icloud.com",
            "--password-ref",
            "",
            "--local-dir",
            str(tmp_path / "iCloud"),
            "--conflict-policy",
            "keep-both",
            "--delete-policy",
            "trash",
            "--poll-interval",
            "300",
            "--include-folder",
            "",
        ],
    )

    fake_items = [
        RemoteItem(
            rel_path="Small",
            item_type="folder",
            remote_id="1",
            drivewsid="FOLDER::1",
            direct_children_count=2,
            file_count=5,
            asset_quota=1024 * 1024,
        ),
        RemoteItem(
            rel_path="Huge",
            item_type="folder",
            remote_id="2",
            drivewsid="FOLDER::2",
            direct_children_count=10,
            file_count=50000,
            asset_quota=5 * 1024 * 1024 * 1024,
        ),
    ]

    class FakeAdapter:
        @classmethod
        def connect(cls, _cfg: object) -> FakeAdapter:
            return cls()

        def list_dir(self, _path: str) -> list[RemoteItem]:
            return list(fake_items)

    monkeypatch.setattr(cli, "PyiCloudDriveAdapter", FakeAdapter)

    res = runner.invoke(app, ["du", "--sort", "files"])
    assert res.exit_code == 0, res.stdout
    assert "Huge" in res.stdout
    assert "50,000" in res.stdout
    assert "5.0 GiB" in res.stdout
    assert res.stdout.index("Huge") < res.stdout.index("Small")


def test_render_systemd_unit() -> None:
    unit = render_unit_file("/usr/local/bin/icloud-sync daemon")
    assert "ExecStart=/usr/local/bin/icloud-sync daemon" in unit
    assert "Restart=on-failure" in unit
    assert "WantedBy=default.target" in unit
