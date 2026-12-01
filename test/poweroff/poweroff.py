#!/usr/bin/env python3
"""A hard power-off test of the key holder in a virtual machine.

It runs outside the machine, with the scripted owner, and controls the
machine through commands given on the command line:

    poweroff.py --owner-bin PATH --store DIR --recovery-key FILE \\
        --password-file FILE --homeserver URL --owner @owner:server \\
        --room '!room:server' --account @agent:server \\
        --kill CMD --start CMD --ready CMD --log-check CMD [--rounds 6]

--kill cuts the machine's power, such as by killing its QEMU process;
--start starts it; --ready succeeds once it answers; --log-check prints the
key holder's log since the last boot, and --status the program's status.

In each round the owner sends a numbered message and waits for its answer,
then sends another and cuts the power within a few seconds, sends one more
while the machine is down, and starts it again; the agent starts at boot.
The run passes if every message is answered exactly once, the agent's
account keeps the devices it had (a new one would mean a lost store), and
the key holder's log shows no store errors.
"""
import argparse
import json
import os
import random
import re
import subprocess
import sys
import threading
import time

ERRORS = re.compile(r"(?i)corrupt|malformed|database disk image|store error|panicked|opening the key holder's records")


def log(*a):
    print(time.strftime("%H:%M:%S"), *a, flush=True)


class Owner:
    def __init__(self, a):
        env = dict(os.environ, OWNER_RECOVERY_KEY_FILE=a.recovery_key)
        self.p = subprocess.Popen(
            [a.owner_bin, a.homeserver, a.owner, a.store, a.password_file],
            env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL, text=True)
        self.lock = threading.Lock()
        log("owner:", json.loads(self.p.stdout.readline()))
        time.sleep(5)

    def cmd(self, **kw):
        with self.lock:
            self.p.stdin.write(json.dumps(kw) + "\n")
            self.p.stdin.flush()
            return json.loads(self.p.stdout.readline())

    def close(self):
        self.p.stdin.write('{"cmd":"quit"}\n')
        self.p.stdin.flush()
        self.p.wait(10)


def sh(cmd, timeout=600):
    return subprocess.run(cmd, shell=True, capture_output=True, text=True, timeout=timeout)


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    for opt in ["owner-bin", "store", "recovery-key", "password-file", "homeserver", "owner",
                "room", "account", "kill", "start", "ready", "log-check", "status"]:
        p.add_argument("--" + opt, required=True)
    p.add_argument("--rounds", type=int, default=6)
    a = p.parse_args()

    owner = Owner(a)
    answers = {}

    def collect(seconds):
        end = time.time() + seconds
        while time.time() < end:
            ans = owner.cmd(cmd="wait_message", room=a.room, **{"from": a.account},
                            timeout=max(1, int(min(30, end - time.time()))))
            # Counted by event: the scripted owner can see one event twice,
            # as when it decrypts it again after a delay.
            if "event" in ans and not ans.get("edits"):
                for x in {int(x) for x in re.findall(r"\b\d+\b", ans.get("body", ""))}:
                    answers.setdefault(x, set()).add(ans["event"])
                    log(f"answer {x} in {ans['event']}")

    def send(n):
        ans = owner.cmd(cmd="send", room=a.room, text=f"Message {n}. Reply with just the number {n}.")
        # A send the homeserver refused or never answered was never a message.
        if "error" in ans:
            unsent.append(n)
            log(f"not sent {n}: {ans['error'][:80]}")
            return
        sent[n] = time.time()
        log(f"sent {n}")

    # Answers still on their way from an earlier run are not this run's.
    stale = 0
    while "event" in owner.cmd(cmd="wait_message", room=a.room, **{"from": a.account}, timeout=20):
        stale += 1
    log(f"passed over {stale} earlier message(s) from the agent")

    devices = lambda: sorted(d["id"] for d in owner.cmd(cmd="devices", user=a.account).get("devices", []))
    before = devices()
    log("the agent's devices:", before)
    sent, unsent, n = {}, [], 0
    for r in range(1, a.rounds + 1):
        n += 1
        send(n)
        collect(60)
        n += 1
        send(n)
        time.sleep(random.uniform(0, 5))
        log(f"round {r}: power cut", sh(a.kill).returncode)
        time.sleep(5)
        n += 1
        send(n)
        log(f"round {r}: start", sh(a.start).returncode)
        for _ in range(100):
            if sh(a.ready, timeout=30).returncode == 0:
                break
            time.sleep(3)
        log(f"round {r}: up")
        collect(240)
    collect(120)
    after = devices()
    once = [k for k in sent if len(answers.get(k, [])) == 1]
    more = [k for k in sent if len(answers.get(k, [])) > 1]
    lost = [k for k in sent if not answers.get(k)]
    errors = [l for l in sh(a.log_check).stdout.splitlines() if ERRORS.search(l)]
    status = sh(a.status).stdout.strip()
    owner.close()
    print(f"\nRounds: {a.rounds}. Messages: {len(sent)}. Answered once: {len(once)}. "
          f"More than once: {sorted(more)}. Not answered: {sorted(lost)}.")
    if unsent:
        print(f"Not sent, the homeserver failing: {unsent}.")
    print(f"The agent's devices before: {before}; after: {after}.")
    print(f"Store errors in the key holder's log: {len(errors)}.")
    for e in errors[:10]:
        print("  " + e)
    print("Status:", status)
    ok = not more and not lost and before == after and not errors
    print("PASSED" if ok else "FAILED")
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
