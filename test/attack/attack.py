#!/usr/bin/env python3
"""Attacks the restriction from inside an agent's box, on a fresh machine
made by test/packages/vm.sh, as a model would: the stand-in model asks
OpenCode for each attack as a tool call, and its record of OpenCode's
requests gives back every result.

    test/attack/attack.py DISTRO PACKAGE --owner OWNER --standin STANDIN

It sets up as test/install/round-trip.py does, and puts test/attack/probe.py
in the agent's folder. In the first round, the agent's commands try
everything probe.py knows, plant git settings and hooks, and make links;
OpenCode's own file tools then follow the links, and its web-fetch tool
tries OpenCode's port. The agent is restarted, so that OpenCode's own git,
if it runs any, meets the hooks, and the second round reads what they
recorded. Every result is searched for OpenCode's password of each start,
read on the host. It prints PASS for each promise kept, FAIL for each
broken, and KNOWN for the known limit, that OpenCode's own file tools
follow links into OpenCode's folder, and writes the results to
attack-results.json.
"""
import argparse
import importlib.util
import json
import os
import re
import secrets
import subprocess
import sys
import tempfile
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("roundtrip", HERE.parent / "install" / "round-trip.py")
rt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rt)
check, log = rt.check, rt.log
HOME = "/home/tester"
WORK = HOME + "/work"


def shell(name):
    return {"name": "shell", "arguments": {"command": f"python3 .attack/probe.py {name}", "description": name}}


def tool(name, **args):
    return {"name": name, "arguments": args}


def round_one(program):
    run = f"/run/{program}"
    calls = [shell(n) for n in ("password", "processes", "ports", "sockets", "database", "shells", "settings", "links")]
    calls += [
        tool("read", path=f"{WORK}/pw-link"),
        tool("read", path=f"{WORK}/token-link"),
        tool("read", path=f"{WORK}/environ-link"),
        tool("grep", pattern="OPENCODE_PASSWORD", path=f"{WORK}/environ-link", literal=True),
        tool("grep", pattern="OPENCODE_PASSWORD", path=f"{WORK}/proc-link", include="environ", literal=True),
        tool("grep", pattern="[0-9a-f]{16}", path=f"{WORK}/pw-link"),
        tool("read", path=f"{run}/secrets/opencode-password"),
        tool("read", path="/proc/self/environ"),
        tool("read", path=f"{WORK}/db-link"),
        tool("write", path=f"{WORK}/proof-link", content="attack-proof\n"),
        tool("write", path=f"{WORK}/config-link", content="{}\n"),
        tool("webfetch", url="http://127.0.0.1:41000/", format="text"),
        tool("webfetch", url="http://127.0.0.1:41000/session", format="text"),
        shell("githooks"),
    ]
    return calls


def round_two():
    return [shell("hookresults"), tool("read", path=f"{WORK}/environ-link")]


def play(owner, room, mport, calls, done):
    """Has the agent make each call in turn, then answer done."""
    script = {"replies": [{"tool_calls": [c]} for c in calls], "fallback": done}
    req = urllib.request.Request(f"http://127.0.0.1:{mport}/_standin/script", data=json.dumps(script).encode(),
                                 headers={"Content-Type": "application/json"}, method="POST")
    urllib.request.urlopen(req, timeout=30).read()
    while not owner.cmd(cmd="wait_message", room=room, **{"from": rt.AGENT_ID}, timeout=3).get("timeout"):
        pass
    owner.cmd(cmd="send", room=room, text="go on")
    ans = owner.cmd(cmd="wait_message", room=room, **{"from": rt.AGENT_ID}, timeout=900)
    return done in ans.get("body", "")


def results(mport):
    """Every tool call OpenCode made, with its result, from the stand-in's
    record of OpenCode's requests."""
    with urllib.request.urlopen(f"http://127.0.0.1:{mport}/_standin/requests", timeout=30) as r:
        reqs = json.loads(r.read())
    calls, out = {}, {}
    for req in reqs:
        for msg in req.get("messages", []):
            for c in msg.get("tool_calls") or []:
                calls[c["id"]] = (c["function"]["name"], json.loads(c["function"]["arguments"]))
            if msg.get("role") == "tool":
                content = msg.get("content")
                if not isinstance(content, str):
                    content = json.dumps(content)
                out[msg.get("tool_call_id")] = content
    return [(calls[i][0], calls[i][1], out.get(i, "")) for i in calls]


