#!/bin/bash
# Make a Python environment with the pinned Playwright and its headless
# browser in a cache folder, and print two lines: the Python to run the tests
# with, and the folder of the browsers. Nothing is installed on the machine.
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
pin="$(sha256sum "$HERE/requirements.txt" | cut -c1-12)"
DIR="${XDG_CACHE_HOME:-$HOME/.cache}/element-web/python-$pin"
export PLAYWRIGHT_BROWSERS_PATH="$DIR/browsers"
if [[ ! -f "$DIR/ready" ]]; then
    rm -rf "$DIR"
    uv venv -q --python 3 "$DIR/venv" >&2
    uv pip install -q --python "$DIR/venv/bin/python" -r "$HERE/requirements.txt" >&2
    "$DIR/venv/bin/python" -m playwright install --only-shell chromium >&2
    touch "$DIR/ready"
fi
echo "$DIR/venv/bin/python"
echo "$PLAYWRIGHT_BROWSERS_PATH"
