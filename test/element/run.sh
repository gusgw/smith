#!/bin/bash
# Run the tests that drive a real Element, all of them or those named:
#
#   test/element/run.sh              every test
#   test/element/run.sh emoji poll   test_emoji.py and test_poll.py
#
# The first run downloads Element, Playwright, its browser and the homeserver
# into cache folders, and installs nothing on the machine. See README.md.
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(git -C "$HERE" rev-parse --show-toplevel)"

tests=("$@")
if [[ ${#tests[@]} -eq 0 ]]; then
    for f in "$HERE"/test_*.py; do
        f=${f##*/test_}
        tests+=("${f%.py}")
    done
fi
for t in "${tests[@]}"; do
    [[ -f "$HERE/test_$t.py" ]] || { echo "there is no test $t in $HERE" >&2; exit 2; }
done

"$HERE/fetch-element.sh" >/dev/null
{ read -r python; read -r PLAYWRIGHT_BROWSERS_PATH; } < <("$HERE/python-env.sh")
[[ -x $python ]] || { echo "no Python environment for the tests" >&2; exit 1; }
export PLAYWRIGHT_BROWSERS_PATH

# The programs the tests run, built from this tree.
bin="$(mktemp -d)"
trap 'rm -rf "$bin"' EXIT
if [[ -z ${KEYHOLDER_BIN:-} ]]; then
    (cd "$ROOT/matrix" && cargo build --locked -q -p keyholder)
    export KEYHOLDER_BIN="${CARGO_TARGET_DIR:-$ROOT/matrix/target}/debug/keyholder"
fi
(cd "$ROOT" && go build -o "$bin/" ./cmd/bridge ./test/standin/cmd ./test/element/boxside)
mv "$bin/cmd" "$bin/standin"
export ELEMENT_TEST_BIN="$bin"
export OPENCODE_BIN="${OPENCODE_BIN:-$("$ROOT/scripts/fetch-opencode.sh")}"

failed=()
for t in "${tests[@]}"; do
    "$python" -B "$HERE/test_$t.py" || failed+=("$t")
done
if [[ ${#failed[@]} -gt 0 ]]; then
    echo "element tests: ${#failed[@]} of ${#tests[@]} failed: ${failed[*]}" >&2
    exit 1
fi
echo "element tests: all ${#tests[@]} passed"