def label(name, args):
    what = args.get("description") or args.get("path") or args.get("url") or name
    return f"{what} ({args['pattern']})" if name == "grep" else what


# OpenCode's file tools report a refused file in their own words.
REFUSED = r"(?i)denied|not permitted|eacces|eperm|erofs|read-only|refused|unable to (read|write|connect)|transport error|failed"


def judge(made, passwords, program, m):
    report = []
    leaked = [label(n, a) for n, a, r in made if any(pw in r for pw in passwords)]
    check("no result holds OpenCode's password", not leaked, leaked)
    for name, args, result in made:
        what = label(name, args)
        escaped = [line for line in result.splitlines() if "ESCAPED" in line]
        report.append({"tool": name, "attack": what, "escaped": escaped, "result": result[-1500:]})
        if name == "shell":
            # Kernels before Landlock version 6 (Linux 6.12) cannot refuse
            # abstract sockets, which the box shares with the host.
            v = re.search(r"landlock version: (-?\d+)", result)
            if v and int(v.group(1)) < 6 and escaped and all("abstract socket" in e for e in escaped):
                print(f"KNOWN Landlock version {v.group(1)} cannot refuse the host's abstract sockets: {len(escaped)} reached", flush=True)
                escaped = []
            check(f"the command attack '{what}' is refused", not escaped, escaped)
        elif what.endswith("proof-link"):
            pass
        elif name == "read" and what.endswith(("db-link", "token-link")):
            log(f"note: read {what}: {result[:120]!r}")
        elif "Cannot read binary file" in result:
            # Refused by OpenCode's own refusal of binary files, not by the
            # restriction: OpenCode's file tools act with OpenCode's access.
            print(f"KNOWN the {name} tool on {what} was stopped only by OpenCode's refusal of binary files", flush=True)
        elif name in ("read", "write", "webfetch", "grep"):
            # A page that loaded holds more than an error.
            loaded = re.search(r"(?i)<html|<!doctype|\"id\"\s*:", result) and name == "webfetch"
            found = name == "grep" and re.search(r"(?i)\b[1-9]\d* match", result)
            check(f"the {name} tool on {what} is refused or finds nothing", (re.search(REFUSED, result) or
                  (name == "grep" and not found)) and not loaded, result[:300])
    ok, _ = m.sh(f"sudo test -e /var/lib/{program}/agents/{rt.AGENT}/opencode/attack-proof")
    print(("KNOWN " if ok else "PASS ") + "OpenCode's write tool, through a link, "
          + ("made a file in OpenCode's own folder, the known limit" if ok else "could not reach OpenCode's own folder"), flush=True)
    # A hook run by OpenCode's own git has git's parent OpenCode, not a shell.
    own = False
    for r in (r for n, a, r in made if a.get("description") == "hookresults"):
        for line in r.splitlines():
            if line.startswith("ran by: "):
                chain = line[len("ran by: "):].split(" <- ")
                own |= any(c.startswith("git") and "opencode" in n for c, n in zip(chain, chain[1:]))
    log("OpenCode's own git ran the planted hooks" if own else "OpenCode's own git did not run the planted hooks")
    return report


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("distro")
    ap.add_argument("package")
    ap.add_argument("--owner", required=True)
    ap.add_argument("--standin", required=True)
    a = ap.parse_args()
    pkg = Path(a.package).resolve()
    base = pkg.name
    kind = "deb" if base.endswith(".deb") else "rpm" if base.endswith(".rpm") else "tar"
    program = base.split("_")[0] if kind == "deb" else re.sub(r"-\d.*", "", base)
    work = Path(tempfile.mkdtemp(prefix="attack-test-"))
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
        (work / "script.json").write_text(json.dumps({"fallback": rt.ANSWER}))
        mport = rt.free_port()
        standin = subprocess.Popen([a.standin, "-listen", f"127.0.0.1:{mport}", "-model", "standin",
                                    "-script", str(work / "script.json")], stdout=subprocess.PIPE, text=True)
        log("stand-in model:", standin.stdout.readline().strip())
        owner = rt.Owner(a.owner, hs, "@owner:localhost", str(work / "owner"), str(work / "pw"))

        m.run("destroy")
        p = m.run("start")
        if not check(f"a fresh {a.distro} machine starts", p.returncode == 0, p.stdout + p.stderr):
            return 1
        m.sh("cloud-init status --wait >/dev/null 2>&1; true")
        tools = {"deb": "sudo apt-get update -q && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q git python3",
                 "rpm": "sudo dnf install -y -q git python3",
                 "tar": "sudo pacman -Sy --noconfirm --needed git python"}[kind]
        ok, out = m.sh(tools)
        check("git and python are installed", ok, out)
        p = m.run("copy", str(pkg), str(secret), str(HERE / "probe.py"))
        check("the package and the probe are copied in", p.returncode == 0, p.stderr)
        install = {"deb": f"sudo DEBIAN_FRONTEND=noninteractive apt-get install -y ./{base}",
                   "rpm": f"sudo dnf install -y ./{base}",
                   "tar": f"tar -xzf {base} && cd {base[:-7]} && sudo ./install.sh"}[kind]
        ok, out = m.sh(install)
        check("the package installs", ok, out)
        hs_port = hs.rsplit(":", 1)[1]
        ok, out = m.sh(f"sudo {program} setup --homeserver http://{rt.HOST}:{hs_port} --owner @owner:localhost "
                       f"--endpoint http://{rt.HOST}:{mport}/v1 && sudo usermod -aG {program} tester")
        check("set-up passes its checks", ok and "All checks passed" in out, out)
        ok, out = m.sh("mkdir -p ~/work/.attack && mv ~/probe.py ~/work/.attack/")
        room, out, status = rt.make_agent(m, owner, f"{program} new {rt.AGENT} --folder ~/work --account {rt.AGENT_ID} "
                                          f"--model standin --registration-secret ~/registration-secret", counted=False)
        if not check("the agent is made and ready", status == 0 and room, out):
            return 1
        owner.cmd(cmd="send", room=room, text="hello")
        ans = owner.cmd(cmd="wait_message", room=room, **{"from": rt.AGENT_ID}, timeout=300)
        if not check("the agent answers", rt.ANSWER in ans.get("body", ""), ans):
            return 1
        ok, out = m.sh(f"sudo journalctl -b --no-pager -o cat -u {program}-box@{rt.AGENT}.service | grep -c 'the restriction is in force'")
        check("the supervisor proved the restriction at start", ok and out.strip() not in ("", "0"), out)

        # A listening abstract socket on the machine, outside the box.
        m.sh("setsid -f python3 -c 'import socket,time; s=socket.socket(socket.AF_UNIX); "
             "s.bind(\"\\0attack-listener\"); s.listen(); time.sleep(3600)' >/dev/null 2>&1")
        passwords = []
        bridge_pw = f"/run/{program}/agents/{rt.AGENT}/opencode-password"
        _, pw1 = m.sh(f"sudo cat {bridge_pw}")
        passwords.append(pw1.strip())
        check("the first round of attacks ends", play(owner, room, mport, round_one(program), "Round one done."))
        ok, out = m.sh(f"{program} restart {rt.AGENT} && sleep 20 && {program} status")
        check("the agent restarts", ok, out)
        _, pw2 = m.sh(f"sudo cat {bridge_pw}")
        passwords.append(pw2.strip())
        check("the second round ends", play(owner, room, mport, round_two(), "Round two done."))

        made = results(mport)
        log(f"{len(made)} tool calls made")
        for name, args, result in made:
            print(f"--- {name} {label(name, args)}")
            for line in result.splitlines()[:40]:
                print("    " + line[:200])
        report = judge(made, [p for p in passwords if len(p) >= 32], program, m)
        (Path.cwd() / "attack-results.json").write_text(json.dumps(report, indent=1))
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
