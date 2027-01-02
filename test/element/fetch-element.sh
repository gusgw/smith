#!/bin/bash
# Download the pinned Element Web release into a cache folder, check it
# against the checksum in element.pin, and print the folder of the web
# application. Nothing is installed on the machine.
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
# shellcheck disable=SC1091
source "$HERE/element.pin"
DIR="${XDG_CACHE_HOME:-$HOME/.cache}/element-web/$VERSION"
if [[ ! -f "$DIR/app/index.html" ]]; then
    mkdir -p "$DIR"
    tmp="$DIR/download.tar.gz"
    curl -sSfL -o "$tmp" "$URL"
    echo "$SHA256  $tmp" | sha256sum -c --quiet - || { rm -f "$tmp"; echo "checksum mismatch for $URL" >&2; exit 1; }
    rm -rf "$DIR/app.part"
    mkdir -p "$DIR/app.part"
    tar -xzf "$tmp" -C "$DIR/app.part" --strip-components=1
    rm -f "$tmp"
    rm -rf "$DIR/app"
    mv "$DIR/app.part" "$DIR/app"
fi
echo "$DIR/app"
