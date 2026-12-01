#!/bin/bash
# Start, use and stop the test homeserver ten times in a row (plan 0.5).
set -euo pipefail
cd "$(dirname "$0")"
for i in $(seq 1 10); do
    eval "$(./start.sh)"
    ./register.sh "user$i" "pass-$i-$RANDOM" >/dev/null
    ./stop.sh
    [[ ! -e "$TEST_HOMESERVER_DIR" ]] || { echo "run $i left $TEST_HOMESERVER_DIR behind" >&2; exit 1; }
    echo "run $i: ok"
done
