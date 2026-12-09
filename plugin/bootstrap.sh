#!/usr/bin/env bash
set -euo pipefail

# Interactive, SHA-256-verified installer for the icloud-sync CLI binary.
# Uses fixed GitHub Releases URLs for jpo/omarchy-icloud-sync and launches `icloud-sync setup`.

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
MANIFEST_PATH="${SCRIPT_DIR}/../manifest.json"
INSTALL_DIR="${HOME}/.local/bin"
INSTALL_PATH="${INSTALL_DIR}/icloud-sync"

if [[ -x "${INSTALL_PATH}" ]] || command -v icloud-sync >/dev/null 2>&1; then
  BIN="$(command -v icloud-sync 2>/dev/null || echo "${INSTALL_PATH}")"
  echo "icloud-sync is already installed at ${BIN}."
  exec "${BIN}" setup
fi

case "$(uname -m)" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "Unsupported architecture: $(uname -m)" >&2
    exit 1
    ;;
esac

VERSION=""
if [[ -f "${MANIFEST_PATH}" ]]; then
  VERSION="$(sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([0-9][0-9.]*\)".*/\1/p' "${MANIFEST_PATH}" | head -n 1)"
fi
if [[ -z "${VERSION}" ]]; then
  echo "Could not determine plugin version from ${MANIFEST_PATH}." >&2
  exit 1
fi

ARCHIVE="omarchy-icloud-sync_v${VERSION}_linux_${ARCH}.tar.gz"
BASE_URL="https://github.com/jpo/omarchy-icloud-sync/releases/download/v${VERSION}"
ARCHIVE_URL="${BASE_URL}/${ARCHIVE}"
SUMS_URL="${BASE_URL}/SHA256SUMS"

echo "iCloud Drive CLI Installer"
echo "--------------------------"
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

echo "Downloading SHA256SUMS..."
curl --proto '=https' --tlsv1.2 -fsSL --max-time 30 -o "${TMP_DIR}/SHA256SUMS" "${SUMS_URL}"

echo "Verifying SHA-256 checksum..."
(
  cd "${TMP_DIR}"
  grep -F "  ${ARCHIVE}" SHA256SUMS | sha256sum -c -
)

tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "${TMP_DIR}" icloud-sync
install -Dm755 "${TMP_DIR}/icloud-sync" "${INSTALL_PATH}"
echo "Installed icloud-sync to ${INSTALL_PATH}."
echo

exec "${INSTALL_PATH}" setup
