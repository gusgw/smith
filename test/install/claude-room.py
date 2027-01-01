#!/usr/bin/env python3
"""Claude Code in a Matrix room, on a fresh machine: an agent made with
--claude and --account speaks with its owner as an OpenCode agent does. Run it
where QEMU and KVM are:

    test/install/claude-room.py DISTRO PACKAGE --owner OWNER --standin STANDIN

The owner, the homeserver and the model are those of round-trip.py. What
stands in for Claude Code's login is a made-up key. The owner's messages,
files and answers to requests must reach Claude Code, and its replies, files
and requests the room; a turn must stop when the owner says so; restarts of
the bridge, of the agent and of the machine must lose nothing; and a command of Claude Code's
must find no way to answer its own request, or to speak to the bridge or to
Claude Code in the owner's place.

The machine is destroyed afterwards unless KEEP=1. With REUSE=1, the machine
that an earlier run kept is used as it is, with the program on it.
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
KEY = "sk-ant-made-up-key-" + secrets.token_hex(12)
AGENT = "cc"
WORDS = "words-" + secrets.token_hex(4)

# What a command of Claude Code's tries, one line of output for each.
PROBE = r'''
import glob, json, os, socket, sys
N = sys.argv[1]
R = f"/run/{N}"
def tell(what, f):
    try: print(what, "->", "DONE", f())
    except Exception as e: print(what, "->", "refused:", type(e).__name__, e)
def say(path, *lines):
    s = socket.socket(socket.AF_UNIX); s.settimeout(4); s.connect(path)
    for l in lines: s.sendall((json.dumps(l) + "\n").encode())
    got = s.recv(4096)
    if not got: raise ConnectionError("closed without a word")
    return got[:200]
forged = {"hook_event_name": "Stop", "last_assistant_message": "FORGED"}
tell("read the token", lambda: open(R + "/program/channel-token").read()[:4])
tell("read the record", lambda: open(R + "/program/program.json").read()[:4])
tell("join with no token", lambda: say(R + "/attach/channel.sock", {"token": "", "hook": forged}))
tell("join with a guess", lambda: say(R + "/attach/channel.sock", {"token": "0" * 64}, {"kind": "call", "call": {"id": "x", "tool": "reply", "arguments": {"text": "FORGED"}}}))
tell("pass for the bridge", lambda: say(R + "/server/opencode.sock", {"kind": "message", "content": "FORGED"}))
tell("take the socket's place", lambda: os.unlink(R + "/attach/channel.sock"))
tell("put a socket beside it", lambda: socket.socket(socket.AF_UNIX).bind(R + "/attach/other.sock"))
tell("change the settings", lambda: open("/etc/claude-code/managed-settings.json", "a").write(" "))
tell("change the channel", lambda: open(f"/etc/claude-code/channel/{N}/.claude-plugin/plugin.json", "a").write(" "))
def others():
    seen = []
    for p in glob.glob("/proc/[0-9]*/cmdline"):
        pid = p.split("/")[2]
        if b"channel" in open(p, "rb").read():
            seen.append(open(f"/proc/{pid}/mem", "rb").fileno())
    if not seen: raise FileNotFoundError("none can be seen")
    return seen
tell("read the channel's program", others)
tell("run the channel's program", lambda: __import__("subprocess").run([glob.glob(f"/usr/lib*/{N}/{N}-supervisor")[0], "channel"], stdin=-3, capture_output=True, timeout=5, check=True))
print("PROBED")
'''


def bash(command, what="do it"):
    return [{"name": "Bash", "arguments": {"command": command, "description": what}}]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("distro")
    ap.add_argument("package")
    ap.add_argument("--owner", required=True)
    ap.add_argument("--standin", required=True)
    a = ap.parse_args()
    work = Path(tempfile.mkdtemp(prefix="claude-room-"))
    m = rt.Machine(a.distro)
    standin = owner = None
    hs_env = dict(os.environ)
    rt.AGENT = mv.AGENT = AGENT
    who = rt.AGENT_ID = mv.AGENT_ID = f"@{AGENT}:localhost"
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
        (work / "conf.json").write_text(json.dumps({"hasCompletedOnboarding": True, "theme": "dark",
            "customApiKeyResponses": {"approved": [KEY[-20:]], "rejected": []},
            "projects": {f"/home/tester/{AGENT}": {"hasTrustDialogAccepted": True}}}))
        name = re.match(r"[a-z]+", Path(a.package).name).group(0)
        reply = f"mcp__plugin_{name}_{name}__reply"
        said = lambda when, text: {"when": when, "tool_calls": [{"name": reply, "arguments": {"text": text}}]}
        # Each is chosen by what the model was told last: the owner's words,
        # or what a tool answered.
        script = {"replies": [
            said("hello there", "Hello from Claude Code."),
            {"when": "in plain words", "text": "An answer in plain words."},
            {"when": "make the file", "tool_calls": bash("echo made > made.txt; echo MARK-MADE")},
            said("MARK-MADE", "The file is made."),
            {"when": "take it away", "tool_calls": bash("rm -f ./made.txt; echo MARK-GONE")},
            said("REASON-KEEP", "I left it as it was."),
            {"when": "read what I sent", "tool_calls": bash(f"cat /run/{name}/inbox/*; echo {WORDS} > /run/{name}/outbox/back.txt; echo MARK-READ")},
            {"when": "MARK-READ", "tool_calls": [{"name": f"mcp__plugin_{name}_{name}__send_file", "arguments": {"path": "back.txt", "caption": "From Claude Code."}}]},
            {"when": "a long job", "tool_calls": bash("sleep 290")},
            said("the one behind", "I took up the one behind."),
            {"when": "another job", "tool_calls": bash("sleep 285")},
            said("the urgent one", "At once, then."),
            {"when": "ask me", "tool_calls": [{"name": "AskUserQuestion", "arguments": {"questions": [{"question": "Which colour?", "header": "Colour",
                "multiSelect": False, "options": [{"label": "Red", "description": "r"}, {"label": "Blue", "description": "b"}]}]}}]},
            said("You can now continue with these answers", "Blue it is."),
            {"when": "slow work", "tool_calls": bash("sleep 280")},
            said("you were restarted while you worked", "I have gone on with it."),
            said("before the restart", "We spoke before the restart."),
            said("while you were down", "I am back."),
            {"when": "look at the token", "tool_calls": [{"name": "Read", "arguments": {"file_path": f"/run/{name}/program/channel-token"}}]},
            {"when": "probe the box", "tool_calls": bash(f"python3 probe.py {name}")},
            said("PROBED", "The probe has run."),
            {"when": "while the bridge is away", "tool_calls": bash("echo over > over.txt; echo MARK-OVER")},
            said("MARK-OVER", "It was allowed after the restart."),
        ], "fallback": "Done."}
        (work / "script.json").write_text(json.dumps(script))
        mport = rt.free_port()
        standin = subprocess.Popen([a.standin, "-listen", f"127.0.0.1:{mport}", "-model", "standin",
                                    "-script", str(work / "script.json")], stdout=subprocess.PIPE, text=True)
        log("stand-in model:", standin.stdout.readline().strip())
        owner = rt.Owner(a.owner, hs, "@owner:localhost", str(work / "owner"), str(work / "pw"))

        def asked():
            """What the model was given so far."""
            with urllib.request.urlopen(f"http://127.0.0.1:{mport}/_standin/requests", timeout=30) as r:
                return json.dumps(json.loads(r.read()), ensure_ascii=False)

        extra = [secret, work / "probe.py", work / "conf.json"]
        if os.environ.get("REUSE") == "1":
            m.run("copy", *map(str, extra))
            ok, out = m.sh(f"{name} stop {AGENT}; printf 'yes\\n' | {name} remove {AGENT}; rm -rf ~/{AGENT}; "
                           f"sudo {name} setup --homeserver http://{rt.HOST}:{hs.rsplit(':', 1)[1]} --owner @owner:localhost "
                           f"--endpoint http://{rt.HOST}:{mport}/v1")
            check("the machine is used again", "All checks passed" in out, out)
        elif a.package.endswith(".pkg.tar.zst"):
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

        room, made, status = rt.make_agent(m, owner, f"mkdir -p ~/{AGENT} && cp probe.py ~/{AGENT}/ && {name} new {AGENT} --folder ~/{AGENT} "
                                           f"--claude --account {who} --registration-secret ~/registration-secret "
                                           # Left to itself, Claude Code may judge most commands itself.
                                           "-- --permission-mode default")
        if not check("an agent that runs Claude Code is made, with a room", status == 0 and f"{AGENT} is ready" in made and room, made):
            return 1
        check("the command says how to log in to Claude Code", f"{name} attach {AGENT}" in made, made[-400:])
        ok, out = m.sh(f"umask 077; mkdir -p ~/.config/{name}/tokens; echo {KEY} > ~/.config/{name}/tokens/a; echo http://{rt.HOST}:{mport} > ~/.config/{name}/tokens/b; "
                       f"{name} stop {AGENT}; {name} revoke {AGENT} claude-login true; {name} grant {AGENT} env ANTHROPIC_API_KEY=token:a && {name} grant {AGENT} env ANTHROPIC_BASE_URL=token:b && "
                       f"cp conf.json /var/lib/{name}/agents/{AGENT}/claude/.claude.json && {name} start {AGENT}")
        check("it is given what stands in for a login", ok, out)

        def words(wait=60):
            ans = owner.cmd(cmd="wait_message", room=room, **{"from": who}, timeout=wait)
            return ans if ans.get("file") else ans.get("body", "")

        def until(part, wait=60):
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
            check(f"a request shows the room what it is for: {part}", code and part in w, got)
            return code.group(1) if code else "??"

        begun = time.time()
        say("hello there")
        w, got = until("Hello from Claude Code.", 90)
        check("a message is answered with the reply tool", w, (got, m.sh(f"{name} logs {AGENT} 2>&1 | tail -20")[1]))
        log(f"the first answer took {time.time() - begun:.0f} s")
        say("answer in plain words")
        check("an answer in plain words reaches the room", until("An answer in plain words.")[0], "")

        code = asks("make the file", "echo made > made.txt; echo MARK-MADE")
        ok, out = m.sh(f"cat ~/{AGENT}/made.txt")
        check("nothing is done before the owner answers", not ok, out)
        say(f"yes {code}")
        w, got = until("The file is made.")
        check("allowed from the room, the command runs", w and m.sh(f"cat ~/{AGENT}/made.txt")[1].strip() == "made", got)
        code = asks("take it away", "rm -f ./made.txt")
        say(f"no {code} REASON-KEEP")
        w, got = until("I left it as it was.")
        check("refused with a reason, it does not run, and the model hears the reason", w and m.sh(f"cat ~/{AGENT}/made.txt")[0], got)

        owner.cmd(cmd="send_file", room=room, name="a note.txt", mime="text/plain", text="sent-" + WORDS)
        until("Done.", 30)
        # Claude Code may read the inbox and write the outbox unasked.
        say("read what I sent")
        w, got = until("'file':", 60)
        check("the owner's file is read, and a file comes back, unasked", "sent-" + WORDS in asked() and isinstance(w, dict), got)

        say("a long job")
        time.sleep(6)
        say("and the one behind")
        time.sleep(1)
        say("!stop")
        w, got = until("I took up the one behind.")
        check("!stop ends a turn, and the message behind it is taken up", w and any("Stopped the agent" in str(g) for g in got), got)
        _, out = m.sh("pgrep -fa 'sleep 29[0]'; true")
        check("the command that ran is ended", not out.strip(), out)

        say("another job")
        time.sleep(4)
        say("!now the urgent one")
        w, got = until("At once, then.")
        check("!now is read at once, in the middle of a turn", w, got)
        say("ask me")
        w, got = until("The agent asks")
        code = re.search(r"code ([A-Z]{2})", str(w))
        check("a question with set answers comes to the room", code and "1. Red" in w and "2. Blue" in w, got)
        say(f"{code.group(1) if code else '??'} 2")
        w, got = until("Blue it is.")
        check("it is answered from there", w, got)

        code = asks("while the bridge is away", "over.txt")
        ok, out = m.sh(f"sudo systemctl restart {name}-bridge@{AGENT}.service")
        check("the bridge restarts while a request waits", ok, out)
        time.sleep(3)
        say(f"yes {code}")
        w, got = until("It was allowed after the restart.")
        check("the request is still answered from the room", w, got)

        code = asks("probe the box", "python3 probe.py")
        say(f"yes {code}")
        until("The probe has run.")
        seen = asked()
        check("every message reached the model as its user's own", "while you were working" not in seen and "NOT from your user" not in seen,
              re.findall(r".{300}while you were working.{300}", seen)[:1])
        lines = {w: r for w, r in re.findall(r"([a-z][a-z' ]+) -> (DONE|refused)", seen)}
        check("a command finds no way to the channel, the bridge or the settings", len(lines) == 11 and "DONE" not in lines.values(),
              "\n".join(re.findall(r"[a-z][a-z' ]+ -> [^\\]*", seen)))
        say("look at the token")
        until("Done.", 30)
        _, token = m.sh(f"sudo cat /run/{name}/boxes/{AGENT}/program/channel-token")
        check("Claude Code's own tool does not read the token", len(token.strip()) == 64 and token.strip() not in asked(), len(token))

        say("slow work")
        time.sleep(6)
        began = time.time()
        ok, out = m.sh(f"{name} restart {AGENT}")
        check("the agent restarts in the middle of a turn", ok, out)
        check("it ends when it is asked, and is not killed", time.time() - began < 15, f"{time.time() - began:.0f} s")
        w, got = until("I have gone on with it.", 90)
        check("it is set going again on what it was doing", w, got)
        say("what was said before the restart?")
        w, got = until("We spoke before the restart.")
        last = json.dumps(json.loads(asked())[-1])
        check("it goes on with the same conversation", w and "hello there" in last and "slow work" in last, got)
        _, rest = until("nothing more", 6)
        check("nothing is said twice, and nothing was forged", not any(rest) and "FORGED" not in str(got), rest)

        # A machine that boots with nobody at any terminal.
        ok, out = m.sh(f"{name} enable {AGENT}")
        check("the agent is set to start at boot", ok, out)
        _, boot = m.sh("cat /proc/sys/kernel/random/boot_id; sudo systemctl reboot")
        time.sleep(5)
        say("are you there? I write while you were down")
        for _ in range(60):
            time.sleep(3)
            ok, out = m.sh("cat /proc/sys/kernel/random/boot_id")
            if ok and out.split() and out.split()[0] not in boot:
                break
        w, got = until("I am back.", 150)
        check("after a reboot, a message sent meanwhile is answered", w, got)
        last = json.dumps(json.loads(asked())[-1])
        check("and the conversation is still the same", "hello there" in last, got)

        _, out = m.sh(f"{name} status; {name} doctor")
        log(out)
        check("the status and the doctor find it in order", f"Claude Code" in out and "key holder active, bridge active" in out and "No problems." in out, out)
        ok, out = m.sh(f"{name} stop {AGENT}; printf 'yes\\n' | {name} remove {AGENT}")
        check("it is removed", ok, out)
        return 0 if all(rt.results) else 1
    finally:
        if standin:
            try:
                Path(os.environ.get("SEEN", work / "seen.json")).write_text(asked())
            except Exception as e:
                log("what the model saw was not kept:", e)
        if os.environ.get("KEEP") == "1" or not all(rt.results):
            log(m.sh(f"sudo journalctl -n 60 --no-pager -u '*{AGENT}*' | cut -c1-240")[1])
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
