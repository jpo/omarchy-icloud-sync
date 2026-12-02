"""Command-line interface for icloud-sync."""

from __future__ import annotations

import contextlib
import getpass
import logging
import sys
import time
from datetime import datetime
from pathlib import Path
from typing import Annotated

import typer
from rich.console import Console
from rich.progress import (
    BarColumn,
    MofNCompleteColumn,
    Progress,
    SpinnerColumn,
    TaskID,
    TextColumn,
    TimeElapsedColumn,
)
from rich.table import Table

from icloud_sync import __version__
from icloud_sync.config import (
    VALID_CONFLICT_POLICIES,
    VALID_DELETE_POLICIES,
    SyncConfig,
    get_config_path,
    get_session_dir,
    get_state_db_path,
    load_config,
    save_config,
)
from icloud_sync.daemon import SyncDaemon
from icloud_sync.engine import SyncEngine, SyncProgress, acquire_sync_lock
from icloud_sync.models import AuthRequiredError, ICloudSyncError, SyncAction, SyncLockedError
from icloud_sync.remote import (
    PyiCloudDriveAdapter,
    clear_session_cache,
    create_pyicloud_service,
    has_cached_session,
    is_1password_available,
    read_password_from_1password,
)
from icloud_sync.state import StateStore
from icloud_sync.systemd import (
    get_service_state,
    get_unit_path,
    install_service,
    service_action,
    signal_service_sync,
    tail_service_logs,
    uninstall_service,
)

app = typer.Typer(
    name="icloud-sync",
    help="Two-way iCloud Drive sync CLI and systemd daemon for Linux.",
    no_args_is_help=True,
)
service_app = typer.Typer(
    name="service",
    help="Manage the systemd --user background sync daemon.",
    no_args_is_help=True,
)
app.add_typer(service_app, name="service")

console = Console()


def _configure_logging(verbose: bool) -> None:
    level = logging.DEBUG if verbose else logging.INFO
    logging.basicConfig(
        level=level,
        format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
        datefmt="%Y-%m-%d %H:%M:%S",
    )
    if not verbose:
        logging.getLogger("urllib3").setLevel(logging.WARNING)
        logging.getLogger("pyicloud").setLevel(logging.WARNING)
        logging.getLogger("watchdog").setLevel(logging.WARNING)


def _format_size(num_bytes: int) -> str:
    value = float(num_bytes)
    for unit in ("B", "KiB", "MiB", "GiB", "TiB"):
        if value < 1024.0 or unit == "TiB":
            return f"{int(value)} {unit}" if unit == "B" else f"{value:.1f} {unit}"
        value /= 1024.0
    return f"{num_bytes} B"


def _format_ts(ts: float) -> str:
    if ts <= 0:
        return "-"
    return datetime.fromtimestamp(ts).strftime("%Y-%m-%d %H:%M:%S")


def _load_config_or_exit(config_path: Path | None = None) -> SyncConfig:
    try:
        return load_config(config_path)
    except (FileNotFoundError, ValueError) as exc:
        console.print(f"[red]Error:[/red] {exc}")
        raise typer.Exit(code=1) from exc


@app.command()
def version() -> None:
    """Print icloud-sync version."""
    console.print(f"icloud-sync {__version__}")


