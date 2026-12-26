#!/bin/sh
# Install or uninstall the native Tauri 2 Curia Workbench desktop shell on Linux.
# Installs curia-desktop into ~/.local/bin, Plan E icons into ~/.local/share/icons/hicolor,
# and GNOME/freedesktop launcher into ~/.local/share/applications/work.curia.desktop.desktop.
# Zero Electron, zero Python, cleanly reversible via --uninstall.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
DESKTOP_DIR=$(cd "$here/.." && pwd)
BIN_DIR="${CURIA_INSTALL_DIR:-$HOME/.local/bin}"
DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}"
APP_ID="work.curia.desktop"
BIN_NAME="curia-desktop"
DESKTOP_FILE="$DATA_DIR/applications/$APP_ID.desktop"
ICON_ROOT="$DATA_DIR/icons/hicolor"

FROM_DIR=""
BUILD=1
UNINSTALL=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --from-dir)
      shift
      [ "$#" -gt 0 ] || { echo "ERROR: --from-dir requires a directory" >&2; exit 2; }
      FROM_DIR="$1"
      BUILD=0
      ;;
    --no-build)
      BUILD=0
      ;;
    --uninstall)
      UNINSTALL=1
      ;;
    -h|--help)
      cat << 'EOF'
Usage: install-linux-desktop.sh [--from-dir DIR] [--no-build] [--uninstall]

Options:
  --from-dir DIR  install prebuilt curia-desktop binary & icons from DIR
  --no-build      skip npm/cargo build and install from ${CARGO_TARGET_DIR:-desktop/src-tauri/target}/release
  --uninstall     cleanly remove curia-desktop, desktop entry, and installed icons
EOF
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 2
      ;;
  esac
  shift
done

refresh_desktop_caches() {
  if command -v update-desktop-database >/dev/null 2>&1; then
    update-desktop-database "$DATA_DIR/applications" >/dev/null 2>&1 || true
  fi
  if command -v gtk-update-icon-cache >/dev/null 2>&1; then
    gtk-update-icon-cache -f -t "$ICON_ROOT" >/dev/null 2>&1 || true
  fi
}

if [ "$UNINSTALL" -eq 1 ]; then
  rm -f "$BIN_DIR/$BIN_NAME"
  rm -f "$DESKTOP_FILE"
  rm -f \
    "$ICON_ROOT/scalable/apps/$APP_ID.svg" \
    "$ICON_ROOT/32x32/apps/$APP_ID.png" \
    "$ICON_ROOT/128x128/apps/$APP_ID.png" \
    "$ICON_ROOT/256x256/apps/$APP_ID.png" \
    "$ICON_ROOT/512x512/apps/$APP_ID.png"
  refresh_desktop_caches
  echo "uninstalled $BIN_NAME ($APP_ID)"
  exit 0
fi

if [ -n "$FROM_DIR" ]; then
  SRC_BIN="$FROM_DIR/$BIN_NAME"
  ICON_SVG="$FROM_DIR/icons/icon.svg"
  ICON_32="$FROM_DIR/icons/32x32.png"
  ICON_128="$FROM_DIR/icons/128x128.png"
  ICON_256="$FROM_DIR/icons/128x128@2x.png"
  ICON_512="$FROM_DIR/icons/icon.png"
else
  if [ "$BUILD" -eq 1 ]; then
    command -v npm >/dev/null 2>&1 || { echo "ERROR: npm is required to build frontend assets" >&2; exit 1; }
    command -v cargo >/dev/null 2>&1 || { echo "ERROR: cargo (Rust) is required to build curia-desktop" >&2; exit 1; }
    (cd "$DESKTOP_DIR" && npm ci && npm run build:renderer)
    if [ ! -f "$DESKTOP_DIR/dist/index.html" ]; then
      echo "ERROR: frontend build did not produce $DESKTOP_DIR/dist/index.html" >&2
      exit 1
    fi
    (cd "$DESKTOP_DIR/src-tauri" && cargo build --release --features custom-protocol)
  fi
  SRC_BIN="${CARGO_TARGET_DIR:-$DESKTOP_DIR/src-tauri/target}/release/$BIN_NAME"
  ICON_SVG="$DESKTOP_DIR/public/icon.svg"
  ICON_32="$DESKTOP_DIR/src-tauri/icons/32x32.png"
  ICON_128="$DESKTOP_DIR/src-tauri/icons/128x128.png"
  ICON_256="$DESKTOP_DIR/src-tauri/icons/128x128@2x.png"
  ICON_512="$DESKTOP_DIR/src-tauri/icons/icon.png"
fi

if [ ! -x "$SRC_BIN" ]; then
  echo "ERROR: built binary not found or not executable: $SRC_BIN" >&2
  exit 1
fi

if command -v strings >/dev/null 2>&1; then
  if strings "$SRC_BIN" | grep -q 'http://localhost:5173'; then
    echo "ERROR: $SRC_BIN embeds devUrl (http://localhost:5173); rebuild with --features custom-protocol" >&2
    exit 1
  fi
fi

mkdir -p \
  "$BIN_DIR" \
  "$DATA_DIR/applications" \
  "$ICON_ROOT/scalable/apps" \
  "$ICON_ROOT/32x32/apps" \
  "$ICON_ROOT/128x128/apps" \
  "$ICON_ROOT/256x256/apps" \
  "$ICON_ROOT/512x512/apps"

tmp_bin=$(mktemp "$BIN_DIR/.$BIN_NAME.install.XXXXXX")
trap 'rm -f "$tmp_bin"' EXIT INT TERM
cp "$SRC_BIN" "$tmp_bin"
chmod 0755 "$tmp_bin"
mv -f "$tmp_bin" "$BIN_DIR/$BIN_NAME"
trap - EXIT INT TERM

[ -f "$ICON_SVG" ] && cp "$ICON_SVG" "$ICON_ROOT/scalable/apps/$APP_ID.svg"
[ -f "$ICON_32" ]  && cp "$ICON_32"  "$ICON_ROOT/32x32/apps/$APP_ID.png"
[ -f "$ICON_128" ] && cp "$ICON_128" "$ICON_ROOT/128x128/apps/$APP_ID.png"
[ -f "$ICON_256" ] && cp "$ICON_256" "$ICON_ROOT/256x256/apps/$APP_ID.png"
[ -f "$ICON_512" ] && cp "$ICON_512" "$ICON_ROOT/512x512/apps/$APP_ID.png"

cat > "$DESKTOP_FILE" << EOF
[Desktop Entry]
Type=Application
Version=1.0
Name=Curia Workbench
GenericName=Multi-Agent Workbench
Comment=Native Tauri 2 desktop shell for Curia multi-agent workbench
Exec=$BIN_DIR/$BIN_NAME %U
Icon=$APP_ID
Terminal=false
Categories=Development;Utility;
StartupNotify=true
StartupWMClass=curia-desktop
EOF
chmod 0644 "$DESKTOP_FILE"

refresh_desktop_caches

echo "installed $BIN_DIR/$BIN_NAME"
echo "installed $DESKTOP_FILE"
echo "installed icons under $ICON_ROOT (icon=$APP_ID)"
echo "uninstall: $0 --uninstall"
case ":${PATH:-}:" in
  *":$BIN_DIR:"*) ;;
  *) echo "note: add $BIN_DIR to your PATH (e.g. export PATH=\"$BIN_DIR:\$PATH\")" ;;
esac
