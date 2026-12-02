# icloud-sync

Two-way **iCloud Drive** sync CLI and `systemd --user` background daemon for Linux, built with **Omarchy** in mind.

## Features

- **Two-way 3-way-merge sync** backed by a local SQLite baseline (`~/.local/state/icloud-sync/state.db`) so edits, additions, deletions, and conflicts are tracked accurately.
- **Zero-data-loss defaults**:
  - Conflicts default to `keep-both` (preserves your local copy as `<name>.conflict-<host>-<timestamp><ext>` and downloads the remote version).
  - Remote deletions move local files to the FreeDesktop Trash (`~/.local/share/Trash`) by default instead of hard-deleting them.
  - Files modified on one side and deleted on the other are preserved rather than destroyed.
- **Local watcher + periodic remote poller**: `watchdog` debounces local filesystem edits and syncs quickly, while periodic remote polling keeps changes from Apple devices in sync without hammering Apple's rate limits.
- **Omarchy / Linux desktop integration**:
  - Uses **1Password CLI (`op read`)** on-demand during `login`/`reauth` (never copies your Apple ID password into GNOME Keyring or plaintext config).
  - Background `sync` and `daemon` run **password-free** using only the cached trusted 2FA session in `~/.local/state/icloud-sync/session/` (`0700` permissions), so 1Password won't prompt you during background syncs.
  - Sends desktop notifications via `notify-send` when Apple requires 2FA re-authentication (~every 30 days), when conflicts occur, or on repeated errors.
  - Ships with `icloud-sync service install` to set up a `systemd --user` daemon.

## Important iCloud Requirements

- **Web Access must be enabled**: Apple's iCloud web APIs (used by `pyicloud`) require **"Access iCloud Data on the Web"** to be enabled in your Apple Account settings.
- **Advanced Data Protection (ADP)**: If ADP is enabled on your Apple Account, Apple restricts web access to iCloud Drive unless you temporarily authorize web access from a trusted Apple device (which expires periodically).
- **Primary Apple ID password + 2FA**: iCloud Drive web endpoints require your primary Apple ID password via SRP + a 6-digit 2FA verification code (App-Specific Passwords do not work for iCloud Drive). Once you trust the session, it typically stays valid for weeks before Apple asks for a fresh 2FA code.

## Quick Start

```bash
# Install dependencies and editable package
uv sync

# 1. Interactive configuration (~/.config/icloud-sync/config.toml)
uv run icloud-sync init

# 2. Authenticate with Apple ID + 2FA (fetches password from 1Password if password_ref is set)
uv run icloud-sync login

# 3. Inspect remote iCloud Drive folders
uv run icloud-sync ls

# 4. Preview your first sync safely
uv run icloud-sync sync --dry-run

# 5. Run your first two-way sync
uv run icloud-sync sync

# 6. Install and start the systemd user daemon
uv run icloud-sync service install --enable
```

To install `icloud-sync` globally on your `PATH` with `uv`:

```bash
uv tool install --editable .
```

## Configuration

Config lives at `~/.config/icloud-sync/config.toml` (respects `XDG_CONFIG_HOME`):

```toml
apple_id = "you@icloud.com"
password_ref = "op://Personal/Apple ID/password"  # optional 1Password reference; blank = prompt
local_dir = "~/iCloud"
poll_interval_seconds = 300
debounce_seconds = 5
conflict_policy = "keep-both"   # "keep-both" | "prefer-local" | "prefer-remote"
delete_policy = "trash"         # "trash" | "delete" | "ignore"
include_folders = []            # empty = sync entire iCloud Drive; e.g. ["Documents", "Notes"]
max_file_size_mb = 512
notify_on_auth_required = true
notify_on_conflict = true
notify_on_error = true
ignore_patterns = [
    ".DS_Store",
    "Thumbs.db",
    "*.swp",
    "*.swo",
    "*~",
    ".git/**",
    ".icloud-sync-*",
]
```

You can also place a `.icloudignore` file in your `local_dir` (one glob pattern per line, `#` comments supported).

## CLI Commands

| Command | Description |
| --- | --- |
| `icloud-sync init` | Create or update `~/.config/icloud-sync/config.toml` |
| `icloud-sync login [--refresh]` | Authenticate with Apple ID + 2FA and cache trusted session |
| `icloud-sync reauth` | Refresh 2FA session (~every 30 days) via 1Password or prompt and nudge daemon |
| `icloud-sync logout` | Clear cached iCloud session cookies |
| `icloud-sync ls [PATH]` | List files and folders in remote iCloud Drive |
| `icloud-sync du [PATH]` | Show server-side file counts and storage usage for a remote folder |
| `icloud-sync sync [--dry-run] [--full]` | Run a single two-way sync cycle (fast incremental scan by default) |
| `icloud-sync daemon` | Run continuous local watcher + remote polling loop |
| `icloud-sync status` | Show config, auth session age, tracked items, last sync, and service state |
| `icloud-sync service install\|uninstall\|start\|stop\|restart\|status\|logs` | Manage the `systemd --user` service |

## Development

```bash
uv run pytest
uv run ruff check src tests
```
