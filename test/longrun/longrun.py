#!/usr/bin/env python3
"""A long run of one agent, with random kills.

It runs on the agent's machine, as the account that owns the scripted
owner's store, and needs sudo without a password to kill the agent's parts.

    longrun.py run --name NAME --agent AGENT --account @agent:server \\
        --room '!room:server' --homeserver URL --owner @owner:server \\
        --owner-bin PATH --store DIR --recovery-key FILE --password-file FILE \\
        --log FILE [--every 900] [--kill-every 7200] [--days 7]
    longrun.py report --log FILE

NAME is the program's name, from which the services' names come:
NAME-matrix@AGENT (the key holder), NAME-bridge@AGENT, NAME-box@AGENT and
NAMEd (the root service). Every --every seconds the scripted owner sends a
numbered message asking for the number back. At random, on average every
--kill-every seconds, one part is killed with SIGKILL; half the kills land a
few seconds after a message, while it is in flight. OpenCode is found inside
the box's own control group, so no other program on the machine is touched.

Everything goes to the log, one JSON object per line, and a restarted run
carries on from the log's last number. report accounts for every message:
answered once, answered more than once, or not answered.
"""
import argparse
import json
import os
import random
import re
import statistics
import subprocess
import sys
import threading
import time

# A message not answered this long before the log ends counts as lost.
GRACE = 2 * 3600


def write(log, **rec):
    rec["t"] = round(time.time(), 3)
    with open(log, "a") as f:
        f.write(json.dumps(rec) + "\n")


def read(log):
    try:
        with open(log) as f:
            return [json.loads(line) for line in f if line.strip()]
    except FileNotFoundError:
        return []


class Owner:
    """The scripted owner, over its JSON lines."""

    def __init__(self, a):
        env = dict(os.environ, OWNER_RECOVERY_KEY_FILE=a.recovery_key,
                   OWNER_DEVICE_NAME="scripted owner, long run")
        self.p = subprocess.Popen(
            [a.owner_bin, a.homeserver, a.owner, a.store, a.password_file],
            env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL, text=True)
        self.lock = threading.Lock()
        self.ready = json.loads(self.p.stdout.readline())

    def cmd(self, **kw):
        with self.lock:
            self.p.stdin.write(json.dumps(kw) + "\n")
            self.p.stdin.flush()
            line = self.p.stdout.readline()
        if not line:
            raise RuntimeError("the scripted owner stopped")
        return json.loads(line)


def opencode_pids(name, agent):
    """OpenCode's processes in the agent's box, from the box's control group."""
    cg = subprocess.run(["systemctl", "show", "-p", "ControlGroup", "--value",
                         f"{name}-box@{agent}.service"],
                        capture_output=True, text=True).stdout.strip()
    pids = []
    if not cg:
        return pids
    for root, _, files in os.walk("/sys/fs/cgroup" + cg):
        if "cgroup.procs" not in files:
            continue
        try:
            with open(os.path.join(root, "cgroup.procs")) as f:
                for pid in f.read().split():
                    with open(f"/proc/{pid}/comm") as c:
                        if c.read().strip() == "opencode":
                            pids.append(pid)
        except OSError:
            continue
    return pids


def kill(a, part):
    units = {"keyholder": f"{a.name}-matrix@{a.agent}.service",
             "bridge": f"{a.name}-bridge@{a.agent}.service",
             "root": f"{a.name}d.service"}
    if part in units:
        r = subprocess.run(["sudo", "-n", "systemctl", "kill", "-s", "KILL", units[part]],
                           capture_output=True, text=True)
        return r.returncode == 0, r.stderr.strip()
    pids = opencode_pids(a.name, a.agent)
    if not pids:
        return False, "no OpenCode process found in the box"
    r = subprocess.run(["sudo", "-n", "kill", "-KILL", *pids], capture_output=True, text=True)
    return r.returncode == 0, r.stderr.strip() or "pids " + " ".join(pids)