@app.command()
def init(
    apple_id: Annotated[str | None, typer.Option(help="Apple ID email address")] = None,
    password_ref: Annotated[
        str | None,
        typer.Option(
            help=(
                "1Password secret reference, e.g. 'op://Personal/Apple ID/password' "
                "(blank to prompt)"
            )
        ),
    ] = None,
    local_dir: Annotated[Path | None, typer.Option(help="Local sync folder")] = None,
    conflict_policy: Annotated[
        str | None,
        typer.Option(help=f"Conflict policy ({', '.join(VALID_CONFLICT_POLICIES)})"),
    ] = None,
    delete_policy: Annotated[
        str | None,
        typer.Option(help=f"Delete policy ({', '.join(VALID_DELETE_POLICIES)})"),
    ] = None,
    poll_interval: Annotated[
        int | None, typer.Option(help="Remote poll interval in seconds")
    ] = None,
    include_folder: Annotated[
        list[str] | None,
        typer.Option(help="Restrict sync to specific top-level folder(s); repeatable"),
    ] = None,
    config_path: Annotated[Path | None, typer.Option("--config", help="Custom config path")] = None,
) -> None:
    """Create or update the icloud-sync configuration file."""
    cfg_path = config_path or get_config_path()
    existing = SyncConfig()
    if cfg_path.exists():
        with contextlib.suppress(ValueError):
            existing = load_config(cfg_path)

    final_apple_id = (
        apple_id
        if apple_id is not None
        else typer.prompt("Apple ID (email)", default=existing.apple_id or "")
    ).strip()

    final_password_ref = (
        password_ref
        if password_ref is not None
        else typer.prompt(
            "1Password secret reference (e.g. op://Personal/Apple ID/password, blank to prompt)",
            default=existing.password_ref or "",
        )
    ).strip()

    final_local_dir = (
        local_dir.expanduser()
        if local_dir is not None
        else Path(
            typer.prompt("Local sync directory", default=str(existing.local_dir))
        ).expanduser()
    )

    final_conflict = conflict_policy or typer.prompt(
        f"Conflict policy ({'/'.join(VALID_CONFLICT_POLICIES)})",
        default=existing.conflict_policy,
    )
    final_delete = delete_policy or typer.prompt(
        f"Delete policy ({'/'.join(VALID_DELETE_POLICIES)})",
        default=existing.delete_policy,
    )
    final_poll = (
        poll_interval
        if poll_interval is not None
        else int(
            typer.prompt("Remote poll interval (seconds)", default=existing.poll_interval_seconds)
        )
    )

    if include_folder is not None:
        final_include = [f.strip().strip("/") for f in include_folder if f.strip().strip("/")]
    else:
        default_inc = ",".join(existing.include_folders)
        raw_inc = typer.prompt(
            "Include only specific folders (comma-separated, blank for all)",
            default=default_inc,
        )
        final_include = [f.strip().strip("/") for f in raw_inc.split(",") if f.strip().strip("/")]

    cfg = SyncConfig(
        apple_id=final_apple_id,
        password_ref=final_password_ref,
        local_dir=final_local_dir,
        poll_interval_seconds=final_poll,
        debounce_seconds=existing.debounce_seconds,
        conflict_policy=final_conflict,  # type: ignore[arg-type]
        delete_policy=final_delete,  # type: ignore[arg-type]
        include_folders=final_include,
        ignore_patterns=existing.ignore_patterns,
        max_file_size_mb=existing.max_file_size_mb,
        notify_on_auth_required=existing.notify_on_auth_required,
        notify_on_conflict=existing.notify_on_conflict,
        notify_on_error=existing.notify_on_error,
        china_mainland=existing.china_mainland,
    )

    try:
        saved = save_config(cfg, cfg_path)
    except ValueError as exc:
        console.print(f"[red]Invalid configuration:[/red] {exc}")
        raise typer.Exit(code=1) from exc

    cfg.local_dir.mkdir(parents=True, exist_ok=True)
    console.print(f"[green]Saved configuration to[/green] {saved}")
    console.print(
        "Next step: run [bold]icloud-sync login[/bold] to authenticate with Apple ID + 2FA."
    )


