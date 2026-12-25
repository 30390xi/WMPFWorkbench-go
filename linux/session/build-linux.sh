#!/bin/sh
# Build the self-contained Linux binaries. Run embed-helpers.sh first when the
# helper binaries under session/bundle/bin need to be refreshed.
set -eu
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
out=${1:-"$here/../build"}
mkdir -p "$out"
cd "$here"
for cmd in wmpf-mcp wmpf-login; do
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' \
    -o "$out/$cmd" "./cmd/$cmd"
done
if [ -f "$here/bundle/bin/wx-dump.manifest.json" ]; then
  cp -f "$here/bundle/bin/wx-dump.manifest.json" "$out/wx-dump.manifest.json"
fi
ls -l "$out/wmpf-mcp" "$out/wmpf-login"