def run(a):
    sent = [r["n"] for r in read(a.log) if r["kind"] == "sent"]
    n = max(sent, default=0)
    owner = Owner(a)
    write(a.log, kind="start", device=owner.ready.get("device"), next=n + 1)
    end = time.time() + a.days * 86400
    next_send = time.time() + 30
    next_kill = time.time() + random.expovariate(1 / a.kill_every)
    in_flight_kill = None
    while time.time() < end:
        now = time.time()
        if now >= next_send:
            n += 1
            ans = owner.cmd(cmd="send", room=a.room,
                            text=f"Message {n}. Reply with just the number {n}.")
            write(a.log, kind="sent", n=n, event=ans.get("event"), error=ans.get("error"))
            next_send = now + a.every
            # Half the kills wait for the next message and land in its flight.
            if in_flight_kill == "armed":
                in_flight_kill = now + random.uniform(1, 8)
        if in_flight_kill not in (None, "armed") and time.time() >= in_flight_kill:
            part = random.choice(["keyholder", "bridge", "opencode", "root"])
            ok, detail = kill(a, part)
            write(a.log, kind="kill", part=part, ok=ok, detail=detail, in_flight=True)
            in_flight_kill = None
        if time.time() >= next_kill:
            if random.random() < 0.5:
                in_flight_kill = "armed"
            else:
                part = random.choice(["keyholder", "bridge", "opencode", "root"])
                ok, detail = kill(a, part)
                write(a.log, kind="kill", part=part, ok=ok, detail=detail, in_flight=False)
            next_kill = time.time() + random.expovariate(1 / a.kill_every)
        wait = max(1, min(next_send, next_kill) - time.time())
        if in_flight_kill not in (None, "armed"):
            wait = max(1, min(wait, in_flight_kill - time.time()))
        ans = owner.cmd(cmd="wait_message", room=a.room, **{"from": a.account},
                        timeout=int(min(wait, 60)))
        if "event" in ans:
            nums = sorted({int(x) for x in re.findall(r"\b\d+\b", ans.get("body", ""))})
            write(a.log, kind="reply", event=ans["event"], edits=ans.get("edits"),
                  numbers=nums, body=ans.get("body", "")[:200])
        elif "error" in ans:
            write(a.log, kind="error", error=ans["error"])
            time.sleep(5)
    write(a.log, kind="end")


def report(a):
    recs = read(a.log)
    if not recs:
        sys.exit("the log is empty")
    last = recs[-1]["t"]
    # A send the homeserver refused or never answered was never a message.
    sent = {r["n"]: r["t"] for r in recs if r["kind"] == "sent" and not r.get("error")}
    unsent = sorted(r["n"] for r in recs if r["kind"] == "sent" and r.get("error"))
    # Counted by event: the scripted owner can see one event twice, as when
    # it decrypts it again after a delay.
    answers = {n: {} for n in sent}
    for r in recs:
        if r["kind"] == "reply" and not r.get("edits"):
            for x in r["numbers"]:
                if x in answers:
                    answers[x].setdefault(r["event"], r["t"])
    once = [n for n, ts in answers.items() if len(ts) == 1]
    more = [n for n, ts in answers.items() if len(ts) > 1]
    lost = [n for n, ts in answers.items() if not ts and sent[n] < last - GRACE]
    waiting = [n for n, ts in answers.items() if not ts and sent[n] >= last - GRACE]
    delays = [min(ts.values()) - sent[n] for n, ts in answers.items() if ts]
    kills = [r for r in recs if r["kind"] == "kill"]
    starts = [r for r in recs if r["kind"] == "start"]
    gaps = sorted((b["t"] - a_["t"] for a_, b in zip(recs, recs[1:])), reverse=True)[:3]
    hours = (last - recs[0]["t"]) / 3600
    print(f"Run of {hours:.1f} hours, from {time.ctime(recs[0]['t'])} to {time.ctime(last)}.")
    print(f"Messages sent: {len(sent)}. Answered once: {len(once)}. "
          f"Answered more than once: {len(more)}. Not answered: {len(lost)}. "
          f"Too recent to judge: {len(waiting)}.")
    if unsent:
        print(f"Not sent, the homeserver failing: {len(unsent)} ({' '.join(map(str, unsent))}).")
    if more:
        print("Answered more than once:", " ".join(map(str, sorted(more))))
    if lost:
        print("Not answered:", " ".join(map(str, sorted(lost))))
    if delays:
        print(f"Time to the first answer: median {statistics.median(delays):.0f} s, "
              f"longest {max(delays):.0f} s.")
    by = {}
    for k in kills:
        key = (k["part"], k["in_flight"], k["ok"])
        by[key] = by.get(key, 0) + 1
    print(f"Kills: {len(kills)}.")
    for (part, flight, ok), c in sorted(by.items()):
        print(f"  {part}, {'in flight' if flight else 'between messages'}"
              f"{'' if ok else ', failed'}: {c}")
    print(f"Starts of the run (1 is a run never interrupted): {len(starts)}.")
    print("Longest silences in the log:", ", ".join(f"{g / 60:.0f} min" for g in gaps))
    return 1 if lost or more else 0


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="what", required=True)
    r = sub.add_parser("run")
    for opt in ["name", "agent", "account", "room", "homeserver", "owner",
                "owner-bin", "store", "recovery-key", "password-file", "log"]:
        r.add_argument("--" + opt, required=True)
    r.add_argument("--every", type=float, default=900)
    r.add_argument("--kill-every", type=float, default=7200)
    r.add_argument("--days", type=float, default=7)
    q = sub.add_parser("report")
    q.add_argument("--log", required=True)
    a = p.parse_args()
    sys.exit(run(a) if a.what == "run" else report(a))


if __name__ == "__main__":
    main()
