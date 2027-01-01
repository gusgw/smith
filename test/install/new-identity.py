#!/usr/bin/env python3
"""An owner whose Matrix identity changes, on a fresh machine with two
agents, as after the owner lost every session. Run it where QEMU and KVM
are, as test/install/move.py is run:

    test/install/new-identity.py DISTRO PACKAGE --owner OWNER --standin STANDIN

Both agents answer their owner. One is exported. Then the owner gets a new
identity, and:

- neither agent obeys or answers; the status and the doctor say why;
- the owner compares emoji with one agent, which cannot be started
  meanwhile; it then delivers what it held, once;
- the other takes the new identity from it without being stopped, and
  delivers what it held, once;
- the exported agent, imported now, obeys nobody at first, takes the
  identity in the same way, and answers.

The machine is destroyed afterwards unless KEEP=1.
"""
import argparse
import importlib.util
import json
import os
import re
import secrets
import select
import subprocess
import sys
import tempfile
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("move", HERE / "move.py")
mv = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mv)
rt, check, log, ANSWER = mv.rt, mv.check, mv.log, mv.ANSWER
CHANGED = "your identity has changed"


def as_agent(name):
    """Has the helpers of the other tests speak of this agent."""
    rt.AGENT = mv.AGENT = name
    rt.AGENT_ID = mv.AGENT_ID = f"@{name}:localhost"
    return rt.AGENT_ID


def compare(m, owner, room, who, command, meanwhile):
    """Runs the verify command, with the owner asking to compare from the
    chat. meanwhile is called while the comparison is open."""
    proc = m.popen(command)
    buf, shown, asked, done = "", 0, False, False
    deadline = time.time() + 300
    while time.time() < deadline:
        r, _, _ = select.select([proc.stdout], [], [], 1)
        if r:
            chunk = os.read(proc.stdout.fileno(), 4096)
            if not chunk:
                break
            buf += chunk.decode(errors="replace")
        nl = buf.rfind("\n") + 1
        for line in buf[shown:nl].splitlines():
            log("verify:", line)
        shown = max(shown, nl)
        if "Verify by emoji" in buf and not asked:
            asked = True
            meanwhile()
            mine = [e["description"] for e in owner.cmd(cmd="verify", user=who).get("emoji", [])]
        if "Type yes or no" in buf and not done:
            done = True
            theirs = [d.strip() for _, d in re.findall(r"^\s{6}(\S+)\s{2}(.+)$", buf[buf.rfind("shows these emoji:"):], re.M)]
            same = bool(mine) and mine == theirs
            check("the owner and the agent see the same emoji", same, f"{mine} {theirs}")
            proc.stdin.write(b"yes\n" if same else b"no\n")
            log("owner:", owner.cmd(cmd="confirm" if same else "cancel"))
    try:
        proc.wait(60)
    except subprocess.TimeoutExpired:
        proc.kill()
    return proc.returncode, buf


