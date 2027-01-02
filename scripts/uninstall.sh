#!/bin/bash
# Remove what install.sh and setup added.
#
#   sudo ./uninstall.sh [NAME] [PREFIX] [--purge]       from a release package
#   sudo scripts/uninstall.sh NAME [PREFIX] [--purge]   from a source tree
#
# NAME is found from the programs beside this script, or in bin/ beside it
# or one folder up, unless given. --keep-programs leaves the programs to a
# package manager, which removes them itself.
#
# It stops and removes the units, the programs and the command. Agents'
# records, state and the configuration stay unless --purge is given, which
# also removes the group. So does each agent's start at boot, a link that
# systemd passes over while the units are gone and that works again once
# set-up has written them. Agents' Matrix accounts and devices remain on the
# homeserver.
set -euo pipefail
if [[ -z ${1:-} || $1 == -* || $1 == /* ]]; then
    HERE="$(cd "$(dirname "$0")" && pwd)"
    found=""
    for f in "$HERE"/*-supervisor "$HERE"/bin/*-supervisor "$(dirname "$HERE")"/bin/*-supervisor; do
        [[ -x $f ]] && { found=$(basename "$f" -supervisor); break; }
    done
    [[ -n $found ]] || { echo "give the program name: sudo $0 NAME" >&2; exit 1; }
    set -- "$found" "$@"
fi
NAME=$1
PREFIX=/usr/local
PURGE=no
PROGRAMS=remove
for a in "${@:2}"; do
    case "$a" in --purge) PURGE=yes ;; --keep-programs) PROGRAMS=keep ;; *) PREFIX=$a ;; esac
done
[[ $EUID -eq 0 ]] || { echo "run it with sudo" >&2; exit 1; }
for unit in $(systemctl list-units --all --no-legend --plain "$NAME-*" "${NAME}d.*" 2>/dev/null | awk '{print $1}'); do
    systemctl stop "$unit" 2>/dev/null && echo "stopped $unit" || true
done
# Links left by an earlier removal go too, which systemctl may not know.
[[ $PURGE == yes ]] && rm -f /etc/systemd/system/*.wants/"$NAME"-agent@*.service
systemctl disable "${NAME}d.socket" 2>/dev/null || true
# The ssh filters are owners' user services: stop them in each signed-in
# owner's service manager, and with --purge end their start at login.
for u in $(loginctl list-users --no-legend 2>/dev/null | awk '{print $2}'); do
    for unit in $(systemctl --user -M "$u@" list-units --all --no-legend --plain "$NAME-ssh@*" 2>/dev/null | awk '{print $1}'); do
        systemctl --user -M "$u@" stop "$unit" 2>/dev/null && echo "stopped $unit for $u" || true
    done
    if [[ $PURGE == yes ]]; then
        # As the owner, whose folder it is.
        runuser -u "$u" -- sh -c 'rm -f "$(getent passwd "$(id -u)" | cut -d: -f6)"/.config/systemd/user/*.wants/"$0"-ssh@*.service' "$NAME" || true
    fi
done
for f in /etc/systemd/system/${NAME}d.socket /etc/systemd/system/${NAME}d.service \
         /etc/systemd/system/$NAME-matrix@.socket /etc/systemd/system/$NAME-matrix@.service \
         /etc/systemd/system/$NAME-bridge@.service /etc/systemd/system/$NAME-agent@.service \
         /etc/systemd/user/$NAME-ssh@.service; do
    [[ -e "$f" ]] && rm -f "$f" && echo "removed $f"
done
systemctl daemon-reload
# set-up's root for Guix's garbage collector, when Guix installed the programs.
[[ -L /var/guix/gcroots/$NAME ]] && rm -f "/var/guix/gcroots/$NAME" && echo "removed /var/guix/gcroots/$NAME"
if [[ $PROGRAMS == remove ]]; then
    rm -f "$PREFIX/bin/$NAME" && echo "removed $PREFIX/bin/$NAME"
    rm -rf "$PREFIX/lib/$NAME" && echo "removed $PREFIX/lib/$NAME"
fi
rm -rf "/run/$NAME"
if [[ $PURGE == yes ]]; then
    for d in "/var/lib/$NAME/agents"/*/; do
        a=$(basename "$d")
        # userdel refuses an account with a process still running, such as
        # a key holder command left by an interrupted new.
        for u in "$NAME-k-$a" "$NAME-b-$a" "$NAME-j-$a"; do
            id "$u" >/dev/null 2>&1 || continue
            pkill -KILL -u "$u" 2>/dev/null && sleep 1
            userdel "$u" && echo "removed the account $u"
        done
    done 2>/dev/null || true
    rm -rf "/var/lib/$NAME" "/etc/$NAME" && echo "removed /var/lib/$NAME and /etc/$NAME"
    getent group "$NAME" >/dev/null && groupdel "$NAME" && echo "removed the group $NAME"
fi
echo "done"
