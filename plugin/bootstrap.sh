#!/usr/bin/env bash
set -euo pipefail

# Interactive, SHA-256-verified installer and updater for the icloud-sync CLI binary.
# Uses fixed GitHub Releases URLs for jpo/omarchy-icloud-sync (no Go toolchain required).

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
MANIFEST_PATH="${SCRIPT_DIR}/../manifest.json"
INSTALL_DIR="${HOME}/.local/bin"
INSTALL_PATH="${INSTALL_DIR}/icloud-sync"
CONFIG_PATH="${XDG_CONFIG_HOME:-${HOME}/.config}/icloud-sync/config.toml"

UPGRADE_MODE=0
FORCE_SETUP=0
for arg in "$@"; do
  case "${arg}" in
    --upgrade) UPGRADE_MODE=1 ;;
    --setup) FORCE_SETUP=1 ;;
    *)
      echo "Unknown option: ${arg}" >&2
      exit 2
      ;;
  esac
done

VERSION=""
if [[ -f "${MANIFEST_PATH}" ]]; then
  VERSION="$(sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([0-9][0-9.]*\)".*/\1/p' "${MANIFEST_PATH}" | head -n 1)"
fi
if [[ -z "${VERSION}" ]]; then
  echo "Could not determine plugin version from ${MANIFEST_PATH}." >&2
  exit 1
fi

EXISTING_BIN=""
if [[ -x "${INSTALL_PATH}" ]]; then
  EXISTING_BIN="${INSTALL_PATH}"
elif command -v icloud-sync >/dev/null 2>&1; then
  EXISTING_BIN="$(command -v icloud-sync)"
fi

INSTALLED_VERSION=""
if [[ -n "${EXISTING_BIN}" ]]; then
  INSTALLED_VERSION="$("${EXISTING_BIN}" version 2>/dev/null | sed -n 's/^icloud-sync[[:space:]]\+\([0-9][0-9.]*\).*/\1/p' | head -n 1 || true)"
fi

version_lt() {
  local a="$1" b="$2"
  [[ -z "${a}" ]] && return 0
  [[ "${a}" == "${b}" ]] && return 1
  local oldest
  oldest="$(printf '%s\n%s\n' "${a}" "${b}" | sort -V | head -n 1)"
  [[ "${oldest}" == "${a}" ]]
}

if [[ -n "${EXISTING_BIN}" ]] && (( UPGRADE_MODE == 0 )); then
  if ! version_lt "${INSTALLED_VERSION}" "${VERSION}"; then
    echo "icloud-sync v${INSTALLED_VERSION} is already installed at ${EXISTING_BIN}."
    exec "${EXISTING_BIN}" setup
  fi
  UPGRADE_MODE=1
fi

PINNED_VERSION="0.4.2"
if [[ "${VERSION}" != "${PINNED_VERSION}" ]]; then
  echo "Refusing to install: manifest version v${VERSION} does not match pinned release checksums for v${PINNED_VERSION}." >&2
  exit 1
fi

case "$(uname -m)" in
  x86_64|amd64)
    ARCH="amd64"
    EXPECTED_SHA256="238724534e2ea86b6e45534e2d68efc36d3292f0e47d91a09e55f00084658ae9"
    ;;
  aarch64|arm64)
    ARCH="arm64"
    EXPECTED_SHA256="5526db3d5c17cf9ca714562bc83b0d5d39732ea9c8f79eab247bb6fb4f0d4bcf"
    ;;
  *)
    echo "Unsupported architecture: $(uname -m)" >&2
    exit 1
    ;;
esac

if [[ ! "${EXPECTED_SHA256}" =~ ^[0-9a-f]{64}$ ]]; then
  echo "Refusing to install: v${VERSION} (${ARCH}) does not have a pinned SHA-256 digest." >&2
  exit 1
fi

ARCHIVE="omarchy-icloud-sync_v${VERSION}_linux_${ARCH}.tar.gz"
BASE_URL="https://github.com/jpo/omarchy-icloud-sync/releases/download/v${VERSION}"
ARCHIVE_URL="${BASE_URL}/${ARCHIVE}"

if (( UPGRADE_MODE == 1 )); then
  echo "iCloud Drive CLI Updater"
  echo "------------------------"
  if [[ -n "${INSTALLED_VERSION}" ]]; then
    echo "Current version: v${INSTALLED_VERSION} (${EXISTING_BIN})"
  elif [[ -n "${EXISTING_BIN}" ]]; then
    echo "Current binary:  ${EXISTING_BIN}"
  fi
  echo "Target version:  v${VERSION} (${ARCH})"
  if [[ -n "${EXISTING_BIN}" && "${EXISTING_BIN}" != "${INSTALL_PATH}" && ! -w "${EXISTING_BIN}" ]]; then
    echo
    echo "Note: ${EXISTING_BIN} appears to be managed by your system package manager."
    echo "You can update it via AUR (e.g. 'yay -Syu omarchy-icloud-sync'), or continue below"
    echo "to install v${VERSION} into ${INSTALL_PATH} instead."
  fi
else
  echo "iCloud Drive CLI Installer"
  echo "--------------------------"
fi

echo
echo "This will download the verified icloud-sync v${VERSION} (${ARCH}) release from GitHub:"
echo "  ${ARCHIVE_URL}"
echo "and install it to:"
echo "  ${INSTALL_PATH}"
echo
read -r -p "Continue? [Y/n]: " answer
answer="${answer:-Y}"
case "${answer}" in
  y|Y|yes|YES) ;;
  *)
    echo "Canceled."
    exit 0
    ;;
esac

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "Downloading ${ARCHIVE}..."
curl --proto '=https' --tlsv1.2 -fsSL --max-time 60 -o "${TMP_DIR}/${ARCHIVE}" "${ARCHIVE_URL}"

echo "Verifying SHA-256 checksum against pinned digest..."
printf '%s  %s\n' "${EXPECTED_SHA256}" "${TMP_DIR}/${ARCHIVE}" | sha256sum -c -

tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "${TMP_DIR}" icloud-sync
install -Dm755 "${TMP_DIR}/icloud-sync" "${INSTALL_PATH}"
echo "Installed icloud-sync v${VERSION} to ${INSTALL_PATH}."

HAS_SERVICE=0
if command -v systemctl >/dev/null 2>&1; then
  USER_UNIT="${XDG_CONFIG_HOME:-${HOME}/.config}/systemd/user/icloud-sync.service"
  if systemctl --user is-active --quiet icloud-sync.service 2>/dev/null; then
    HAS_SERVICE=1
    echo "Updating and restarting icloud-sync background service to use ${INSTALL_PATH}..."
    "${INSTALL_PATH}" service install --enable || true
  elif [[ -f "${USER_UNIT}" ]] || systemctl --user is-enabled --quiet icloud-sync.service 2>/dev/null; then
    HAS_SERVICE=1
    echo "Updating icloud-sync user service unit to use ${INSTALL_PATH}..."
    "${INSTALL_PATH}" service install --enable=false || true
  fi
fi

if (( FORCE_SETUP == 1 )) || [[ "${HAS_SERVICE}" -eq 0 && ! -f "${CONFIG_PATH}" ]]; then
  echo
  exec "${INSTALL_PATH}" setup
fi

echo
echo "Updated icloud-sync to v${VERSION}!"
