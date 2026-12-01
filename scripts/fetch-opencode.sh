#!/bin/bash
# Download the pinned OpenCode release into a cache folder, check its
# checksum, and print the path of the opencode program.
set -euo pipefail
ROOT="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
# shellcheck disable=SC1091
source "$ROOT/internal/pin/opencode.pin"
DIR="${XDG_CACHE_HOME:-$HOME/.cache}/opencode-release/$VERSION"
if [[ ! -x "$DIR/opencode" ]]; then
    mkdir -p "$DIR"
    tmp="$DIR/download.tar.gz"
    curl -sSfL -o "$tmp" "$URL"
    echo "$SHA256  $tmp" | sha256sum -c --quiet - || { rm -f "$tmp"; echo "checksum mismatch for $URL" >&2; exit 1; }
    tar -xzf "$tmp" -C "$DIR"
    rm -f "$tmp"
fi
echo "$DIR/opencode"
