#!/bin/bash
# Register a user on a test homeserver.
#   test/homeserver/register.sh USER PASSWORD [--admin]
# Uses $TEST_HOMESERVER_URL and $TEST_HOMESERVER_DIR from start.sh.
set -euo pipefail
: "${TEST_HOMESERVER_URL:?}" "${TEST_HOMESERVER_DIR:?}"
VENV="${TEST_HOMESERVER_VENV:-${XDG_CACHE_HOME:-$HOME/.cache}/test-homeserver/synapse-1.164.2}"
admin=--no-admin; [[ "${3:-}" == --admin ]] && admin=--admin
"$VENV/bin/register_new_matrix_user" -c "$TEST_HOMESERVER_DIR/homeserver.yaml" \
    -u "$1" -p "$2" "$admin" "$TEST_HOMESERVER_URL" >/dev/null
echo "@$1:localhost"