def _perform_login(
    cfg: SyncConfig,
    *,
    refresh: bool = False,
    prompt_password: bool = False,
    password_stdin: bool = False,
) -> None:
    if not cfg.apple_id:
        console.print("[red]Error:[/red] apple_id is empty. Run 'icloud-sync init' first.")
        raise typer.Exit(code=1)

    password: str | None = None
    if password_stdin:
        password = sys.stdin.readline().rstrip("\r\n")
    elif not prompt_password and cfg.password_ref:
        console.print(f"Fetching password from 1Password ([bold]{cfg.password_ref}[/bold])...")
        try:
            password = read_password_from_1password(cfg.password_ref)
        except ICloudSyncError as exc:
            console.print(f"[red]Error:[/red] {exc}")
            raise typer.Exit(code=1) from exc

    if not password:
        password = getpass.getpass(f"Apple ID password for {cfg.apple_id}: ")

    if not password:
        console.print("[red]Error:[/red] Password cannot be empty.")
        raise typer.Exit(code=1)

    if refresh:
        clear_session_cache()
        console.print("Cleared cached session cookies to force a fresh 2FA trust window.")

    console.print(f"Authenticating [bold]{cfg.apple_id}[/bold] with iCloud...")
    try:
        api = create_pyicloud_service(
            cfg.apple_id,
            password=password,
            china_mainland=cfg.china_mainland,
            pause_2fa=False,
        )
    except ICloudSyncError as exc:
        console.print(f"[red]Authentication failed:[/red] {exc}")
        raise typer.Exit(code=1) from exc

    if api.requires_2fa:
        console.print("[yellow]Two-Factor Authentication required.[/yellow]")
        code = typer.prompt("Enter the 6-digit code sent to your trusted Apple device").strip()
        if not api.validate_2fa_code(code):
            console.print("[red]Invalid 2FA verification code.[/red]")
            raise typer.Exit(code=1)
        if not api.is_trusted_session:
            console.print("Trusting this session so 2FA isn't prompted on every sync...")
            if not api.trust_session():
                console.print(
                    "[yellow]Warning:[/yellow] Could not mark session as trusted. "
                    "You may be prompted for 2FA again sooner."
                )
    elif api.requires_2sa:
        console.print("[yellow]Two-Step Authentication required.[/yellow]")
        devices = api.trusted_devices
        for idx, dev in enumerate(devices):
            label = dev.get("deviceName") or f"SMS to {dev.get('phoneNumber')}"
            console.print(f"  [{idx}] {label}")
        chosen = int(typer.prompt("Select trusted device index", default=0))
        device = devices[chosen]
        if not api.send_verification_code(device):
            console.print("[red]Failed to send verification code.[/red]")
            raise typer.Exit(code=1)
        code = typer.prompt("Enter verification code").strip()
        if not api.validate_verification_code(device, code):
            console.print("[red]Failed to verify code.[/red]")
            raise typer.Exit(code=1)

    # Verify Drive access immediately (password is never stored locally)
    try:
        adapter = PyiCloudDriveAdapter(api)
        top_items = adapter.list_dir("")
        with StateStore(get_state_db_path()) as state:
            state.record_auth_time()
        console.print(
            "[green]Login successful![/green] Connected to iCloud Drive "
            f"({len(top_items)} top-level items)."
        )
    except Exception as exc:
        console.print(
            f"[yellow]Logged in, but iCloud Drive check failed:[/yellow] {exc}\n"
            "Make sure 'Access iCloud Data on the Web' is enabled in your Apple Account settings."
        )
        raise typer.Exit(code=1) from exc

    if signal_service_sync():
        console.print("[green]Signaled running icloud-sync daemon to resume syncing.[/green]")


@app.command()
def login(
    refresh: Annotated[
        bool,
        typer.Option(
            "--refresh",
            "-r",
            help="Clear cached cookies and force a fresh 2FA session",
        ),
    ] = False,
    prompt_password: Annotated[
        bool,
        typer.Option("--prompt-password", help="Prompt for password instead of using 1Password"),
    ] = False,
    config_path: Annotated[Path | None, typer.Option("--config", help="Custom config path")] = None,
    password_stdin: Annotated[bool, typer.Option(help="Read Apple ID password from stdin")] = False,
) -> None:
    """Authenticate with Apple ID + 2FA (via 1Password or prompt) and cache the trusted session."""
    cfg = _load_config_or_exit(config_path)
    _perform_login(
        cfg,
        refresh=refresh,
        prompt_password=prompt_password,
        password_stdin=password_stdin,
    )


@app.command()
def reauth(
    prompt_password: Annotated[
        bool,
        typer.Option("--prompt-password", help="Prompt for password instead of using 1Password"),
    ] = False,
    config_path: Annotated[Path | None, typer.Option("--config", help="Custom config path")] = None,
) -> None:
    """Refresh iCloud 2FA authentication (~every 30 days) using 1Password or prompt."""
    cfg = _load_config_or_exit(config_path)
    _perform_login(
        cfg,
        refresh=True,
        prompt_password=prompt_password,
        password_stdin=False,
    )


