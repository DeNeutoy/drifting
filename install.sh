#!/bin/sh
set -eu

REPO="DeNeutoy/drifting"
BINARY="drifting"
INSTALL_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${VERSION:-latest}"

detect_os() {
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  case "$os" in
    darwin) echo "darwin" ;;
    linux)  echo "linux" ;;
    *)
      echo "Unsupported OS: $os" >&2
      exit 1
      ;;
  esac
}

detect_arch() {
  arch=$(uname -m)
  case "$arch" in
    x86_64|amd64)   echo "amd64" ;;
    arm64|aarch64)  echo "arm64" ;;
    *)
      echo "Unsupported architecture: $arch" >&2
      exit 1
      ;;
  esac
}

resolve_version() {
  if [ "$VERSION" != "latest" ]; then
    echo "$VERSION"
    return
  fi
  tag=$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest" | sed 's#.*/tag/##')
  if [ -z "$tag" ] || [ "$tag" = "releases" ]; then
    echo "Failed to resolve latest release tag from https://github.com/$REPO/releases/latest" >&2
    exit 1
  fi
  echo "$tag"
}

verify_checksum() {
  archive_path="$1"
  checksums_path="$2"
  archive_name="$3"

  expected=$(grep "  ${archive_name}\$" "$checksums_path" | awk '{print $1}')
  if [ -z "$expected" ]; then
    echo "Checksum entry for $archive_name not found in checksums.txt" >&2
    exit 1
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$archive_path" | awk '{print $1}')
  elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 "$archive_path" | awk '{print $1}')
  else
    echo "Warning: neither sha256sum nor shasum found, skipping checksum verification" >&2
    return 0
  fi

  if [ "$expected" != "$actual" ]; then
    echo "Checksum mismatch for $archive_name (expected $expected, got $actual)" >&2
    exit 1
  fi
}

OS=$(detect_os)
ARCH=$(detect_arch)
TAG=$(resolve_version)
VER="${TAG#v}"

ARCHIVE="${BINARY}_${VER}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/$REPO/releases/download/$TAG"

TMPDIR=$(mktemp -d)
trap 'rm -rf "$TMPDIR"' EXIT

echo "Downloading ${BINARY} ${TAG} (${OS}/${ARCH})..."
curl -fsSL "$BASE_URL/$ARCHIVE" -o "$TMPDIR/$ARCHIVE"
curl -fsSL "$BASE_URL/checksums.txt" -o "$TMPDIR/checksums.txt"

verify_checksum "$TMPDIR/$ARCHIVE" "$TMPDIR/checksums.txt" "$ARCHIVE"

tar -xzf "$TMPDIR/$ARCHIVE" -C "$TMPDIR"
mkdir -p "$INSTALL_DIR"
install -m 755 "$TMPDIR/$BINARY" "$INSTALL_DIR/$BINARY"

echo "Installed ${BINARY} ${TAG} to ${INSTALL_DIR}/${BINARY}"

case ":$PATH:" in
  *":$INSTALL_DIR:"*) ;;
  *)
    echo ""
    echo "Note: $INSTALL_DIR is not in your PATH. Add it with:"
    echo "  export PATH=\"$INSTALL_DIR:\$PATH\""
    ;;
esac
