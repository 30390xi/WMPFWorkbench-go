#!/bin/sh
set -eu

if [ "$#" -ne 1 ] || [ ! -f "$1" ] || [ ! -r "$1" ]; then
    printf 'Usage: %s /path/to/built/wmpf-mcp\n' "$0" >&2
    exit 2
fi

case ${HOME-} in
    *[[:cntrl:]]*|[!/]*) echo 'HOME must be an absolute path without control characters.' >&2; exit 1 ;;
    '') echo 'HOME is required.' >&2; exit 1 ;;
esac
bin=$HOME/.local/bin
case ${XDG_DATA_HOME-} in
    /*) data=$XDG_DATA_HOME ;;
    *)  data=$HOME/.local/share ;;
esac
apps=$data/applications
icons=$data/icons/hicolor/scalable/apps

umask 022
mkdir -p -- "$bin" "$apps" "$icons"
stage=$(mktemp -d "$bin/.wmpf-install.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
trap 'exit 1' HUP INT TERM

# Stage beside the executable so an upgrade can replace a running binary.
install -m 0755 -- "$1" "$stage/wmpf-mcp"
cat > "$stage/wmpf-workbench.svg" <<'SVG'
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" width="64" height="64">
  <rect x="2" y="2" width="60" height="60" rx="18" fill="#39d398"/>
  <path d="M14 20 22 45 32 26 42 45 50 20" fill="none" stroke="#122e2b"
        stroke-width="6" stroke-linejoin="round" stroke-linecap="round"/>
</svg>
SVG

# Desktop entries unescape strings before parsing quoted Exec arguments.
exe=$(printf '%s' "$bin/wmpf-mcp" | sed 's/\\/\\\\\\\\/g; s/["$`]/\\\\&/g; s/%/%%/g')
cat > "$stage/wmpf-workbench.desktop" <<DESKTOP
[Desktop Entry]
Type=Application
Name=WMPF Workbench
Name[zh_CN]=小程序工作台
Comment=Manage local accounts and browse the mini program catalog
Comment[zh_CN]=管理本机账号，浏览小程序目录
Exec="$exe" -gui
Icon=wmpf-workbench
Terminal=false
Categories=Utility;
DESKTOP

mv -fT -- "$stage/wmpf-mcp" "$bin/wmpf-mcp"
install -m 0644 -T -- "$stage/wmpf-workbench.svg" "$icons/wmpf-workbench.svg"
install -m 0644 -T -- "$stage/wmpf-workbench.desktop" "$apps/wmpf-workbench.desktop"
printf 'Installed %s\nLauncher: %s\n' "$bin/wmpf-mcp" "$apps/wmpf-workbench.desktop"