@app.command()
def logout() -> None:
    """Clear cached iCloud session cookies."""
    clear_session_cache()
    db_path = get_state_db_path()
    if db_path.exists():
        with StateStore(db_path) as state:
            state.delete_meta("last_auth_at")
    console.print(f"Cleared session cache at {get_session_dir()}")


@app.command("ls")
def list_remote(
    path: Annotated[str, typer.Argument(help="Remote iCloud Drive path")] = "",
    config_path: Annotated[Path | None, typer.Option("--config", help="Custom config path")] = None,
    verbose: Annotated[bool, typer.Option("--verbose", "-v")] = False,
) -> None:
    """List files and folders in remote iCloud Drive."""
    _configure_logging(verbose)
    cfg = _load_config_or_exit(config_path)
    try:
        adapter = PyiCloudDriveAdapter.connect(cfg)
        items = adapter.list_dir(path)
    except (AuthRequiredError, ICloudSyncError, FileNotFoundError) as exc:
        console.print(f"[red]Error:[/red] {exc}")
        raise typer.Exit(code=1) from exc

    table = Table(title=f"iCloud Drive: /{path.strip('/')}")
    table.add_column("Type", style="cyan", width=8)
    table.add_column("Size", justify="right", width=10)
    table.add_column("Modified", width=20)
    table.add_column("Name", style="bold")

    for item in items:
        kind = "app" if item.is_app_library else item.item_type
        size_str = "-" if item.item_type == "folder" else _format_size(item.size)
        name = item.rel_path.rsplit("/", 1)[-1]
        table.add_row(kind, size_str, _format_ts(item.mtime), name)

    console.print(table)


@app.command("du")
def disk_usage(
    path: Annotated[str, typer.Argument(help="Remote iCloud Drive folder path")] = "",
    sort_by: Annotated[
        str, typer.Option("--sort", "-s", help="Sort by 'size', 'files', or 'name'")
    ] = "size",
    limit: Annotated[
        int, typer.Option("--limit", "-n", help="Maximum rows to display (0 = all)")
    ] = 30,
    config_path: Annotated[Path | None, typer.Option("--config", help="Custom config path")] = None,
    verbose: Annotated[bool, typer.Option("--verbose", "-v")] = False,
) -> None:
    """Show server-side file counts and storage usage for a remote iCloud Drive folder."""
    _configure_logging(verbose)
    if sort_by not in ("size", "files", "name"):
        console.print("[red]Error:[/red] --sort must be one of 'size', 'files', or 'name'.")
        raise typer.Exit(code=1)

    cfg = _load_config_or_exit(config_path)
    try:
        adapter = PyiCloudDriveAdapter.connect(cfg)
        items = adapter.list_dir(path)
    except (AuthRequiredError, ICloudSyncError, FileNotFoundError) as exc:
        console.print(f"[red]Error:[/red] {exc}")
        raise typer.Exit(code=1) from exc

    def _item_bytes(item: object) -> int:
        from icloud_sync.models import RemoteItem

        assert isinstance(item, RemoteItem)
        if item.item_type == "folder":
            return item.asset_quota or 0
        return item.size

    def _item_files(item: object) -> int:
        from icloud_sync.models import RemoteItem

        assert isinstance(item, RemoteItem)
        if item.item_type == "folder":
            return item.file_count if item.file_count is not None else 0
        return 1

    if sort_by == "size":
        items.sort(key=lambda i: (-_item_bytes(i), -_item_files(i), i.rel_path.lower()))
    elif sort_by == "files":
        items.sort(key=lambda i: (-_item_files(i), -_item_bytes(i), i.rel_path.lower()))
    else:
        items.sort(key=lambda i: i.rel_path.lower())

    total_bytes = sum(_item_bytes(i) for i in items)
    total_files = sum(_item_files(i) for i in items)
    shown = items[:limit] if limit > 0 else items

    table = Table(title=f"iCloud Drive Usage: /{path.strip('/')}")
    table.add_column("Type", style="cyan", width=8)
    table.add_column("Files", justify="right", width=10)
    table.add_column("Direct", justify="right", width=8)
    table.add_column("Size", justify="right", width=11)
    table.add_column("Name", style="bold")

    for item in shown:
        kind = "app" if item.is_app_library else item.item_type
        files_str = (
            "-"
            if (item.item_type == "folder" and item.file_count is None)
            else f"{_item_files(item):,}"
        )
        direct_str = (
            "-" if item.direct_children_count is None else f"{item.direct_children_count:,}"
        )
        size_str = (
            "-"
            if (item.item_type == "folder" and item.asset_quota is None)
            else _format_size(_item_bytes(item))
        )
        name = item.rel_path.rsplit("/", 1)[-1]
        table.add_row(kind, files_str, direct_str, size_str, name)

    console.print(table)
    truncated = f" (showing top {len(shown)} of {len(items)})" if len(shown) < len(items) else ""
    console.print(
        f"[bold]Total:[/bold] {total_files:,} files, {_format_size(total_bytes)} "
        f"across {len(items)} entries{truncated}"
    )


