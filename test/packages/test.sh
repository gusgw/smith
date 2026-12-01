#!/bin/bash
# Tests a Debian or Fedora package on a fresh machine: install
# the older package, which says to run set-up; set up; upgrade to the newer,
# which runs set-up again with its old answers; remove it, which stops the
# services and keeps the records and the configuration. Run on the host of
# the test machines, with two packages of the program built by
# make packages:
#
#   test/packages/test.sh DISTRO OLDER.deb|rpm NEWER.deb|rpm
#
# DISTRO is debian, ubuntu or fedora, as for vm.sh. The machine is made
# fresh and destroyed again afterwards unless KEEP=1.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
distro=${1:?DISTRO} older=${2:?OLDER} newer=${3:?NEWER}
vm() { "$HERE/vm.sh" "$distro" "$@"; }
pass=0 fail=0
# Each check's command reads its installer's whole output (grep without -q),
# so that the installer is never cut off part-way.
check() { # check DESCRIPTION COMMAND...: run COMMAND in the machine
    local what=$1; shift
    if out=$(vm ssh "$@" 2>&1); then echo "PASS $what"; pass=$((pass + 1))
    else echo "FAIL $what"; printf '%s\n' "$out" | tail -5 | sed 's/^/     /'; fail=$((fail + 1)); fi
}
# The program's name and versions, from the packages' file names.
case $older in
*.deb) name=$(basename "$older" | cut -d_ -f1); v1=$(basename "$older" | cut -d_ -f2 | cut -d- -f1)
       v2=$(basename "$newer" | cut -d_ -f2 | cut -d- -f1)
       install="sudo DEBIAN_FRONTEND=noninteractive apt-get install -y" remove="sudo apt-get remove -y"
       refresh="sudo apt-get update -q" ;;
*.rpm) name=$(basename "$older" | sed 's/-[0-9].*//'); v1=$(basename "$older" | sed "s/^$name-//; s/-.*//")
       v2=$(basename "$newer" | sed "s/^$name-//; s/-.*//")
       install="sudo dnf install -y" remove="sudo dnf remove -y" refresh=true ;;
*) echo "a package is a .deb or a .rpm" >&2; exit 2 ;;
esac

vm destroy >/dev/null 2>&1
vm start || exit 1
vm ssh 'cloud-init status --wait >/dev/null 2>&1; true'
vm ssh "$refresh" >/dev/null 2>&1
vm copy "$older" "$newer" || exit 1
o=$(basename "$older") n=$(basename "$newer")

check "the older package installs and says to run set-up" \
    "$install ./$o 2>&1 | grep 'Now run: sudo $name setup'"
check "the command is on the path and reports $v1" "$name --version | grep -qx '$name $v1'"
check "systemd-nspawn came with it" "command -v systemd-nspawn"
check "set-up passes its checks" \
    "sudo $name setup --homeserver https://matrix.example.org --owner @owner:example.org --endpoint http://127.0.0.1:9/v1 2>&1 | grep 'All checks passed'"
check "the root service answers" "sudo usermod -aG $name tester && sg $name -c '$name status' | grep -q 'No agents yet'"
check "the newer package upgrades it and reruns set-up" \
    "$install ./$n 2>&1 | grep 'Restart each running agent'"
check "the command reports $v2" "$name --version | grep -qx '$name $v2'"
check "the root service still answers" "sg $name -c '$name status' | grep -q 'No agents yet'"
check "removing it says the records are kept" "$remove $name 2>&1 | grep 'records are kept'"
check "the programs and the command are gone" "! ls -la /usr/lib/$name /usr/libexec/$name /usr/bin/$name 2>/dev/null"
check "its services are gone" "! systemctl list-unit-files | grep -q '^$name'"
check "the configuration is kept" "test -f /etc/$name/$name.toml"

echo "$distro: $pass passed, $fail failed"
[ "${KEEP:-}" = 1 ] || vm destroy >/dev/null 2>&1
[ "$fail" = 0 ]
