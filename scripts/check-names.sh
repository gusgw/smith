#!/bin/bash
# Fail if any name from the owner's private list (host names, domains,
# Matrix ids, addresses) appears in tracked files outside docs/.
# The list lives outside the repository; set NAMES_FILE to its path.
# Each non-empty line not starting with '#' is matched as a whole word or
# address, ignoring case.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
NAMES_FILE="${NAMES_FILE:-../names-to-keep-out.txt}"
if [[ ! -r "$NAMES_FILE" ]]; then
    if [[ "${ALLOW_MISSING_NAMES:-}" == 1 ]]; then
        echo "check-names: no list at $NAMES_FILE; skipped" >&2
        exit 0
    fi
    echo "check-names: no list at $NAMES_FILE (set NAMES_FILE, or ALLOW_MISSING_NAMES=1)" >&2
    exit 2
fi
found=0
while IFS= read -r entry; do
    [[ -z "$entry" || "$entry" == \#* ]] && continue
    if git ls-files -z -- . ':!:docs/' | xargs -0 grep -n -i -w -F -- "$entry" 2>/dev/null; then
        found=1
    fi
done < "$NAMES_FILE"
if [[ $found -ne 0 ]]; then
    echo "check-names: names from the private list appear above" >&2
    exit 1
fi
echo "check-names: clean"
