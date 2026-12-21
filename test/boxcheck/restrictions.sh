#!/bin/bash
# Every process in an agent's box carries the agent's restrictions. Run it on the agent's machine as the agent's owner, who needs
# sudo to read other accounts' process status:
#
#   test/boxcheck/restrictions.sh NAME AGENT
#
# NAME is the program's name, from which the commands and units come. It
# attaches a terminal to the agent and opens the owner's shell in its box
# for a few seconds, then compares every process in the box with the
# agent's OpenCode server: its capabilities, its no-new-privileges flag and
# its system-call filter, as the kernel reports them. Only the box's inside is compared: its "payload" control group, not
# the container manager that runs on the host beside it, and not the box's
# stub init, which the manager starts before any of the program's. It
# fails if any process differs, or if the attached terminal or the shell is
# not found.
set -u
name=${1:?give the program name}
agent=${2:?give the agent}
fields='^(CapEff|CapPrm|CapBnd|NoNewPrivs|Seccomp|Seccomp_filters):'
( timeout 15 script -qfc "$name attach $agent" /dev/null >/dev/null 2>&1 & )
( timeout 15 script -qfc "$name shell $agent" /dev/null >/dev/null 2>&1 & )
sleep 6
cg=$(systemctl show -p ControlGroup --value "$name-box@$agent.service")
[[ -n $cg ]] || { echo "no box for $agent"; exit 2; }
declare -A status cmd
for f in $(find "/sys/fs/cgroup$cg/payload" -name cgroup.procs); do
    for pid in $(cat "$f"); do
        [[ $(cat "/proc/$pid/comm" 2>/dev/null) == "(sd-stubinit)" ]] && continue
        st=$(sudo -n grep -E "$fields" "/proc/$pid/status" 2>/dev/null | awk '{printf "%s%s ", $1, $2}')
        [[ -n $st ]] || continue
        status[$pid]=$st
        cmd[$pid]=$(tr '\0' ' ' < "/proc/$pid/cmdline" | cut -c1-70)
    done
done
server="" terminal="" shell=""
for pid in "${!cmd[@]}"; do
    case "${cmd[$pid]}" in
        *opencode\ serve*) server=$pid ;;
        *opencode\ --server*) terminal=$pid ;;
        *bash\ --rcfile*) shell=$pid ;;
    esac
done
[[ -n $server ]] || { echo "the agent's OpenCode is not running"; exit 2; }
[[ -n $terminal ]] || { echo "no attached terminal was found"; exit 1; }
[[ -n $shell ]] || { echo "no shell was found"; exit 1; }
echo "the agent's OpenCode: ${status[$server]}"
failed=0
for pid in "${!cmd[@]}"; do
    if [[ ${status[$pid]} == "${status[$server]}" ]]; then
        echo "same:      ${cmd[$pid]}"
    else
        echo "DIFFERENT: ${cmd[$pid]}: ${status[$pid]}"
        failed=1
    fi
done
[[ $failed == 0 ]] && echo "PASSED: every process in the box carries the agent's restrictions"
exit $failed
