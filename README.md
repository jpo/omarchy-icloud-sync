# omarchy-icloud-sync

Two-way **iCloud Drive** sync CLI (`icloud-sync`), `systemd --user` background daemon, and native **Omarchy** shell bar plugin (`io.github.jpo.icloud-sync`), written in pure Go (single static binary, no CGO).

![Omarchy iCloud Drive bar panel](preview.png)

> **Status: Public Beta (`v0.4.0`)** — Always preview your first sync with `icloud-sync sync --dry-run` before running a live sync, and keep a backup of critical files.

## Features

- **Single static Go binary**: No Python runtime, virtualenv, or CGO required — pure-Go SQLite (`modernc.org/sqlite`), native RFC-5054 SHA-256 SRP-6a authentication, and `fsnotify` inotify watching.
- **Two-way 3-way-merge sync** backed by a local SQLite baseline (`~/.local/state/icloud-sync/state.db`) so edits, additions, deletions, and conflicts are tracked accurately.
- **Zero-data-loss defaults**:
  - Conflicts default to `keep-both` (preserves your local copy as `<name>.conflict-<host>-<timestamp><ext>` and downloads the remote version).
  - Remote deletions move local files to the FreeDesktop Trash by default. If that Trash is on another filesystem or unavailable, the sync uses `.icloud-sync-trash/` inside the local sync root. This recovery directory is excluded from sync.
  - Files modified on one side and deleted on the other are preserved rather than destroyed.
  - The SQLite baseline is bound to your canonical `local_dir` and `apple_id` so switching configs never triggers accidental deletions.
- **Smallest-first streaming & checkpointed sync**: Scans and syncs smaller folders first, expands very large folders (`>= 500` files) by one level, skips empty and fingerprint-unchanged folders, and runs parallel transfers with per-subtree SQLite checkpoints.
- **Local watcher + periodic remote poller**: Recursive `fsnotify` watcher debounces local filesystem edits and syncs quickly, while periodic remote polling keeps changes from Apple devices in sync without hammering Apple's rate limits.
- **Linux / Omarchy desktop integration**:
  - Uses **1Password CLI (`op read`)** on-demand during `login`/`reauth` (never copies your Apple ID password into GNOME Keyring or plaintext config).
  - Background `sync` and `daemon` run **password-free** using only the cached trusted 2FA session in `~/.local/state/icloud-sync/session/` (`0700` dir, `0600` session file), so 1Password won't prompt you during background syncs.
  - Sends desktop notifications via `notify-send` when Apple requires 2FA re-authentication (~every 30 days), when conflicts occur, or on repeated errors.
  - Ships with `icloud-sync service install` to set up a `systemd --user` daemon.

## Important iCloud Requirements & Known Limitations

- **Web Access must be enabled**: Apple's iCloud web APIs require **"Access iCloud Data on the Web"** to be enabled in your Apple Account settings.
- **Advanced Data Protection (ADP)**: If ADP is enabled on your Apple Account, Apple restricts web access to iCloud Drive unless you temporarily authorize web access from a trusted Apple device (which expires periodically).
- **Primary Apple ID password + 2FA**: iCloud Drive web endpoints require your primary Apple ID password via SRP-6a + a 6-digit 2FA verification code (App-Specific Passwords do not work for iCloud Drive). Once you trust the session, it typically stays valid for ~30 days before Apple asks for a fresh 2FA code.
- **Hardware security keys (FIDO2/WebAuthn)**: Not currently supported for Apple 2FA login (trusted-device 6-digit codes and `--sms` are supported).
- **macOS bundle packages** (`.pages`, `.numbers`, `.key`, `.rtfd`): iCloud exposes packages as zipped archives via `package_token`; automatic unpacking/repacking as local directories is not yet implemented.
- **Large file uploads**: Uploads use single-request multipart streaming rather than resumable chunked uploads. Files above `max_file_size_mb` (default `512`) are skipped safely.

