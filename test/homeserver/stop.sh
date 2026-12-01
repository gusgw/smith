#!/bin/bash
# Stop a test homeserver started by start.sh, and delete its data.
#   test/homeserver/stop.sh [DIR]   (defaults to $TEST_HOMESERVER_DIR)
set -euo pipefail
DIR="${1:-${TEST_HOMESERVER_DIR:?give the server folder}}"
case "$DIR" in */.test/homeserver-*) ;; *) echo "refusing: $DIR is not a test homeserver folder" >&2; exit 2;; esac
if [[ -f "$DIR/homeserver.pid" ]]; then
    pid=$(cat "$DIR/homeserver.pid")
    kill "$pid" 2>/dev/null || true
    for _ in $(seq 1 60); do kill -0 "$pid" 2>/dev/null || break; sleep 0.25; done
    kill -9 "$pid" 2>/dev/null || true
fi
rm -rf -- "$DIR"
