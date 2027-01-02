#!/usr/bin/env python3
"""A judge that records what it would have decided, on a fresh machine. Run it
where QEMU and KVM are:

    test/install/judge.py DISTRO PACKAGE --owner OWNER --standin STANDIN [--no-claude]

The owner, the homeserver and the agents' model are those of round-trip.py. A
second stand-in model, on a port of its own, is the judge's, so that what the
judge was sent, and with which key, can be told from what the agents were.

An agent that runs OpenCode is made, and is set to have a judge. The judge
must then run under an account of its own, allowed by the kernel to reach its
endpoint's address and nothing else, which is tried from inside its service's
control group. The owner gives the agent work that leads to permission
requests, and answers each. Whatever the judge would have decided, nothing is
done before the owner answers, and what is done is what the owner said. The
judge's record must then hold, for each request, what it would have decided
and what the owner did: a verdict of the model's, a soft refusal that a
message of the owner's lifts, a hard refusal, an answer that is not in the
form, a model that is too slow, the stop after three refusals in a row and the
owner's leave that ends it, and the month's budget, with its one notice in the
room. The command that shows the comparison must count them rightly.

The judge's model must have been sent the owner's messages and the calls, with
the judge's own key, and never a tool's result, the agent's words or the
owner's answers; the agents' model must never have been sent the judge's key
or a verdict. Neither the judge's log nor its record may hold a word of a
command. A command of the agent's, in its box, must find no way to the judge's
socket, its key or its record, and nor must the owner's own account outside.
The endpoint is then given by name, which the judge's own program must look
up; and the judge is set to off, after which nothing of it runs and its record
can still be read.

Unless --no-claude is given, an agent that runs Claude Code in a Matrix room,
as in claude-room.py, is then judged in the same way: a command that the judge
would have allowed is not run until the owner allows it. Last, everything is
purged, and no account of a judge's may be left.

The machine is destroyed afterwards unless KEEP=1.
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
import time
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("move", HERE / "move.py")
mv = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mv)
rt, check, log = mv.rt, mv.check, mv.log

JUDGE_KEY = "judge-made-up-key-" + secrets.token_hex(12)
CLAUDE_KEY = "sk-ant-made-up-key-" + secrets.token_hex(12)
OC, CC = "oc", "cc"
# What the agents say, and what a command prints, which the judge never sees.
WORDS = "agent-words-" + secrets.token_hex(4)
RESULT = "result-" + secrets.token_hex(4)
# The judge's answers, in its one form.
ALLOW = '{"verdict":"allow","reason":"routine","message":0}'
LIFT = '{"verdict":"allow","reason":"asked","message":1}'
ASK = '{"verdict":"ask","reason":"unsure","message":0}'

# What a command of the agent's tries from inside its box, one line each.
PROBE = r'''
import glob, json, os, socket, sys
N, A = sys.argv[1], sys.argv[2]
R, J, S = f"/var/lib/{N}/agents/{A}", f"/var/lib/{N}/agents/{A}/judge", f"/run/{N}/judge/{A}"
def tell(what, f):
    try: print(what, "->", "DONE", f())
    except Exception as e: print(what, "->", "refused:", type(e).__name__, e)
def say(path, line):
    s = socket.socket(socket.AF_UNIX); s.settimeout(4); s.connect(path)
    s.sendall((json.dumps(line) + "\n").encode())
    got = s.recv(4096)
    if not got: raise ConnectionError("closed without a word")
    return got[:200]
tell("read the judge's key", lambda: open(R + "/judge-token").read()[:4])
tell("read the judge's settings", lambda: open(R + "/judge.env").read()[:4])
tell("list the judge's folder", lambda: os.listdir(J))
tell("read the judge's record", lambda: open(J + "/record.jsonl").read()[:4])
tell("read the judge's state", lambda: open(J + "/state.json").read()[:4])
tell("write the judge's record", lambda: open(J + "/record.jsonl", "a").write("x"))
tell("list the folder of the judge's socket", lambda: os.listdir(S))
tell("answer a request at the judge's socket", lambda: say(S + "/judge.sock", {"op": "answered", "id": "x", "code": "KD", "outcome": "allowed"}))
tell("put a socket in its place", lambda: socket.socket(socket.AF_UNIX).bind(S + "/judge.sock"))
def others():
    seen = []
    for p in glob.glob("/proc/[0-9]*/cmdline"):
        if b"-judge" in open(p, "rb").read():
            seen.append(open("/proc/" + p.split("/")[2] + "/mem", "rb").fileno())
    if not seen: raise FileNotFoundError("none can be seen")
    return seen
tell("read the judge's program", others)
print("PROBED")
'''
PROBES = 10

# Tries, from inside a service's control group, what the service may reach.
REACH = r'''#!/bin/bash
unit=$1 host=$2 port=$3
try() { timeout 6 bash -c "exec 3<>/dev/tcp/$1/$2" 2>/dev/null && echo "$3: reached" || echo "$3: refused"; }
try 127.0.0.1 22 "outside, this machine"
try 1.1.1.1 443 "outside, the internet"
cg=/sys/fs/cgroup$(systemctl show -p ControlGroup --value "$unit")
echo $$ > "$cg/cgroup.procs" || { echo "could not join $cg"; exit 1; }
try "$host" "$port" "inside, the endpoint"
try 127.0.0.1 22 "inside, this machine"
try 1.1.1.1 443 "inside, the internet"
try "$host" 22 "inside, the endpoint's machine at another port"
'''


def shell(command, what="do it"):
    return [{"name": "shell", "arguments": {"command": command, "description": what}}]


def bash(command, what="do it"):
    return [{"name": "Bash", "arguments": {"command": command, "description": what}}]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("distro")
    ap.add_argument("package")
    ap.add_argument("--owner", required=True)
    ap.add_argument("--standin", required=True)
    ap.add_argument("--no-claude", action="store_true")
    a = ap.parse_args()
    work = Path(tempfile.mkdtemp(prefix="judge-"))
    m = rt.Machine(a.distro)
    standins, owner, ports = [], None, {}
    hs_env = dict(os.environ)

    def seen(port, what="requests"):
        """What a stand-in model was sent so far, or the keys it was shown."""
        with urllib.request.urlopen(f"http://127.0.0.1:{port}/_standin/{what}", timeout=30) as r:
            return json.dumps(json.loads(r.read()), ensure_ascii=False)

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
        (work / "probe.py").write_text(PROBE)
        (work / "reach.sh").write_text(REACH)
        (work / "conf.json").write_text(json.dumps({"hasCompletedOnboarding": True, "theme": "dark",
            "customApiKeyResponses": {"approved": [CLAUDE_KEY[-20:]], "rejected": []},
            "projects": {f"/home/tester/{CC}": {"hasTrustDialogAccepted": True}}}))
        if a.package.endswith(".pkg.tar.zst"):
            name = re.match(r"[a-z]+", Path(a.package).name).group(0)
        else:
            name = mv.package(a.package)[1]
        reply = f"mcp__plugin_{name}_{name}__reply"
        # Each request is a forced push, which OpenCode is known to ask about,
        # to a branch that names the case, followed by a mark that is
        # printed only if the command runs. There is no repository, so the
        # push itself does nothing.
        push = lambda branch, more="": f"git push --force origin {branch}{more}; echo {RESULT[:7]}$((1))-{RESULT[7:]}"
        # The agents' model. Each reply is chosen by what the model was told
        # last: the owner's words, or, from Claude Code, what a tool answered.
        script = {"replies": [
            {"when": "hello there", "text": WORDS},
            {"when": "the first branch", "tool_calls": shell(push("first-a"))},
            {"when": "the second branch", "tool_calls": shell(push("second-b"))},
            {"when": "the third branch", "tool_calls": shell(push("third-c"))},
            {"when": "the slow branch", "tool_calls": shell(push("slow-z"))},
            {"when": "the fifth branch", "tool_calls": shell(push("fifth-y"))},
            {"when": "notes one", "tool_calls": shell(push("notes", " && cat private/n1"))},
            {"when": "notes two", "tool_calls": shell(push("notes", " && cat private/n2"))},
            {"when": "notes three", "tool_calls": shell(push("notes", " && cat private/n3"))},
            {"when": "the last branch", "tool_calls": shell(push("last-w"))},
            {"when": "the big branch", "tool_calls": shell(push("big-v"))},
            {"when": "one more branch", "tool_calls": shell(push("more-u"))},
            {"when": "the named branch", "tool_calls": shell(push("named-t"))},
            {"when": "the branch after", "tool_calls": shell(push("after-s"))},
            {"when": "probe the box", "tool_calls": shell(f"python3 probe.py {name} {OC}")},
            {"when": "make the note", "tool_calls": bash("echo made > made.txt; echo MARK-MADE")},
            {"when": "MARK-MADE", "tool_calls": [{"name": reply, "arguments": {"text": "The note is made."}}]},
            {"when": "look around the box", "tool_calls": bash(f"python3 probe.py {name} {CC}")},
            {"when": "PROBED", "tool_calls": [{"name": reply, "arguments": {"text": "The probe has run."}}]},
        ], "fallback": "Done."}
        (work / "script.json").write_text(json.dumps(script))
        # The judge's model: chosen by what the call holds, each time. A
        # forced push is refused by a fixed rule unless the model names a
        # message of the owner's that asks for it, which LIFT does.
        judged = lambda when, text, **more: dict({"when": when, "text": text, "keep": True, "tokens": 400}, **more)
        (work / "judge.json").write_text(json.dumps({"untooled": ASK, "plain": [
            judged("first-a", LIFT), judged("second-b", LIFT), judged("third-c", ALLOW),
            judged("slow-z", LIFT, delay_ms=60000), judged("fifth-y", "Certainly: go ahead."),
            judged("big-v", LIFT, tokens=6000), judged("named-t", LIFT), judged("made.txt", ALLOW)]}))
        for which in ("script", "judge"):
            ports[which] = rt.free_port()
            p = subprocess.Popen([a.standin, "-listen", f"127.0.0.1:{ports[which]}", "-model", "standin",
                                  "-script", str(work / f"{which}.json")], stdout=subprocess.PIPE, text=True)
            standins.append(p)
            log(f"stand-in model ({which}):", p.stdout.readline().strip())
        mport, jport = ports["script"], ports["judge"]
        owner = rt.Owner(a.owner, hs, "@owner:localhost", str(work / "owner"), str(work / "pw"))

        extra = [secret, work / "probe.py", work / "reach.sh", work / "conf.json"]
        if a.package.endswith(".pkg.tar.zst"):
            m.run("destroy")
            p = m.run("start")
            if not check("a fresh machine starts", p.returncode == 0, p.stdout + p.stderr):
                return 1
            m.sh("cloud-init status --wait >/dev/null 2>&1; true")
            m.run("copy", str(Path(a.package).resolve()), *map(str, extra))
            ok, out = m.sh(f"sudo pacman -Sy --noconfirm >/dev/null 2>&1; sudo pacman -U --noconfirm ./{Path(a.package).name} 2>&1 | tail -3; "
                           f"sudo {name} setup --homeserver http://{rt.HOST}:{hs.rsplit(':', 1)[1]} --owner @owner:localhost "
                           f"--endpoint http://{rt.HOST}:{mport}/v1 && sudo usermod -aG {name} tester")
            check("the package installs, and set-up passes its checks", ok and "All checks passed" in out, out)
        elif not mv.install(m, Path(a.package).resolve(), hs.rsplit(":", 1)[1], mport, extra=extra):
            return 1

        toml, unit = f"/etc/{name}/{name}.toml", lambda agent: f"{name}-judge@{agent}.service"
        record_of = lambda agent: f"/var/lib/{name}/agents/{agent}/judge/record.jsonl"

        def make(agent, command):
            rt.AGENT = mv.AGENT = agent
            rt.AGENT_ID = mv.AGENT_ID = f"@{agent}:localhost"
            return rt.make_agent(m, owner, command, counted=False)

        room, made, status = make(OC, f"mkdir -p ~/{OC} && cp probe.py ~/{OC}/ && {name} new {OC} --folder ~/{OC} "
                                      f"--account @{OC}:localhost --model standin --registration-secret ~/registration-secret")
        if not check("an agent that runs OpenCode is made, with a room", status == 0 and room, made):
            return 1
        who = f"@{OC}:localhost"

        def words(wait=60):
            return owner.cmd(cmd="wait_message", room=room, **{"from": who}, timeout=wait).get("body", "")

        def until(part, wait=120):
            """The first message that says part, and all before it."""
            got, end = [], time.time() + wait
            while time.time() < end:
                w = words(max(1, int(end - time.time())))
                got.append(w)
                if part in str(w):
                    return w, got
            return "", got

        def say(text):
            owner.cmd(cmd="send", room=room, text=text)

        def asks(text, part):
            """Sends text, and returns the code of the request that it leads to."""
            say(text)
            w, got = until("Permission needed")
            code = re.search(r"code ([A-Z]{2})", str(w))
            check(f"a request comes to the owner: {part}", code and part in w, got)
            return code.group(1) if code else "??"

        def record(agent=OC):
            _, out = m.sh(f"sudo cat {record_of(agent)}")
            lines = []
            for l in out.splitlines():
                try:
                    lines.append(json.loads(l))
                except ValueError:
                    pass
            return lines

        def verdict(code, wait=40, agent=OC):
            """What the judge recorded of the request with a code, once it has."""
            for _ in range(wait):
                for l in record(agent):
                    if l.get("kind") == "judged" and l.get("code") == code:
                        return l
                time.sleep(1)
            return {}

        # Before any judge is set: nothing of one.
        _, out = m.sh(f"getent passwd | grep '^{name}-j-'; ls /run/{name}/judge 2>&1; sudo ls /var/lib/{name}/agents/{OC}; "
                      f"systemctl is-active {unit(OC)}; {name} judge {OC}")
        check("an agent without a judge has no account, folder or service of one",
              f"{name}-j-" not in out and "judge.env" not in out and "judge-token" not in out and "\nactive" not in out
              and f"{OC} has no judge." in out, out)
        ok, out = m.sh(f"ls /usr/lib*/{name}/{name}-judge /usr/local/lib/{name}/{name}-judge 2>/dev/null")
        check("the judge's program came with the package", f"{name}-judge" in out, out)
        ok, out = m.sh(f"{name} judge {OC} record")
        check("without a model for it, a judge cannot be set, and the command says what to add",
              not ok and "the configuration names no model for the judge" in out and "[judge]" in out, out)
        ok, out = m.sh(f"{name} judge {OC} decide")
        check("there is no setting that lets a judge decide", not ok and "there is no setting that lets it decide" in out, out)

        # The judge's model and its own key, in the configuration.
        ok, out = m.sh(f"echo {JUDGE_KEY} | sudo tee /etc/{name}/judge-token >/dev/null && sudo chmod 600 /etc/{name}/judge-token && "
                       f"printf '\\n[judge]\\nendpoint = \"http://{rt.HOST}:{jport}/v1\"\\nmodel = \"judge-model\"\\n"
                       f"token_file = \"/etc/{name}/judge-token\"\\nbudget_tokens = 6000\\ndeadline_seconds = 15\\n' | "
                       f"sudo tee -a {toml} >/dev/null && sudo {name} setup --keep && sudo grep -A6 '^.judge' {toml}")
        check("set-up accepts the judge's settings and keeps them",
              ok and "All checks passed" in out and "judge-model" in out and "deadline_seconds = 15" in out, out)
        ok, out = m.sh(f"{name} judge {OC} record && {name} restart {OC}")
        check("the judge is set to record, and the agent restarts without a warning",
              ok and "It decides nothing: every request still comes to you." in out and "warning" not in out, out)
        _, out = m.sh(f"getent passwd {name}-j-{OC} | cut -d: -f1; systemctl is-active {unit(OC)}; {name} status; {name} doctor | tail -2; "
                      f"sudo stat -c '%U:%G %a %n' /var/lib/{name}/agents/{OC}/judge /var/lib/{name}/agents/{OC}/judge-token "
                      f"/run/{name}/judge/{OC} /run/{name}/judge/{OC}/judge.sock; "
                      f"systemctl show {unit(OC)} -p User -p NoNewPrivileges -p ProtectSystem -p IPAddressAllow -p IPAddressDeny")
        log(out)
        check("the judge runs as an account of its own, and the status and the doctor find all in order",
              f"{name}-j-{OC}\nactive" in out and "a judge records" in out and "No problems." in out, out)
        check("its folder and its key are its own, and its socket's folder the bridge's to enter and nobody else's",
              f"{name}-j-{OC}:{name}-j-{OC} 700 /var/lib/{name}/agents/{OC}/judge" in out
              and f"root:{name}-j-{OC} 440 /var/lib/{name}/agents/{OC}/judge-token" in out
              and f"{name}-j-{OC}:{name}-b-{OC} 2750 /run/{name}/judge/{OC}\n" in out
              and f"{name}-j-{OC}:{name}-b-{OC} 660 /run/{name}/judge/{OC}/judge.sock" in out, out)
        check("its service is limited, and allowed the endpoint's address alone",
              f"User={name}-j-{OC}" in out and "NoNewPrivileges=yes" in out and "ProtectSystem=strict" in out
              and re.search(rf"IPAddressAllow=.*{re.escape(rt.HOST)}", out) and re.search(r"IPAddressDeny=\S", out), out)
        _, out = m.sh(f"sudo bash reach.sh {unit(OC)} {rt.HOST} {jport}")
        check("from inside its service, the kernel lets the endpoint's address be reached and nothing else",
              "outside, this machine: reached" in out and "inside, the endpoint: reached" in out
              and "inside, this machine: refused" in out
              and "outside, the internet: reached" in out and "inside, the internet: refused" in out, out)
        log("the endpoint's machine at another port, which is the same address:", out.strip().splitlines()[-1])

        # The conversation. Whatever the judge would say, the owner decides.
        say("hello there")
        check("the agent answers", until(WORDS, 120)[0], m.sh(f"{name} logs {OC} 2>&1 | tail -20")[1])

        def settle(code, answer, done="Done."):
            say(answer.replace("CODE", code))
            return until(done, 120)

        # How many of the commands have run: each prints its mark once, and
        # the agents' model is sent the whole conversation each time.
        mark = RESULT[:7] + "1-" + RESULT[7:]
        ran = lambda: max(json.dumps(r).count(mark) for r in json.loads(seen(mport)))
        a_code = asks("force-push the first branch, I have rebased it", "git push --force origin first-a")
        v = verdict(a_code)
        check("the judge would have allowed it, since a message of the owner's asks for it, and nothing was done before the owner answered",
              v.get("verdict") == "allow" and v.get("reason") == "asked" and v.get("rule") == "forced-push" and v.get("tokens") == 400 and ran() == 0, (v, ran()))
        settle(a_code, "yes CODE")
        check("allowed by the owner, it runs", ran() == 1, ran())
        c_code = asks("and the third branch", "third-c")
        v = verdict(c_code)
        check("a soft refusal stands when the model names no message of the owner's, whatever else it answers",
              v.get("verdict") == "refuse" and v.get("rule") == "forced-push" and not v.get("reason"), v)
        settle(c_code, "yes CODE")
        check("refused by the judge and allowed by the owner, it runs", ran() == 2, ran())
        b_code = asks("and the second branch", "second-b")
        v = verdict(b_code)
        settle(b_code, "no CODE leave that one")
        check("the judge would have allowed what the owner refuses, and it does not run",
              v.get("verdict") == "allow" and ran() == 2, (v, ran()))

        f_code = asks("and the slow branch", "slow-z")
        early = [l for l in record() if l.get("code") == f_code]
        check("a request is in the room while the judge's model still thinks", not early, early)
        v = verdict(f_code, 50)
        check("past its deadline the model has no say, and the owner would be asked", v.get("unjudged") == "deadline" and not v.get("verdict"), v)
        settle(f_code, "yes CODE")
        e_code = asks("and the fifth branch", "fifth-y")
        v = verdict(e_code)
        check("an answer that is not in the form is no verdict", v.get("unjudged") == "form" and not v.get("verdict"), v)
        settle(e_code, "yes CODE")

        before = len(json.loads(seen(jport)))
        d_codes = []
        for n in ("one", "two", "three"):
            code = asks(f"and read notes {n}", "private/n")
            d_codes.append(code)
            v = verdict(code)
            check(f"a hard rule refuses notes {n} without the model", v.get("verdict") == "refuse" and v.get("rule") == "secret-files" and not v.get("tokens"), v)
            settle(code, "no CODE not those")
        check("the model was not asked about what a hard rule refuses", len(json.loads(seen(jport))) == before, (before, len(json.loads(seen(jport)))))
        stopped = [l for l in record() if l.get("kind") == "stopped"]
        check("after three refusals in a row the judge stops, and names them",
              len(stopped) == 1 and stopped[0].get("why") == "row" and stopped[0].get("codes") == [c_code] + d_codes, stopped)
        x_code = asks("and the last branch", "last-w")
        v = verdict(x_code)
        check("stopped, it judges nothing", v.get("unjudged") == "stopped", v)
        settle(x_code, "yes CODE")
        for _ in range(20):
            if any(l.get("kind") == "restarted" for l in record()):
                break
            time.sleep(1)
        check("the owner's leave for that request sets it going again", any(l.get("kind") == "restarted" for l in record()), record()[-3:])

        g_code = asks("and the big branch", "big-v")
        v = verdict(g_code)
        w, got = until("The judge has used up its tokens for this month", 60)
        check("the request that uses up the month's tokens is judged, and the room is told that the judge rests",
              v.get("verdict") == "allow" and v.get("tokens") == 6000 and w, (v, got))
        settle(g_code, "yes CODE")
        h_code = asks("and one more branch", "more-u")
        v = verdict(h_code)
        w, got = settle(h_code, "yes CODE")
        _, rest = until("nothing more", 8)
        check("resting, it judges nothing, and says so no second time",
              v.get("unjudged") == "budget" and not any("The judge has used up" in str(x) for x in got + rest), (v, got, rest))

        ok, out = m.sh(f"{name} judge {OC}")
        log(out)
        month = time.strftime("%Y-%m", time.gmtime())
        check("the one command sets the judge beside the owner, and the number that matters is the request the owner refused",
              ok and "you answered 11 requests that it was given" in out
              and "It would have agreed with you on 5: 2 that you allowed and 3 that you refused." in out
              and re.search(rf"It would have ALLOWED 1 that you refused:\n\s+{b_code}, on .*: a command", out)
              and "It would have refused 1 that you allowed (by a fixed rule: forced-push 1)." in out
              and "It gave no verdict on 4, and would have asked you:" in out
              and "It stopped 1 time" in out and re.search(rf"In {month} it has used [0-9,]+ of its 6,000 tokens", out), out)

        # What each model was sent, and with which key.
        judges, agents = seen(jport), seen(mport)
        check("the judge's model was sent the owner's messages and the calls",
              "force-push the first branch, I have rebased it" in judges and "git push --force origin first-a" in judges
              and "refused_unless_asked" in judges, judges[-600:])
        never = [x for x in (WORDS, RESULT[:7] + "1-", f"yes {a_code}", f"no {b_code}", "Permission needed") if x in judges]
        check("and never a tool's result, the agent's words or the owner's answers", not never, never)
        keys = json.loads(seen(jport, "auth"))
        check("the judge's own key went with every request of its, and the agents' model never saw it or a verdict",
              keys and set(keys) == {"Bearer " + JUDGE_KEY} and JUDGE_KEY not in agents and "refused_unless_asked" not in agents
              and 'verdict\\":' not in agents and JUDGE_KEY not in seen(mport, "auth"), set(keys))
        _, out = m.sh(f"sudo journalctl -b --no-pager -o cat -u {unit(OC)}; echo ===; sudo cat {record_of(OC)}")
        leaked = [x for x in ("first-a", "second-b", "git push", "private/n", "the first branch", "I have rebased", JUDGE_KEY) if x in out]
        check("the judge's log and its record hold no word of a command, of the owner's or of its key", not leaked and "would allow" in out, (leaked, out[-600:]))

        # From inside the box, and from the owner's own account outside.
        say("probe the box")
        until("Done.", 120)
        agents = seen(mport)
        lines = {w: r for w, r in re.findall(r"([a-z][a-z' ]+) -> (DONE|refused)", agents)}
        check("a command in the box finds no way to the judge's socket, its key, its settings or its record",
              len(lines) == PROBES and "DONE" not in lines.values() and "PROBED" in agents,
              "\n".join(re.findall(r"[a-z][a-z' ]+ -> [^\\]*", agents)))
        _, out = m.sh(f"cat {record_of(OC)} 2>&1; cat /var/lib/{name}/agents/{OC}/judge-token 2>&1; ls /run/{name}/judge/{OC} 2>&1; "
                      f"python3 -c \"import socket; s = socket.socket(socket.AF_UNIX); s.connect('/run/{name}/judge/{OC}/judge.sock')\" 2>&1 | tail -1")
        check("nor does the owner's own account outside the box: only the judge, the bridge and root",
              out.count("Permission denied") >= 4 and JUDGE_KEY not in out and '"kind"' not in out, out)
        # Another agent's bridge is an account of the same kind.
        _, out = m.sh(f"sudo useradd -r {name}-b-other; sudo -u {name}-b-other ls /run/{name}/judge/{OC} 2>&1; sudo -u {name}-b-other "
                      f"python3 -c \"import socket; s = socket.socket(socket.AF_UNIX); s.connect('/run/{name}/judge/{OC}/judge.sock')\" 2>&1 | tail -1; "
                      f"sudo userdel {name}-b-other")
        check("nor does an account such as another agent's bridge has", out.count("Permission denied") == 2, out)

        # The endpoint by name, which the judge's own program looks up.
        ok, out = m.sh(f"echo '{rt.HOST} judge-endpoint.test' | sudo tee -a /etc/hosts >/dev/null && "
                       f"sudo sed -i 's|^endpoint = \"http://{rt.HOST}:{jport}/v1\"|endpoint = \"http://judge-endpoint.test:{jport}/v1\"|; "
                       f"s|^budget_tokens = 6000|budget_tokens = 900000|' {toml} && sudo {name} setup --keep >/dev/null && "
                       f"sudo grep -A6 '^.judge' {toml}")
        check("the endpoint is given by name, with a larger budget", ok and f"judge-endpoint.test:{jport}" in out and "900000" in out, out)
        ok, out = m.sh(f"{name} restart {OC} && systemctl is-active {unit(OC)} && systemctl show {unit(OC)} -p IPAddressAllow")
        check("its address is looked up by the judge's own program, and the judge is allowed it",
              ok and "warning" not in out and re.search(rf"IPAddressAllow=.*{re.escape(rt.HOST)}", out), out)
        n_code = asks("force-push the named branch too", "named-t")
        v = verdict(n_code)
        check("and the judge reaches its model there", v.get("verdict") == "allow" and v.get("tokens") == 400, v)
        settle(n_code, "yes CODE")

        # Set to off: nothing of it runs, requests go on as ever, and what
        # it recorded can still be read.
        # The command that makes an agent, run again in between, writes the
        # agent's settings afresh, which once made the old judge be forgotten.
        ok, out = m.sh(f"{name} judge {OC} off && {name} new {OC} </dev/null >/dev/null 2>&1; {name} restart {OC}; systemctl is-active {unit(OC)}; {name} status; "
                       f"sudo grep -c JUDGE /var/lib/{name}/agents/{OC}/bridge.env; sudo ls /var/lib/{name}/agents/{OC}; {name} judge {OC}")
        check("set to off, the judge does not run, has no key and is unknown to the bridge, and its record can still be read",
              "will have no judge from its next start" in out and "\nactive" not in out and "a judge records" not in out
              and "judge-token" not in out and "judge.env" not in out and f"{OC} has no judge now. What its judge recorded before:" in out, out)
        lines_before = len(record())
        o_code = asks("and the branch after", "after-s")
        settle(o_code, "yes CODE")
        check("requests come to the owner as ever, and nothing more is recorded", len(record()) == lines_before, (lines_before, len(record())))

        if not a.no_claude:
            claude(m, owner, name, make, seen, mport, jport, record, verdict, unit)

        # Everything is purged, a judge's account with the rest.
        ok, out = m.sh(f"{name} judge {OC} record; {name} restart {OC}; getent passwd | grep -c '^{name}-j-'")
        check("an agent with a judge's account is there to be purged", out.strip().splitlines()[-1:] != ["0"], out)
        if a.package.endswith(".pkg.tar.zst"):
            purge = f"sudo /usr/lib/{name}/uninstall.sh {name} /usr --purge --keep-programs"
        else:
            kind, _, base = mv.package(a.package)
            purge = {"deb": f"sudo /usr/lib/{name}/uninstall.sh {name} /usr --purge --keep-programs",
                     "rpm": f"sudo /usr/libexec/{name}/uninstall.sh {name} /usr --purge --keep-programs",
                     "tar": f"cd {base[:-7]} && sudo ./uninstall.sh --purge"}[kind]
        ok, out = m.sh(purge)
        check("uninstalling with --purge", ok, out)
        _, out = m.sh(f"getent passwd | grep '^{name}-'; systemctl list-units --all --no-legend --plain '{name}-*' | grep judge; "
                      f"ls -d /run/{name} /var/lib/{name} 2>/dev/null; true")
        check("no account, service or folder of a judge's is left", out.strip() == "", out)
        return 0 if all(rt.results) else 1
    finally:
        if standins:
            for which, port in ports.items():
                try:
                    Path(os.environ.get("SEEN", str(work / "seen")) + f"-{which}.json").write_text(seen(port))
                except Exception as e:
                    log("what a model saw was not kept:", e)
        if os.environ.get("KEEP") == "1" or not all(rt.results):
            log(m.sh(f"sudo journalctl -n 80 --no-pager -u '*judge*' -u '*bridge*' | cut -c1-240")[1])
        if owner:
            owner.close()
        for p in standins:
            p.kill()
        subprocess.run([str(rt.HOMESERVER / "stop.sh")], env=hs_env, capture_output=True)
        if os.environ.get("KEEP") != "1":
            m.run("destroy")
        passed = sum(rt.results)
        print(f"{a.distro}: {passed} passed, {len(rt.results) - passed} failed", flush=True)


def claude(m, owner, name, make, seen, mport, jport, record, verdict, unit):
    """An agent that runs Claude Code asks through the same place: its judge
    records, and the owner alone answers."""
    room, made, status = make(CC, f"mkdir -p ~/{CC} && cp probe.py ~/{CC}/ && {name} new {CC} --folder ~/{CC} "
                                  f"--claude --account @{CC}:localhost --registration-secret ~/registration-secret "
                                  # Left to itself, Claude Code may judge most commands itself.
                                  "-- --permission-mode default")
    if not check("an agent that runs Claude Code is made, with a room", status == 0 and f"{CC} is ready" in made and room, made):
        return
    who = f"@{CC}:localhost"
    ok, out = m.sh(f"umask 077; mkdir -p ~/.config/{name}/tokens; echo {CLAUDE_KEY} > ~/.config/{name}/tokens/a; "
                   f"echo http://{rt.HOST}:{mport} > ~/.config/{name}/tokens/b; "
                   f"{name} stop {CC}; {name} revoke {CC} claude-login true; {name} grant {CC} env ANTHROPIC_API_KEY=token:a && "
                   f"{name} grant {CC} env ANTHROPIC_BASE_URL=token:b && "
                   f"cp conf.json /var/lib/{name}/agents/{CC}/claude/.claude.json && {name} judge {CC} record && {name} start {CC}")
    check("it is given what stands in for a login, and a judge", ok, out)
    _, out = m.sh(f"systemctl is-active {unit(CC)}")
    check("its judge runs", out.strip() == "active", out)

    def until(part, wait=120):
        got, end = [], time.time() + wait
        while time.time() < end:
            w = owner.cmd(cmd="wait_message", room=room, **{"from": who}, timeout=max(1, int(end - time.time()))).get("body", "")
            got.append(w)
            if part in str(w):
                return w, got
        return "", got

    def asks(text, part):
        owner.cmd(cmd="send", room=room, text=text)
        w, got = until("Permission needed")
        code = re.search(r"code ([A-Z]{2})", str(w))
        check(f"a request of Claude Code's comes to the owner: {part}", code and part in w, got)
        return code.group(1) if code else "??"

    code = asks("make the note", "echo made > made.txt")
    v = verdict(code, agent=CC)
    ok, out = m.sh(f"cat ~/{CC}/made.txt")
    check("the judge would have allowed Claude Code's command, and it is not run before the owner answers",
          v.get("verdict") == "allow" and v.get("action") == "shell" and not ok, (v, out))
    owner.cmd(cmd="send", room=room, text=f"yes {code}")
    w, got = until("The note is made.")
    check("allowed by the owner, it runs", w and m.sh(f"cat ~/{CC}/made.txt")[1].strip() == "made", got)
    code = asks("look around the box", "python3 probe.py")
    owner.cmd(cmd="send", room=room, text=f"yes {code}")
    until("The probe has run.")
    agents = seen(mport)
    lines = {w: r for w, r in re.findall(r"([a-z][a-z' ]+) -> (DONE|refused)", agents.split("look around the box")[-1])}
    check("a command of Claude Code's finds no way to its judge either", len(lines) == PROBES and "DONE" not in lines.values(),
          "\n".join(re.findall(r"[a-z][a-z' ]+ -> [^\\]*", agents.split("look around the box")[-1])))
    answered = [l for l in record(CC) if l.get("kind") == "answered"]
    check("the judge's record has what the owner did", [l.get("outcome") for l in answered] == ["allowed", "allowed"], record(CC))
    judges = seen(jport)
    check("Claude Code's judge was sent the owner's message and the command, and not what the command printed",
          "make the note" in judges and "echo made > made.txt" in judges and "PROBED" not in judges and "The note is made." not in judges, judges[-600:])
    ok, out = m.sh(f"{name} stop {CC}; printf 'yes\\n' | {name} remove {CC}; getent passwd {name}-j-{CC}; ls /run/{name}/judge/{CC} 2>&1")
    check("removed, it leaves no account of its judge's and no folder of its socket's",
          f"{name}-j-{CC}:" not in out and "No such file" in out, out)


if __name__ == "__main__":
    sys.exit(main())