## Installation

### Option 1: Omarchy Bar Plugin (Recommended — no Go required)

Add the plugin in Omarchy:

```bash
omarchy plugin add https://github.com/jpo/omarchy-icloud-sync.git --enable
```

Then click the **iCloud Drive** icon in your top bar and choose **Install iCloud Drive CLI**. The plugin downloads the SHA-256-verified prebuilt binary for your architecture (`amd64`/`arm64`) to `~/.local/bin/icloud-sync` and immediately launches the guided `icloud-sync setup` wizard.

### Option 2: Prebuilt binary (GitHub Releases)

Download the latest `linux-amd64` or `linux-arm64` archive from [GitHub Releases](https://github.com/jpo/omarchy-icloud-sync/releases) and install `icloud-sync` to `~/.local/bin/icloud-sync`.

### Option 3: `go install` (requires Go 1.26+)

```bash
go install github.com/jpo/omarchy-icloud-sync/cmd/icloud-sync@latest
```

### Option 4: Build from source

```bash
git clone https://github.com/jpo/omarchy-icloud-sync.git
cd omarchy-icloud-sync
make install   # builds and installs to ~/.local/bin/icloud-sync
```

## Quick Start

Run the guided onboarding wizard to configure your Apple ID, optionally auto-pick your 1Password item, sign in with 2FA, and enable automatic background syncing in one step:

```bash
icloud-sync setup
```

Or run the individual steps manually:

```bash
# 1. Interactive configuration (~/.config/icloud-sync/config.toml)
icloud-sync init

# 2. Authenticate with Apple ID + 2FA (fetches password from 1Password if password_ref is set)
icloud-sync login

# 3. Inspect remote iCloud Drive folders
icloud-sync ls

# 4. Preview your first sync safely
icloud-sync sync --dry-run

# 5. Run your first two-way sync
icloud-sync sync

# 6. Install and start the systemd user daemon
icloud-sync service install --enable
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
scan_workers = 4
scan_batch_size = 12
transfer_workers = 4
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
| `icloud-sync setup` | Guided step-by-step setup wizard (config, 1Password picker, 2FA sign-in, and background daemon) |
| `icloud-sync init` | Create or update `~/.config/icloud-sync/config.toml` |
| `icloud-sync login [--refresh] [--sms]` | Authenticate with Apple ID + 2FA and cache trusted session |
| `icloud-sync reauth [--sms]` | Refresh 2FA session (~every 30 days) via 1Password or prompt and nudge daemon |
| `icloud-sync logout` | Clear cached iCloud session cookies |
| `icloud-sync ls [PATH]` | List files and folders in remote iCloud Drive |
| `icloud-sync du [PATH]` | Show server-side file counts and storage usage for a remote folder |
| `icloud-sync sync [--dry-run] [--full]` | Run an incremental two-way sync. `--full` lists remote folders afresh and checks tracked local files against their saved checksums. |
| `icloud-sync daemon` | Run continuous local watcher + remote polling loop |
| `icloud-sync status [--json]` | Show config, auth session age, tracked items, last sync, live daemon state, and service state |
| `icloud-sync activity [--json] [-n N]` | Show recent file sync events and recently synced files |
| `icloud-sync service install\|uninstall\|start\|stop\|restart\|sync-now\|status\|logs [--json]` | Manage the `systemd --user` service, trigger an immediate sync, or view logs |
| `icloud-sync plugin install [--enable] [--force] \| uninstall` | Install or remove the bundled Omarchy bar plugin (`io.github.jpo.icloud-sync`) |

## Omarchy Bar Plugin

This repository is also a directly installable Omarchy shell plugin ([`manifest.json`](manifest.json) + [`plugin/`](plugin/)) with plugin ID **`io.github.jpo.icloud-sync`**. It provides:

- **Live bar indicator**: Up to date, actively syncing, paused, or urgent alert on 2FA expiration / sync error.
- **Reactive updates**: Watches `~/.local/state/icloud-sync/status.json` via `FileView` so status updates immediately when the daemon or CLI syncs without polling.
- **Keyboard-driven panel**: Pause/resume (or one-click enable) daemon toggle (`p`), *Sync now* (`s`), *Open folder* (`o`), *Configure / Setup* (`c`), *Tail logs* (`l`), *Refresh* (`r`), summary stats, a **Files** tab (`1`) with recently synced files (Enter/click opens in Folio), and a **Logs** tab (`2`) with recent service logs.

### Dependencies

- **Required**: Omarchy 4.5 / 4.6+ shell (`omarchy-shell`) and the `icloud-sync` CLI binary in your `PATH` (or `~/.local/bin/icloud-sync`). If you add the plugin via `omarchy plugin add` without the CLI installed (and without Go), clicking the bar icon offers a one-click verified binary installer and launches `icloud-sync setup`. When the plugin is later updated via `omarchy plugin update`, the panel also detects an older CLI binary and offers a one-click update.
- **Optional**: [`1password-cli`](https://developer.1password.com/docs/cli/) (`op`) for automatic Apple ID lookup and password retrieval during `setup`/`login`/`reauth`, and `libnotify` (`notify-send`) for desktop notifications.

### Installing the Plugin

Install directly via Omarchy's native git plugin manager (no Go required — click the bar icon afterward to install the prebuilt CLI and run guided setup):

```bash
omarchy plugin add https://github.com/jpo/omarchy-icloud-sync.git --enable
```

Or install the bundled plugin from an existing CLI binary (recommended for AUR / GitHub Release CLI installs):

```bash
icloud-sync plugin install --enable
```

## Uninstall

To remove the Omarchy bar plugin, background service, and CLI binary:

```bash
# 1. Remove the Omarchy bar plugin (use whichever matches how you installed it)
omarchy plugin remove io.github.jpo.icloud-sync
# or:
icloud-sync plugin uninstall

# 2. Stop and uninstall the systemd --user daemon
icloud-sync service uninstall

# 3. Remove the binary (if installed to ~/.local/bin)
rm -f ~/.local/bin/icloud-sync
```

To also remove your configuration, cached 2FA session, and SQLite sync state (your synced files in `~/iCloud` are untouched):

```bash
rm -rf ~/.config/icloud-sync ~/.local/state/icloud-sync
```

## Security Notes

- **Session tokens at rest**: Trusted iCloud session cookies and tokens are stored in `~/.local/state/icloud-sync/session/*.session.json` (`0600` file inside a `0700` directory) alongside `~/.local/state/icloud-sync/state.db` (`0600`) and `~/.config/icloud-sync/config.toml` (`0600` inside a `0700` directory). While protected from other OS users, any process running under your own Linux user account can read cached session tokens until you run `icloud-sync logout` or Apple expires the trust window (~30 days).
- **Passwords**: Plaintext passwords are rejected in `config.toml`; use `password_ref = "op://..."` (1Password CLI) or interactive terminal prompts.
- **Filesystem & network hardening**: Remote filenames are validated against path traversal and control characters, local operations enforce symlink/root confinement beneath `local_dir`, `max_file_size_mb` is enforced on the download stream itself, and all iCloud API/transfer requests require HTTPS to verified Apple/iCloud domains.

## Compatibility Notes (Migrating from v0.1 Python)

- `~/.config/icloud-sync/config.toml`, `.icloudignore`, and `~/.local/state/icloud-sync/state.db` are **100% compatible** — no re-sync or reconfiguration needed.
- Cached session cookies use a new atomic JSON format (`*.session.json`), so run `icloud-sync login` (or `icloud-sync reauth`) once after upgrading.

## Development

```bash
go test -race ./...
go vet ./...
make build
```

## License

[MIT](LICENSE)