def _truncate_path(path: str, max_len: int = 56) -> str:
    if len(path) <= max_len:
        return path
    return "..." + path[-(max_len - 3) :]


@app.command()
def sync(
    dry_run: Annotated[
        bool, typer.Option("--dry-run", "-n", help="Preview changes without applying")
    ] = False,
    full: Annotated[
        bool,
        typer.Option("--full", help="Force full deep remote scan (ignore cached folder stats)"),
    ] = False,
    quiet: Annotated[
        bool, typer.Option("--quiet", "-q", help="Suppress live progress display")
    ] = False,
    verbose: Annotated[bool, typer.Option("--verbose", "-v")] = False,
    config_path: Annotated[Path | None, typer.Option("--config", help="Custom config path")] = None,
) -> None:
    """Run a single two-way sync pass between local_dir and iCloud Drive."""
    _configure_logging(verbose)
    cfg = _load_config_or_exit(config_path)

    show_progress = not quiet and not verbose

    try:
        with acquire_sync_lock(blocking=False), StateStore(get_state_db_path()) as state:
            if not show_progress:
                adapter = PyiCloudDriveAdapter.connect(cfg)
                engine = SyncEngine(cfg, state, adapter)
                result = engine.run_sync(dry_run=dry_run, full_scan=full)
            else:
                with Progress(
                    SpinnerColumn(),
                    TextColumn("[progress.description]{task.description}"),
                    BarColumn(),
                    MofNCompleteColumn(),
                    TimeElapsedColumn(),
                    console=console,
                    transient=True,
                ) as progress_bar:
                    scan_task: TaskID | None = progress_bar.add_task(
                        "Connecting to iCloud Drive...", total=None
                    )
                    transfer_task: TaskID | None = None
                    adapter: PyiCloudDriveAdapter | None = None
                    current_subtree_label = ""

                    def _on_phase(phase: str) -> None:
                        if scan_task is None:
                            return
                        labels = {
                            "scan_local": "Scanning local directory...",
                            "scan_remote": (
                                "Inspecting iCloud Drive root (full)..."
                                if full
                                else "Inspecting iCloud Drive root..."
                            ),
                            "plan": "Computing 3-way sync plan...",
                        }
                        if phase in labels:
                            progress_bar.update(scan_task, description=labels[phase])

                    def _on_status(msg: str) -> None:
                        progress_bar.console.print(f"[dim]{msg}[/dim]")

                    def _on_subtree_start(
                        idx: int, total_units: int, unit_rel: str, est_files: int | None
                    ) -> None:
                        nonlocal scan_task, transfer_task, current_subtree_label
                        if transfer_task is not None:
                            progress_bar.remove_task(transfer_task)
                            transfer_task = None
                        hint = f" (~{est_files:,} files)" if est_files is not None else ""
                        current_subtree_label = f"[{idx}/{total_units}] {unit_rel}"
                        desc = f"Scanning {current_subtree_label}{hint}..."
                        if scan_task is None:
                            scan_task = progress_bar.add_task(desc, total=None)
                        else:
                            progress_bar.update(scan_task, description=desc)

                    def _on_subtree_done(
                        idx: int, total_units: int, unit_rel: str, unit_res: object
                    ) -> None:
                        nonlocal transfer_task
                        from icloud_sync.models import SyncResult

                        if transfer_task is not None:
                            progress_bar.remove_task(transfer_task)
                            transfer_task = None
                        if not isinstance(unit_res, SyncResult):
                            return
                        if dry_run:
                            if unit_res.actions_planned:
                                progress_bar.console.print(
                                    f"[cyan][{idx}/{total_units}] {unit_rel}[/cyan]: "
                                    f"{len(unit_res.actions_planned)} action(s) planned"
                                )
                            return
                        if unit_res.has_changes or unit_res.errors:
                            parts: list[str] = []
                            if unit_res.downloaded:
                                parts.append(f"↓{len(unit_res.downloaded)}")
                            if unit_res.uploaded:
                                parts.append(f"↑{len(unit_res.uploaded)}")
                            if unit_res.mkdir_local or unit_res.mkdir_remote:
                                n_dirs = len(unit_res.mkdir_local) + len(unit_res.mkdir_remote)
                                parts.append(f"+{n_dirs} dirs")
                            if unit_res.deleted_local or unit_res.deleted_remote:
                                parts.append(
                                    f"-{len(unit_res.deleted_local) + len(unit_res.deleted_remote)}"
                                )
                            if unit_res.conflicts:
                                parts.append(f"!{len(unit_res.conflicts)} conflicts")
                            if unit_res.errors:
                                parts.append(f"[red]{len(unit_res.errors)} errors[/red]")
                            progress_bar.console.print(
                                f"[green]✓[/green] [{idx}/{total_units}] {unit_rel} "
                                f"({' '.join(parts)})"
                            )

                    def _on_scan_remote(folders: int, items: int, current_path: str) -> None:
                        if scan_task is None:
                            return
                        short = _truncate_path(current_path, 42)
                        prefix = f"{current_subtree_label}: " if current_subtree_label else ""
                        progress_bar.update(
                            scan_task,
                            description=f"Scanning {prefix}{folders} dirs, {items} items ({short})",
                        )

                    def _on_plan_ready(
                        local_count: int, remote_count: int, actions: list[SyncAction]
                    ) -> None:
                        nonlocal scan_task, transfer_task
                        if scan_task is not None:
                            progress_bar.remove_task(scan_task)
                            scan_task = None
                        extras: list[str] = []
                        if adapter is not None:
                            if adapter.last_scan_skipped_folders:
                                extras.append(
                                    f"{adapter.last_scan_skipped_folders} unchanged skipped"
                                )
                            if adapter.last_scan_empty_folders:
                                extras.append(f"{adapter.last_scan_empty_folders} empty skipped")
                        extra_str = f" [{', '.join(extras)}]" if extras else ""
                        progress_bar.console.print(
                            f"Scanned {local_count} local items and {remote_count} remote items"
                            f"{extra_str} ({len(actions)} action(s) planned)."
                        )
                        if not dry_run and actions:
                            transfer_task = progress_bar.add_task(
                                "Syncing changes...", total=len(actions)
                            )

                    def _on_action_start(_idx: int, total: int, action: SyncAction) -> None:
                        nonlocal scan_task, transfer_task
                        if scan_task is not None:
                            progress_bar.remove_task(scan_task)
                            scan_task = None
                        if transfer_task is None:
                            transfer_task = progress_bar.add_task("Syncing...", total=total)
                        size_hint = ""
                        if action.remote_item and action.remote_item.size > 0:
                            size_hint = f" ({_format_size(action.remote_item.size)})"
                        elif action.local_item and action.local_item.size > 0:
                            size_hint = f" ({_format_size(action.local_item.size)})"
                        short = _truncate_path(action.rel_path, 46)
                        progress_bar.update(
                            transfer_task,
                            description=f"{action.kind.value}: {short}{size_hint}",
                        )

                    def _on_action_done(
                        _idx: int, _total: int, action: SyncAction, error: str | None
                    ) -> None:
                        if transfer_task is not None:
                            progress_bar.advance(transfer_task, 1)
                        if error:
                            progress_bar.console.print(
                                f"[red]Error[/red] ({action.kind.value} {action.rel_path}): {error}"
                            )

                    adapter = PyiCloudDriveAdapter.connect(cfg)
                    engine = SyncEngine(cfg, state, adapter)
                    result = engine.run_sync(
                        dry_run=dry_run,
                        full_scan=full,
                        progress=SyncProgress(
                            on_phase=_on_phase,
                            on_scan_remote=_on_scan_remote,
                            on_status=_on_status,
                            on_plan_ready=_on_plan_ready,
                            on_action_start=_on_action_start,
                            on_action_done=_on_action_done,
                            on_subtree_start=_on_subtree_start,
                            on_subtree_done=_on_subtree_done,
                        ),
                    )
    except SyncLockedError as exc:
        console.print(f"[yellow]{exc}[/yellow]")
        raise typer.Exit(code=2) from exc
    except (AuthRequiredError, ICloudSyncError) as exc:
        console.print(f"[red]Error:[/red] {exc}")
        raise typer.Exit(code=1) from exc

    if dry_run:
        if not result.actions_planned:
            console.print("[green]Already in sync (no actions needed).[/green]")
            return
        table = Table(title="Planned Sync Actions (dry-run)")
        table.add_column("Action", style="cyan")
        table.add_column("Type", width=8)
        table.add_column("Path", style="bold")
        table.add_column("Reason")
        for action in result.actions_planned:
            table.add_row(action.kind.value, action.item_type, action.rel_path, action.reason)
        console.print(table)
        return

    console.print(
        f"[green]Sync complete:[/green] "
        f"uploaded={len(result.uploaded)}, downloaded={len(result.downloaded)}, "
        f"mkdir_local={len(result.mkdir_local)}, mkdir_remote={len(result.mkdir_remote)}, "
        f"deleted_local={len(result.deleted_local)}, deleted_remote={len(result.deleted_remote)}, "
        f"conflicts={len(result.conflicts)}, skipped={len(result.skipped)}, "
        f"errors={len(result.errors)}"
    )

    if result.conflicts:
        console.print("[yellow]Conflicts preserved (keep-both):[/yellow]")
        for orig, copy in result.conflicts:
            console.print(f"  {orig}  ->  local copy kept at {copy}")

    if result.skipped:
        console.print("[yellow]Skipped items:[/yellow]")
        for rel, reason in result.skipped:
            console.print(f"  {rel}: {reason}")

    if result.errors:
        console.print("[red]Errors:[/red]")
        for rel, err in result.errors:
            console.print(f"  {rel}: {err}")
        raise typer.Exit(code=1)


