"""systemd --user service management for Omarchy / Linux."""

from __future__ import annotations

import os
import shutil
import subprocess
import sys
from pathlib import Path

SERVICE_NAME = "icloud-sync.service"


def get_user_unit_dir() -> Path:
    """Return ~/.config/systemd/user (respecting XDG_CONFIG_HOME)."""
    base = Path(os.environ.get("XDG_CONFIG_HOME") or (Path.home() / ".config"))
    return base / "systemd" / "user"


def get_unit_path() -> Path:
    """Return the path to the installed systemd user unit."""
    return get_user_unit_dir() / SERVICE_NAME


def resolve_exec_start() -> str:
    """Determine the best ExecStart command for the systemd user service."""
    binary = shutil.which("icloud-sync")
    if binary:
        return f"{binary} daemon"
    # Fall back to running directly inside the active venv/interpreter
    venv_bin = Path(sys.executable).parent / "icloud-sync"
    if venv_bin.exists():
        return f"{venv_bin} daemon"
    return f"{sys.executable} -m icloud_sync daemon"


def render_unit_file(exec_start: str | None = None) -> str:
    """Render the systemd user unit content."""
    cmd = exec_start or resolve_exec_start()
    return (
        "[Unit]\n"
        "Description=iCloud Drive Two-Way Sync Daemon\n"
        "After=network-online.target graphical-session.target\n"
        "Wants=network-online.target\n"
        "\n"
        "[Service]\n"
        "Type=simple\n"
        f"ExecStart={cmd}\n"
        "Restart=on-failure\n"
        "RestartSec=30\n"
        "Environment=PYTHONUNBUFFERED=1\n"
        "\n"
        "[Install]\n"
        "WantedBy=default.target\n"
    )


def _run_systemctl(*args: str, check: bool = True) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["systemctl", "--user", *args],
        text=True,
        capture_output=True,
        check=check,
    )


def install_service(*, enable: bool = True, exec_start: str | None = None) -> Path:
    """Write the systemd user unit and optionally enable + start it."""
    unit_path = get_unit_path()
    unit_path.parent.mkdir(parents=True, exist_ok=True)
    unit_path.write_text(render_unit_file(exec_start), encoding="utf-8")

    _run_systemctl("daemon-reload")
    if enable:
        _run_systemctl("enable", "--now", SERVICE_NAME)
    return unit_path


def uninstall_service() -> bool:
    """Disable, stop, and remove the systemd user unit."""
    unit_path = get_unit_path()
    _run_systemctl("disable", "--now", SERVICE_NAME, check=False)
    existed = unit_path.exists()
    if existed:
        unit_path.unlink()
    _run_systemctl("daemon-reload", check=False)
    return existed


def service_action(action: str) -> subprocess.CompletedProcess[str]:
    """Run start, stop, restart, or status on the user service."""
    return _run_systemctl(action, SERVICE_NAME, check=False)


def get_service_state() -> str:
    """Return a concise status string (active, inactive, failed, not-installed, unavailable)."""
    if not get_unit_path().exists():
        return "not-installed"
    if not shutil.which("systemctl"):
        return "unavailable"
    proc = _run_systemctl("is-active", SERVICE_NAME, check=False)
    state = (proc.stdout or "").strip()
    return state or "unknown"


def signal_service_sync() -> bool:
    """Send SIGUSR1 to the running user service to trigger an immediate sync."""
    if get_service_state() != "active":
        return False
    proc = _run_systemctl("kill", "-s", "SIGUSR1", SERVICE_NAME, check=False)
    return proc.returncode == 0


def tail_service_logs(*, lines: int = 50, follow: bool = False) -> int:
    """Display journalctl logs for the user service."""
    cmd = ["journalctl", "--user", "-u", SERVICE_NAME, "-n", str(lines), "--no-pager"]
    if follow:
        cmd.append("-f")
    proc = subprocess.run(cmd, check=False)
    return proc.returncode
