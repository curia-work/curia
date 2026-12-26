#!/bin/sh
# Build (unless --no-build) and install the single static Go `curia` binary into ~/.local/bin.
# Zero Python runtime dependencies; hooks are passed per session via --settings / agent hook files.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
BIN_DIR="${CURIA_INSTALL_DIR:-$HOME/.local/bin}"
DIST_DIR="${DIST_DIR:-$here/dist-go}"
BUILD=1
WITH_UI=0
WITH_DESKTOP=0

for arg in "$@"; do
  case "$arg" in
    --no-build)     BUILD=0 ;;
    --with-ui)      WITH_UI=1 ;;
    --with-desktop) WITH_DESKTOP=1 ;;
    -h|--help)
      echo "Usage: ./install.sh [--with-ui] [--with-desktop] [--no-build]"
      echo "  --with-ui       embed built desktop/dist Workbench Web UI into the Go binary"
      echo "  --with-desktop  also install the native Tauri 2 desktop shell (curia-desktop)"
      echo "  --no-build      skip build steps and install existing prebuilt binaries"
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 2
      ;;
  esac
done

if [ "$BUILD" -eq 1 ]; then
  if ! command -v go >/dev/null 2>&1; then
    echo "ERROR: Go toolchain ('go') is required to build curia from source." >&2
    exit 1
  fi
  if ! command -v make >/dev/null 2>&1; then
    echo "ERROR: 'make' is required to build curia from source (install make or pass --no-build with a prebuilt binary)." >&2
    exit 1
  fi
  if [ "$WITH_UI" -eq 1 ]; then
    make -C "$here" build-go-ui DIST_DIR="$DIST_DIR"
  else
    make -C "$here" build-go DIST_DIR="$DIST_DIR"
  fi
fi

if [ ! -x "$DIST_DIR/curia" ]; then
  echo "ERROR: built binary not found at $DIST_DIR/curia" >&2
  exit 1
fi

mkdir -p "$BIN_DIR"
tmp_bin=$(mktemp "$BIN_DIR/.curia.install.XXXXXX")
tmp_link=""
cleanup_install() {
  rm -f "$tmp_bin" ${tmp_link:+"$tmp_link"}
}
trap cleanup_install EXIT INT TERM
cp "$DIST_DIR/curia" "$tmp_bin"
chmod 0755 "$tmp_bin"
mv -f "$tmp_bin" "$BIN_DIR/curia"
tmp_link="$BIN_DIR/.curia-agy-statusline.install.$$"
rm -f "$tmp_link"
ln -s curia "$tmp_link"
mv -f "$tmp_link" "$BIN_DIR/curia-agy-statusline"
trap - EXIT INT TERM

# Safely clean up retired legacy symlinks ONLY if they still point into this repo's removed bin/
# directory or are dangling symlinks (never touch standalone binaries/plugins installed by the user).
remove_legacy_link() {
  target="$BIN_DIR/$1"
  [ -L "$target" ] || return 0
  link_dest=$(readlink "$target" 2>/dev/null || true)
  case "$link_dest" in
    "$here/bin/"*) rm -f "$target" ;;
    *)
      if [ ! -e "$target" ]; then
        rm -f "$target"
      fi
      ;;
  esac
}
for legacy in cmux aidecamp claude-ark-deepseek claude-ferry ttadk-pool; do
  remove_legacy_link "$legacy"
done

echo "installed $BIN_DIR/curia"
echo "linked    $BIN_DIR/curia-agy-statusline -> curia"

if [ "$WITH_DESKTOP" -eq 1 ]; then
  if [ "$BUILD" -eq 0 ]; then
    "$here/desktop/scripts/install-linux-desktop.sh" --no-build
  else
    "$here/desktop/scripts/install-linux-desktop.sh"
  fi
fi

case ":${PATH:-}:" in
  *":$BIN_DIR:"*) ;;
  *) echo "note: add $BIN_DIR to your PATH (e.g. export PATH=\"$BIN_DIR:\$PATH\")" ;;
esac
