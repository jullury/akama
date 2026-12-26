#!/bin/sh
set -e

REPO="jullury/akama"
INSTALL_DIR="/usr/local/bin"

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)

case "$ARCH" in
  x86_64)         ARCH="amd64" ;;
  aarch64|arm64)  ARCH="arm64" ;;
  *)
    echo "Unsupported architecture: $ARCH"
    exit 1
    ;;
esac

case "$OS" in
  linux|darwin) ;;
  *)
    echo "Unsupported OS: $OS"
    exit 1
    ;;
esac

# --- Install host CLI binary ---
ASSET="akama-${OS}-${ARCH}"
URL="https://github.com/${REPO}/releases/latest/download/${ASSET}"

echo "Downloading akama for ${OS}/${ARCH}..."
curl -fsSL "$URL" -o "/tmp/akama"
chmod +x "/tmp/akama"

echo "Installing to ${INSTALL_DIR}/akama..."
if [ -w "$INSTALL_DIR" ]; then
  mv "/tmp/akama" "${INSTALL_DIR}/akama"
else
  # /usr/local/bin (or $INSTALL_DIR) is not writable without elevation. Fall
  # back to a user-writable directory so installing never requires sudo or
  # admin privileges. Works on Linux, macOS and Windows.
  USER_BIN="$HOME/.local/bin"
  mkdir -p "$USER_BIN"
  mv "/tmp/akama" "${USER_BIN}/akama"
  chmod +x "${USER_BIN}/akama"
  echo ""
  echo "Note: ${INSTALL_DIR} was not writable without elevation."
  echo "akama installed to: ${USER_BIN}/akama"
  echo "Add ${USER_BIN} to your PATH, or run ${USER_BIN}/akama directly."
  INSTALL_DIR="$USER_BIN"
fi

echo ""
echo "akama installed successfully to ${INSTALL_DIR}/akama!"
echo ""
echo "Make sure ${INSTALL_DIR} is in your \$PATH, then run:"
echo "  akama init     : configure Telegram bot token, API keys, admin user"
echo "  akama start    : start the daemon in the background"
echo "  akama stop     : stop the daemon"
echo "  akama restart  : restart the daemon"
echo "  akama status   : check if the daemon is running and active jobs"
echo "  akama logs     : view daemon log files"
echo "  akama update   : download the latest release binary and restart"
echo ""
echo "Run 'akama init' to get started."
