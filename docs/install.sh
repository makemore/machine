#!/bin/sh
set -e

# mach installer — detects OS/arch and downloads the right binary
# Usage: curl -fsSL https://makemore.github.io/machine/install.sh | sh

REPO="makemore/machine"
VERSION="v0.3.0"
INSTALL_DIR="/usr/local/bin"

# Detect OS
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in
  darwin) OS="darwin" ;;
  linux)  OS="linux" ;;
  *)
    echo "Error: unsupported OS: $OS"
    echo "mach supports macOS (darwin) and Linux"
    exit 1
    ;;
esac

# Detect architecture
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64)   ARCH="amd64" ;;
  arm64|aarch64)   ARCH="arm64" ;;
  *)
    echo "Error: unsupported architecture: $ARCH"
    echo "mach supports amd64 and arm64"
    exit 1
    ;;
esac

BINARY="mach-${OS}-${ARCH}"
URL="https://github.com/${REPO}/releases/download/${VERSION}/${BINARY}"
CHECKSUMS_URL="https://github.com/${REPO}/releases/download/${VERSION}/checksums.txt"

echo ""
echo "  ⚡ Installing mach ${VERSION}"
echo "     OS:   ${OS}"
echo "     Arch: ${ARCH}"
echo ""

# Download
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

download() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --proto '=https' --tlsv1.2 -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q --https-only -O "$2" "$1"
  else
    echo "Error: curl or wget required" >&2
    exit 1
  fi
}

echo "  📥 Downloading ${URL}..."
download "${URL}" "${TMP}/mach"

# Verify SHA-256 checksum before making executable or installing
if [ -n "${MACH_SHA256:-}" ]; then
  EXPECTED_SHA256="${MACH_SHA256}"
else
  echo "  🔒 Fetching checksums from ${CHECKSUMS_URL}..."
  download "${CHECKSUMS_URL}" "${TMP}/checksums.txt"
  EXPECTED_SHA256=$(awk -v f="${BINARY}" '$2 == f || $2 == "*" f { print $1; exit }' "${TMP}/checksums.txt")
fi

EXPECTED_SHA256=$(printf '%s' "${EXPECTED_SHA256}" | tr '[:upper:]' '[:lower:]')
case "${EXPECTED_SHA256}" in
  ''|*[!0-9a-f]*)
    echo "Error: missing or invalid SHA-256 checksum for ${BINARY}" >&2
    exit 1
    ;;
esac
if [ "${#EXPECTED_SHA256}" -ne 64 ]; then
  echo "Error: invalid SHA-256 checksum length for ${BINARY}" >&2
  exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_SHA256=$(sha256sum "${TMP}/mach" | awk '{ print tolower($1) }')
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL_SHA256=$(shasum -a 256 "${TMP}/mach" | awk '{ print tolower($1) }')
else
  echo "Error: sha256sum or shasum is required to verify download integrity" >&2
  exit 1
fi

if [ "${ACTUAL_SHA256}" != "${EXPECTED_SHA256}" ]; then
  echo "Error: SHA-256 mismatch for ${BINARY}" >&2
  echo "  expected: ${EXPECTED_SHA256}" >&2
  echo "  actual:   ${ACTUAL_SHA256}" >&2
  exit 1
fi
echo "  ✅ SHA-256 verified"

chmod +x "${TMP}/mach"

# Install
if [ -w "$INSTALL_DIR" ]; then
  mv "${TMP}/mach" "${INSTALL_DIR}/mach"
else
  echo "  🔐 Need sudo to install to ${INSTALL_DIR}"
  sudo mv "${TMP}/mach" "${INSTALL_DIR}/mach"
fi

echo "  ✅ Installed mach to ${INSTALL_DIR}/mach"
echo ""
echo "  Get started:"
echo "    mach doctor    # check dependencies"
echo "    mach up        # spin up a VM"
echo ""

