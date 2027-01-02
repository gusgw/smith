#!/bin/bash
# Install the built programs on this machine.
#
#   sudo ./install.sh [NAME [PREFIX]]          from a release package
#   sudo scripts/install.sh NAME [PREFIX]      from a built source tree
#
# The programs are found in bin/ beside this script, or one folder up. NAME
# is the program's name, found from those programs unless given; PREFIX is
# /usr/local unless given. The programs go into PREFIX/lib/NAME and the
# command into PREFIX/bin/NAME. Then run: sudo NAME setup
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
BIN="$HERE/bin"
[[ -d $BIN ]] || BIN="$(dirname "$HERE")/bin"
if [[ -z ${1:-} ]]; then
    sup=("$BIN"/*-supervisor)
    [[ -x ${sup[0]} ]] || { echo "no programs in $BIN; run make build first" >&2; exit 1; }
    set -- "$(basename "${sup[0]}" -supervisor)" "${@:2}"
fi
NAME=$1
PREFIX=${2:-/usr/local}
[[ $EUID -eq 0 ]] || { echo "run it with sudo" >&2; exit 1; }
for p in "$NAME" "${NAME}d" "$NAME-bridge" "$NAME-judge" "$NAME-matrix" "$NAME-supervisor" "$NAME-restrict" "$NAME-ssh"; do
    [[ -x "$BIN/$p" ]] || { echo "$BIN/$p is missing; run make build first" >&2; exit 1; }
done
LIB="$PREFIX/lib/$NAME"
install -d -m 0755 "$LIB" "$PREFIX/bin"
for p in "$NAME" "${NAME}d" "$NAME-bridge" "$NAME-judge" "$NAME-matrix" "$NAME-supervisor" "$NAME-restrict" "$NAME-ssh"; do
    install -m 0755 "$BIN/$p" "$LIB/$p"
    echo "installed $LIB/$p"
done
ln -sfn "$LIB/$NAME" "$PREFIX/bin/$NAME"
echo "linked $PREFIX/bin/$NAME"
echo "Now run: sudo $NAME setup"