def until(m, command, wanted, wait):
    """Repeats a command until what it prints satisfies wanted."""
    end = time.time() + wait
    while True:
        _, out = m.sh(command)
        if wanted(out) or time.time() > end:
            return out
        time.sleep(3)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("distro")
    ap.add_argument("package")
    ap.add_argument("--owner", required=True)
    ap.add_argument("--standin", required=True)
    a = ap.parse_args()
    work = Path(tempfile.mkdtemp(prefix="new-identity-"))
    m = rt.Machine(a.distro)
    standin = owner = None
    hs_env = dict(os.environ)
    try:
        out = subprocess.run([str(rt.HOMESERVER / "start.sh")], capture_output=True, text=True, check=True).stdout
        for k, v in re.findall(r"^export (\w+)=(\S+)$", out, re.M):
            hs_env[k] = v
        hs = hs_env["TEST_HOMESERVER_URL"]
        pw = "pw" + secrets.token_urlsafe(18)
        subprocess.run([str(rt.HOMESERVER / "register.sh"), "owner", pw], env=hs_env, check=True, capture_output=True)
        (work / "pw").write_text(f"owner {pw}\n")
        os.chmod(work / "pw", 0o600)
        cfg = (Path(hs_env["TEST_HOMESERVER_DIR"]) / "homeserver.yaml").read_text()
        secret = work / "registration-secret"
        secret.write_text(next(l for l in cfg.splitlines() if l.startswith("registration_shared_secret:")) + "\n")
        os.chmod(secret, 0o600)
        (work / "script.json").write_text(json.dumps({"fallback": ANSWER}))
        mport = rt.free_port()
        standin = subprocess.Popen([a.standin, "-listen", f"127.0.0.1:{mport}", "-model", "standin",
                                    "-script", str(work / "script.json")], stdout=subprocess.PIPE, text=True)
        log("stand-in model:", standin.stdout.readline().strip())
        owner = rt.Owner(a.owner, hs, "@owner:localhost", str(work / "owner"), str(work / "pw"))
        name = mv.install(m, Path(a.package).resolve(), hs.rsplit(":", 1)[1], mport, extra=[secret])
        if not name:
            return 1

        rooms, keys = {}, {}
        for agent in ("probe", "second", "third"):
            who = as_agent(agent)
            room, made, status = rt.make_agent(m, owner, f"mkdir -p ~/{agent} && {name} new {agent} --folder ~/{agent} "
                                               f"--account {who} --model standin --registration-secret ~/registration-secret",
                                               counted=False)
            if not check(f"{agent} is made", status == 0 and f"{agent} is ready" in made and room, made):
                return 1
            rooms[agent] = room
            keys[agent] = (re.search(r"Its password, shown only now[^\n]*\n\s*\n\s*(\S+)", made).group(1),
                           re.search(r"recovery key, shown only now[^\n]*\n\s*\n\s*([^\n]+)", made).group(1).strip())
            rt.ask(owner, room, "hello", f"{agent} answers its owner")
        ok, out = m.sh(f"{name} export third ~/third.tar.gz")
        check("third is exported before the change", ok and "third is marked as moved" in out, out)
        ok, out = m.sh(f"{name} remove third")
        check("the copy left behind is removed", ok, out)

        ans = owner.cmd(cmd="new_identity")
        if not check("the owner gets a new identity", ans.get("new_identity"), ans):
            return 1
        for agent in ("probe", "second"):
            owner.cmd(cmd="send", room=rooms[agent], text=f"sent to {agent} after the change")
        out = until(m, f"{name} status", lambda o: o.count(CHANGED) == 2, 150)
        check("the status says of both agents that the owner's identity has changed", out.count(CHANGED) == 2, out)
        _, out = m.sh(f"{name} doctor")
        check("the doctor names both", out.count("not the one you confirmed by emoji") == 2, out)
        silent = {}
        for agent in ("probe", "second"):
            as_agent(agent)
            silent[agent] = mv.answers(owner, rooms[agent], 15)
        check("neither agent answers", not any(silent.values()), silent)
        _, before = m.sh(f"systemctl show -P InvocationID {name}-box@second.service")

        who = as_agent("probe")

        def meanwhile():
            ok, out = m.sh(f"{name} start probe")
            check("an agent is not started during its comparison", not ok and "is comparing emoji with you" in out, out)

        status, out = compare(m, owner, rooms["probe"], who, f"{name} verify probe", meanwhile)
        check("one agent compares emoji and trusts the new identity", status == 0 and "Verified." in out, out)
        check("the command hands the identity on to the other",
              "second takes your identity from probe, within a minute." in out and "You need not compare emoji with them." in out, out)
        got = mv.answers(owner, rooms["probe"], 25)
        check("the agent that compared emoji delivers what it held, once", got.count(ANSWER) == 1, got)
        as_agent("second")
        got = mv.answers(owner, rooms["second"], 75)
        check("the other takes it by itself, and delivers what it held, once", got.count(ANSWER) == 1, got)
        _, out = m.sh(f"{name} status; {name} doctor")
        check("the status and the doctor find nothing wrong any more", CHANGED not in out and "not the one you confirmed" not in out, out)
        _, after = m.sh(f"systemctl show -P InvocationID {name}-box@second.service")
        check("it was not stopped for that", before.strip() and before == after, f"{before} {after}")
        for agent in ("probe", "second"):
            as_agent(agent)
            rt.ask(owner, rooms[agent], "and again", f"{agent} answers as before")

        # An agent that was away while its owner's identity changed.
        as_agent("third")
        status, out = mv.drive(m, f"{name} import ~/third.tar.gz", [
            ("Where does the project go on this machine?", "/home/tester/third-again"), ("Make third here with all of this?", "yes"),
            ("assword", keys["third"][0]), ("ecovery key", keys["third"][1])])
        check("the agent exported before the change is imported after it", status == 0 and "third is ready on this machine" in out, out)
        owner.cmd(cmd="send", room=rooms["third"], text="after the import")
        out = until(m, f"{name} status", lambda o: CHANGED in o, 100)
        check("it does not trust the new identity by itself, and the status says so", CHANGED in out, out)
        check("it answers nobody", not mv.answers(owner, rooms["third"], 15), out)
        ok, out = m.sh(f"{name} verify --from probe")
        check("it is handed the identity, and the others have it already",
              ok and "third takes your identity from probe, within a minute." in out and "second trusts this identity already." in out, out)
        got = mv.answers(owner, rooms["third"], 75)
        check("it then delivers what it held, once", got.count(ANSWER) == 1, got)

        return 0 if all(rt.results) else 1
    finally:
        if owner:
            owner.close()
        if standin:
            standin.kill()
        subprocess.run([str(rt.HOMESERVER / "stop.sh")], env=hs_env, capture_output=True)
        if os.environ.get("KEEP") != "1":
            m.run("destroy")
        passed = sum(rt.results)
        print(f"{a.distro}: {passed} passed, {len(rt.results) - passed} failed", flush=True)


if __name__ == "__main__":
    sys.exit(main())
