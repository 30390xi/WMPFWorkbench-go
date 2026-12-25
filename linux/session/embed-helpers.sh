#!/bin/sh
# Rebuild or collect the Linux helper binaries that session/bundle embeds into
# wmpf-mcp and wmpf-login, then copy them into session/bundle/bin.
#
# Run on Linux with cc, Go 1.27 and the Rust sidecars available:
#   WX_DUMP_BIN=/path/to/wx-dump sh session/embed-helpers.sh
# When the Rust path is omitted, wx-dump is taken from PATH.
# wx-search is intentionally NOT embedded; place it manually (WMPF_WX_SEARCH,
# the executable directory, $WMPF_PROFILE/bin, bin/versions or PATH).
set -eu
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
repo=$(CDPATH= cd -- "$here/.." && pwd)
dest=${1:-"$here/bundle/bin"}
cc=${CC:-cc}

mkdir -p "$dest"
cd "$repo/host"
"$cc" -O2 -Wall -Wextra -pthread -o "$dest/wmpfhost" wmpfhost.c -ldl
"$cc" -shared -fPIC -O2 -Wall -Wextra -o "$dest/libwmpf_debug.so" wmpf_debug.c
"$cc" -shared -fPIC -O2 -Wall -Wextra -o "$dest/libwmpf_jump.so" wmpf_jump.c

sh "$repo/wxapkg/build-offline.sh"
cp -f "$repo/build/wxapkg-offline" "$dest/wxapkg-offline"

dump=${WX_DUMP_BIN:-$(command -v wx-dump || true)}
[ -n "$dump" ] && [ -f "$dump" ] || { echo "wx-dump not found; set WX_DUMP_BIN" >&2; exit 1; }
cp -f "$dump" "$dest/wx-dump"
chmod 0755 "$dest/wmpfhost" "$dest/wx-dump" "$dest/wxapkg-offline"
# Record the sidecar provenance next to the embedded helper so the release can
# be traced to a wx-dump source commit, target triple, API version and hash.
dump_source=$(CDPATH= cd -- "$(dirname -- "$dump")" 2>/dev/null && pwd || true)
commit=$(git -C "${WX_DUMP_SOURCE:-$dump_source}" rev-parse HEAD 2>/dev/null || true)
hash=$(sha256sum "$dest/wx-dump" | awk '{print $1}')
built=$(date -u +%Y-%m-%dT%H:%M:%SZ)
cat > "$dest/wx-dump.manifest.json" <<EOF
{
  "component": "wx-dump",
  "sourceCommit": "$commit",
  "target": "x86_64-unknown-linux-gnu",
  "apiVersion": "v1",
  "sha256": "$hash",
  "builtAt": "$built"
}
EOF
printf 'Embedded helpers in %s\n' "$dest"
ls -l "$dest"