@app.command()
def daemon(
    verbose: Annotated[bool, typer.Option("--verbose", "-v")] = False,
    config_path: Annotated[Path | None, typer.Option("--config", help="Custom config path")] = None,
) -> None:
    """Run the continuous local watcher + periodic remote poller daemon."""
    _configure_logging(verbose)
    cfg = _load_config_or_exit(config_path)
    SyncDaemon(cfg).run_forever()


@app.command()
def status(
    config_path: Annotated[Path | None, typer.Option("--config", help="Custom config path")] = None,
) -> None:
    """Show configuration, auth state, baseline stats, last sync, and service state."""
    cfg_path = config_path or get_config_path()
    table = Table(title="icloud-sync Status", show_header=False)
    table.add_column("Key", style="cyan", width=22)
    table.add_column("Value")

    table.add_row("Config path", str(cfg_path))
    if cfg_path.exists():
        try:
            cfg = load_config(cfg_path)
            table.add_row("Apple ID", cfg.apple_id or "(not set)")
            table.add_row("Local directory", str(cfg.local_dir))
            table.add_row(
                "Include folders",
                ", ".join(cfg.include_folders) if cfg.include_folders else "(all)",
            )
            table.add_row("Policies", f"conflict={cfg.conflict_policy}, delete={cfg.delete_policy}")
            table.add_row(
                "Intervals",
                f"poll={cfg.poll_interval_seconds}s, debounce={cfg.debounce_seconds}s",
            )
            if cfg.password_ref:
                op_state = "op CLI ready" if is_1password_available() else "op CLI not found"
                table.add_row("1Password secret", f"{cfg.password_ref} ({op_state})")
            else:
                table.add_row("Password source", "prompt on login/reauth")
        except ValueError as exc:
            table.add_row("Config status", f"invalid ({exc})")
    else:
        table.add_row("Config status", "not initialized (run 'icloud-sync init')")

    table.add_row("Cached 2FA session", "present" if has_cached_session() else "none")
    table.add_row("systemd user service", get_service_state())

    db_path = get_state_db_path()
    if db_path.exists():
        with StateStore(db_path) as state:
            files, folders = state.count_items()
            last_run = state.get_last_run()
            last_auth_at = state.get_last_auth_time()
        if last_auth_at is not None:
            age_days = max(0, int((time.time() - last_auth_at) // 86400))
            remaining = max(0, 30 - age_days)
            auth_text = f"{_format_ts(last_auth_at)} ({age_days}d ago; ~{remaining}d left)"
            if age_days >= 25:
                auth_text = f"[yellow]{auth_text} — run 'icloud-sync reauth' soon[/yellow]"
            table.add_row("Last auth refresh", auth_text)
        table.add_row("Tracked items", f"{files} files, {folders} folders")
        if last_run:
            summary = (
                f"{last_run.status} at {_format_ts(last_run.finished_at)} "
                f"(up={last_run.uploaded}, down={last_run.downloaded}, "
                f"conflicts={last_run.conflicts}, errors={last_run.errors})"
            )
            table.add_row("Last sync", summary)
            if last_run.message:
                table.add_row("Last message", last_run.message)
    else:
        table.add_row("Tracked items", "0 (never synced)")

    console.print(table)


@service_app.command("install")
def service_install(
    enable: Annotated[
        bool, typer.Option("--enable/--no-enable", help="Enable and start immediately")
    ] = True,
) -> None:
    """Install the systemd --user service unit for icloud-sync."""
    try:
        unit_path = install_service(enable=enable)
    except Exception as exc:
        console.print(f"[red]Failed to install service:[/red] {exc}")
        raise typer.Exit(code=1) from exc
    console.print(f"[green]Installed systemd user unit:[/green] {unit_path}")
    if enable:
        console.print("[green]Service enabled and started.[/green]")
    else:
        console.print("Run [bold]icloud-sync service start[/bold] when ready.")


@service_app.command("uninstall")
def service_uninstall() -> None:
    """Stop, disable, and remove the systemd --user service unit."""
    existed = uninstall_service()
    if existed:
        console.print(f"[green]Removed[/green] {get_unit_path()}")
    else:
        console.print("Service unit was not installed.")


@service_app.command("start")
def service_start() -> None:
    """Start the systemd --user service."""
    proc = service_action("start")
    if proc.returncode != 0:
        console.print(f"[red]{proc.stderr.strip() or 'Failed to start service'}[/red]")
        raise typer.Exit(code=proc.returncode)
    console.print("[green]Service started.[/green]")


@service_app.command("stop")
def service_stop() -> None:
    """Stop the systemd --user service."""
    proc = service_action("stop")
    if proc.returncode != 0:
        console.print(f"[red]{proc.stderr.strip() or 'Failed to stop service'}[/red]")
        raise typer.Exit(code=proc.returncode)
    console.print("[green]Service stopped.[/green]")


@service_app.command("restart")
def service_restart() -> None:
    """Restart the systemd --user service."""
    proc = service_action("restart")
    if proc.returncode != 0:
        console.print(f"[red]{proc.stderr.strip() or 'Failed to restart service'}[/red]")
        raise typer.Exit(code=proc.returncode)
    console.print("[green]Service restarted.[/green]")


@service_app.command("status")
def service_status() -> None:
    """Show systemd --user status for icloud-sync."""
    proc = service_action("status")
    output = proc.stdout or proc.stderr
    console.print(output.rstrip())


@service_app.command("logs")
def service_logs(
    lines: Annotated[int, typer.Option("--lines", "-n", help="Number of log lines")] = 50,
    follow: Annotated[bool, typer.Option("--follow", "-f", help="Follow log output")] = False,
) -> None:
    """View journalctl logs for the icloud-sync user service."""
    rc = tail_service_logs(lines=lines, follow=follow)
    if rc != 0:
        raise typer.Exit(code=rc)
