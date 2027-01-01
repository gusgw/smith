#!/bin/bash
# Download the pinned Claude Code release into a cache folder, check its
# size and checksum, and print the path of the claude program, for the
# tests that run the real one: CLAUDE_BIN="$(scripts/fetch-claude.sh)".
set -euo pipefail
ROOT="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
# shellcheck disable=SC1091
source "$ROOT/internal/pin/claude.pin"
DIR="${XDG_CACHE_HOME:-$HOME/.cache}/claude-release/$VERSION"
if [[ ! -x "$DIR/claude" ]]; then
    mkdir -p "$DIR"
    tmp="$DIR/download"
    curl -sSfL -o "$tmp" "$URL"
    [[ $(stat -c %s "$tmp") == "$SIZE" ]] || { rm -f "$tmp"; echo "wrong size for $URL" >&2; exit 1; }
    echo "$SHA256  $tmp" | sha256sum -c --quiet - || { rm -f "$tmp"; echo "checksum mismatch for $URL" >&2; exit 1; }
    chmod 755 "$tmp"
    mv "$tmp" "$DIR/claude"
fi
echo "$DIR/claude"
