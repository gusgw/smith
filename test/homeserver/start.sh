#!/bin/bash
# Start a disposable Synapse homeserver for tests, on a random port on
# 127.0.0.1, with an SQLite database and no federation.
#
#   eval "$(test/homeserver/start.sh)"   # sets TEST_HOMESERVER_URL and TEST_HOMESERVER_DIR
#
# The Python environment is kept in a cache folder and reused; each server's
# data lives in .test/ in the repository (ignored by git) and is removed by
# stop.sh.
set -euo pipefail
SYNAPSE_VERSION=1.164.2
ROOT="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
VENV="${TEST_HOMESERVER_VENV:-${XDG_CACHE_HOME:-$HOME/.cache}/test-homeserver/synapse-$SYNAPSE_VERSION}"

if [[ ! -x "$VENV/bin/python" ]] || ! "$VENV/bin/python" -c 'import synapse' 2>/dev/null; then
    uv venv -q --python 3 "$VENV" >&2
    uv pip install -q --python "$VENV/bin/python" "matrix-synapse==$SYNAPSE_VERSION" >&2
fi

PORT=$("$VENV/bin/python" -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
DIR="$ROOT/.test/homeserver-$PORT"
mkdir -p "$DIR"
"$VENV/bin/python" -m synapse.app.homeserver --server-name localhost --report-stats=no \
    --config-path "$DIR/homeserver.yaml" --data-directory "$DIR" --generate-config >/dev/null

"$VENV/bin/python" - "$DIR/homeserver.yaml" "$PORT" <<'PY'
import sys, yaml
path, port = sys.argv[1], int(sys.argv[2])
c = yaml.safe_load(open(path))
# Keep the server's log in its own folder, never in the caller's folder.
logcfg_path = c["log_config"]
logcfg = yaml.safe_load(open(logcfg_path))
for h in logcfg.get("handlers", {}).values():
    if "filename" in h:
        h["filename"] = path.rsplit("/", 1)[0] + "/homeserver.log"
yaml.safe_dump(logcfg, open(logcfg_path, "w"))
c["listeners"] = [{"port": port, "bind_addresses": ["127.0.0.1"], "type": "http", "tls": False,
                   "x_forwarded": False, "resources": [{"names": ["client"], "compress": False}]}]
c["pid_file"] = path.rsplit("/", 1)[0] + "/homeserver.pid"
c["enable_registration"] = False
c["trusted_key_servers"] = []
c["suppress_key_server_warning"] = True
c["federation_domain_whitelist"] = []
c["presence"] = {"enabled": False}
fast = {"per_second": 1000, "burst_count": 1000}
for k in ["rc_message", "rc_registration", "rc_login", "rc_joins", "rc_invites",
          "rc_3pid_validation", "rc_admin_redaction", "rc_key_requests"]:
    c[k] = fast
c["rc_login"] = {"address": fast, "account": fast, "failed_attempts": fast}
c["rc_joins"] = {"local": fast, "remote": fast}
c["rc_invites"] = {"per_room": fast, "per_user": fast, "per_issuer": fast}
yaml.safe_dump(c, open(path, "w"))
PY

"$VENV/bin/python" -m synapse.app.homeserver -c "$DIR/homeserver.yaml" --daemonize >/dev/null
for _ in $(seq 1 120); do
    if curl -sf "http://127.0.0.1:$PORT/_matrix/client/versions" >/dev/null; then
        echo "export TEST_HOMESERVER_URL=http://127.0.0.1:$PORT"
        echo "export TEST_HOMESERVER_DIR=$DIR"
        exit 0
    fi
    sleep 0.5
done
echo "test homeserver did not start; see $DIR/homeserver.log" >&2
exit 1
