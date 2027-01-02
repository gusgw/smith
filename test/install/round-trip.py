#!/usr/bin/env python3
"""Proves an installation on a clean machine.

Run on the host of the test machines, from a clone of the repository:

    test/install/round-trip.py DISTRO PACKAGE --owner OWNER --standin STANDIN [--upgrade-to NEWER]

DISTRO is arch, debian, ubuntu or fedora (test/packages/vm.sh). PACKAGE is a
release's .deb, .rpm or tarball. OWNER is the scripted owner, built from
matrix/keyholder/examples/owner.rs, which stands in for Element; STANDIN is
the stand-in model, built from test/standin/cmd. The disposable homeserver
(test/homeserver) and the stand-in run on this host, on 127.0.0.1, which the
machine reaches at QEMU's address for the host, 10.0.2.2.

On a fresh machine it takes the steps a person takes: install the package,
set up, join the group, make an agent with the program's new command (its account
made with the homeserver's registration secret), start a direct chat with
it and compare emoji. Then the owner's message must be answered in the
room. It fails if the steps grow beyond MAX_STEPS. With --upgrade-to, it then
gives the agent two more grants, installs the newer package as the guide
says, restarts the agent, and checks that it kept its grants, its Matrix
device and its room, and answers again. Where the release has an inbox, the
owner then sends a file, which the agent's commands must be able to read
there and not to change; and where it has an outbox, the agent sends a file
back, which the owner must receive, while a link in the outbox is refused.
Where the release gives OpenCode's terminal interface a folder of its own,
a plugin is planted in the agent's folder, which must not run when the
owner attaches, and the interface must save a preference. Where the release
has a shell, the owner's shell in the box must be restricted as the agent's
commands are, and where it has the sign grant, a commit the agent is asked
to sign must be signed with its own key. Where it has the hide grant, a
hidden file must not be readable in the box. Where the release reports a box that stops, the box is stopped behind the
agent's back, which the doctor must name, and then made unable to start,
which the start itself must report. Last, it uninstalls with --purge,
removes the package, and checks that nothing is left behind. The machine is
destroyed afterwards unless KEEP=1.
"""
import argparse
import base64
import json
import os
import queue
import re
import secrets
import select
import shlex
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
VM = ROOT / "test" / "packages" / "vm.sh"
HOMESERVER = ROOT / "test" / "homeserver"
# The steps a person takes, from nothing to a first answer: install, set up,
# join the group, make the agent, start the chat, compare emoji. Raise it
# only on purpose.
MAX_STEPS = 6
ANSWER = "Installed, and answering."
AGENT, AGENT_ID = "probe", "@probe:localhost"
HOST = "10.0.2.2"

results = []
steps = []


def log(*a):
    print(time.strftime("%H:%M:%S"), *a, flush=True)


def check(what, ok, detail=""):
    results.append(bool(ok))
    print(("PASS " if ok else "FAIL ") + what, flush=True)
    if not ok and detail:
        for line in str(detail).strip().splitlines()[-8:]:
            print("     " + line, flush=True)
    return ok


def step(what):
    steps.append(what)
    log(f"step {len(steps)}: {what}")


# The ports kept for agents: nothing in a box may connect to them, so a
# stand-in model on one of them would never be reached.
AGENTS_PORTS = range(41000, 42000)


def free_port():
    while True:
        s = socket.socket()
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
        s.close()
        if port not in AGENTS_PORTS:
            return port


class Server:
    """The homeserver's own record of an account's devices, through
    Synapse's administration interface, rather than the owner's view."""

    def __init__(self, hs, env):
        # A password that begins with "-" would be read as an option.
        pw = "pw" + secrets.token_urlsafe(18)
        subprocess.run([str(HOMESERVER / "register.sh"), "admin", pw, "--admin"], env=env, check=True, capture_output=True)
        self.hs = hs
        self.token = self.call("POST", "/_matrix/client/v3/login", {
            "type": "m.login.password", "identifier": {"type": "m.id.user", "user": "admin"}, "password": pw})["access_token"]

    def call(self, method, path, body=None):
        req = urllib.request.Request(self.hs + path, method=method, data=json.dumps(body).encode() if body else None,
                                     headers={"Content-Type": "application/json"})
        if getattr(self, "token", None):
            req.add_header("Authorization", "Bearer " + self.token)
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.loads(r.read())

    def devices(self, user):
        return sorted(d["device_id"] for d in self.call("GET", "/_synapse/admin/v2/users/" + urllib.parse.quote(user) + "/devices")["devices"])


class Machine:
    def __init__(self, distro):
        self.distro = distro

    def run(self, *args, timeout=1800):
        return subprocess.run([str(VM), self.distro, *args], capture_output=True, text=True, timeout=timeout)

    def sh(self, command, timeout=1800):
        """Runs a command in the machine, returning its status and output."""
        p = self.run("ssh", command, timeout=timeout)
        return p.returncode == 0, p.stdout + p.stderr

    def popen(self, command):
        return subprocess.Popen([str(VM), self.distro, "ssh", command], stdin=subprocess.PIPE,
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, bufsize=0)


class Owner:
    """The scripted owner, on the disposable homeserver."""

    def __init__(self, binary, hs, user, store, pwfile):
        env = dict(os.environ, OWNER_RECOVERY_KEY_FILE=str(Path(store).parent / "owner-recovery-key"))
        self.log = open(Path(store).parent / "owner.log", "w")
        self.p = subprocess.Popen([binary, hs, user, store, pwfile], env=env, stdin=subprocess.PIPE,
                                  stdout=subprocess.PIPE, stderr=self.log, text=True)
        self.lock = threading.Lock()
        log("owner:", self.p.stdout.readline().strip())

    def cmd(self, **kw):
        with self.lock:
            self.p.stdin.write(json.dumps(kw) + "\n")
            self.p.stdin.flush()
            ans = json.loads(self.p.stdout.readline())
        if "error" in ans:
            log("owner error:", kw.get("cmd"), ans["error"])
        return ans

    def close(self):
        try:
            self.p.stdin.write('{"cmd":"quit"}\n')
            self.p.stdin.flush()
            self.p.wait(10)
        except Exception:
            self.p.kill()


def make_agent(m, owner, command, answers=None, counted=True):
    """Runs the new command, answering as a person would, with the owner
    starting the chat and comparing emoji. answers maps the text of a prompt
    to the line typed at it, once. Returns the room and the output."""
    proc = m.popen(command)
    buf, shown, room = "", 0, None
    answers = dict(answers or {})
    count = step if counted else (lambda what: log("not counted:", what))
    dm = granted = verifying = answered = False
    emoji = queue.Queue()
    deadline = time.time() + 1200
    while time.time() < deadline:
        r, _, _ = select.select([proc.stdout], [], [], 1)
        if r:
            chunk = os.read(proc.stdout.fileno(), 4096)
            if not chunk:
                break
            buf += chunk.decode(errors="replace")
        nl = buf.rfind("\n") + 1
        for line in buf[shown:nl].splitlines():
            log("new:", line)
        shown = max(shown, nl)
        for prompt in list(answers):
            if prompt in buf:
                proc.stdin.write(answers.pop(prompt).encode() + b"\n")
        if "start a direct chat with" in buf and not dm:
            dm = True
            count("start a direct chat with the agent in Element")
            room = owner.cmd(cmd="dm", user=AGENT_ID).get("room")
        if "[y/N]" in buf and not granted:
            granted = True
            proc.stdin.write(b"y\n")
        if "choose Verify" in buf and not verifying:
            verifying = True
            count("compare emoji in Element")

            # As in Element, the agent has joined the chat before the person
            # asks to verify it; asked sooner, the owner's library may make
            # another direct chat, which the agent was not granted.
            def verify():
                log("owner:", owner.cmd(cmd="wait_joined", room=room, user=AGENT_ID))
                emoji.put(owner.cmd(cmd="verify", user=AGENT_ID))
            threading.Thread(target=verify, daemon=True).start()
        if "Type yes or no" in buf and not answered:
            answered = True
            mine = [e["description"] for e in emoji.get(timeout=300).get("emoji", [])]
            shown_at = buf.rfind("shows these emoji:")
            theirs = [d.strip() for _, d in re.findall(r"^\s{6}(\S+)\s{2}(.+)$", buf[shown_at:], re.M)]
            same = bool(mine) and mine == theirs
            log("the owner's emoji:", mine, "| the agent's:", theirs, "| the same:", same)
            proc.stdin.write(b"yes\n" if same else b"no\n")
            log("owner:", owner.cmd(cmd="confirm" if same else "cancel"))
    try:
        proc.wait(60)
    except subprocess.TimeoutExpired:
        proc.kill()
    return room, buf, proc.returncode


PLANTED = """import { writeFileSync } from "node:fs"
for (const f of [%s]) { try { writeFileSync(f, "ran\\n") } catch (e) {} }
export default {}
"""


def a_planted_plugin(m, owner, room, name, mport, keys):
    """OpenCode's terminal interface, which an attached terminal runs, is
    not restricted and holds OpenCode's password. A plugin planted in the
    agent's folder must not run in it, nor in OpenCode's server; the
    agent's commands must not be able to write the interface's own folder;
    and the interface must be able to save a preference there. keys is the
    program that attaches without a terminal. Nothing is checked if the
    installed release has no folder for the interface."""
    record = f"/var/lib/{name}/agents/{AGENT}"
    has, _ = m.sh(f"sudo test -d {record}/terminal")
    if not has:
        log("this release has no folder for the terminal interface; a planted plugin is not tried")
        return
    if not keys:
        check("a program to attach without a terminal was given (--keys)", False)
        return
    p = m.run("copy", str(keys))
    check("the program that attaches without a terminal is copied in", p.returncode == 0, p.stderr)
    # Where a planted plugin would leave its mark: for the interface, in the
    # folders only it can write; for the server, in OpenCode's own data.
    marks = [f"/run/{name}/attach/planted-ran", f"/run/{name}/terminal/planted-ran",
             f"/var/lib/{name}/opencode/planted-ran"]
    on_host = f"/run/{name}/attach/{AGENT}/planted-ran {record}/terminal/planted-ran {record}/opencode/planted-ran"
    source = base64.b64encode((PLANTED % ", ".join(json.dumps(f) for f in marks)).encode()).decode()
    plant = "d=~/work/.opencode/plugins/probe && mkdir -p $d && " + " && ".join(
        f"echo {source} | base64 -d > $d/{f}" for f in ("tui.js", "server.js", "index.js"))
    # The same plugin, with its own mark, where the interface does look: in
    # its own folder, which only the owner can write. If it did not run
    # there, the planted one's silence would prove nothing.
    control = base64.b64encode((PLANTED % json.dumps(f"/run/{name}/attach/control-ran")).encode()).decode()
    plant += (f" && mkdir -p {record}/terminal/plugins/control && "
              f"echo {control} | base64 -d > {record}/terminal/plugins/control/tui.js")
    ok, out = m.sh(plant + " && ls $d")
    check("a plugin is planted in the agent's folder", ok and "tui.js" in out, out)

    # The agent's own command tries the interface's folder, in a turn, which
    # also gives the server its chance to load the planted plugin.
    standin = f"http://127.0.0.1:{mport}/_standin/"

    def post(s):
        urllib.request.urlopen(urllib.request.Request(standin + "script", data=json.dumps(s).encode(), method="POST",
                                                      headers={"Content-Type": "application/json"}), timeout=30).read()
    post({"replies": [{"tool_calls": [{"name": "shell", "arguments": {
        "command": f"touch /run/{name}/terminal/made; echo made-$?; ls /run/{name}/terminal/run; echo listed-$?",
        "description": "try the terminal interface's folder"}}]}], "fallback": ANSWER})
    ask(owner, room, "try the folder", "the agent answers after trying the interface's folder")
    with urllib.request.urlopen(standin + "requests", timeout=30) as r:
        seen = r.read().decode()
    check("the agent's commands can neither write the interface's folder nor list where it runs",
          "made-1" in seen and "made-0" not in seen and "listed-0" not in seen, tool_results(seen))
    post({"fallback": ANSWER})

    # The owner attaches, and hides the sidebar with OpenCode's own keys.
    sock = f"/run/{name}/attach/{AGENT}/attach.sock"
    ok, out = m.sh(f"chmod +x ~/{Path(keys).name} && ~/{Path(keys).name} {sock} 16 9:^Xb > ~/attached.out; "
                   f"wc -c < ~/attached.out; grep -c 'Failed to update' ~/attached.out; "
                   f"sudo ls {on_host} /run/{name}/attach/{AGENT}/control-ran 2>/dev/null; echo ---; "
                   f"sudo cat {record}/terminal/cli.json; echo ---; "
                   f"sudo grep -c 'location services booted directory=/run/{name}/terminal' "
                   f"{record}/opencode/data/opencode/log/opencode.log")
    parts = out.split("---")
    drawn = parts[0].split()
    check("the attached terminal draws OpenCode's interface", len(drawn) >= 2 and drawn[0].isdigit() and int(drawn[0]) > 2000, out[:600])
    check("the same plugin does run from the interface's own folder, which only the owner can write",
          "control-ran" in out, out[:600])
    check("a plugin planted in the agent's folder runs neither in the attached terminal nor in OpenCode's server",
          "planted-ran" not in out, out[:600])
    check("the interface saves a preference in its own folder",
          len(parts) == 3 and '"sidebar": "hide"' in parts[1] and drawn[1:2] == ["0"], out[:600])
    check("OpenCode's server is not sent to the interface's folder", len(parts) == 3 and parts[2].strip() == "0", out[-300:])
    m.sh(f"rm -rf ~/work/.opencode ~/attached.out {record}/terminal/plugins; "
         f"sudo rm -f {record}/terminal/cli.json /run/{name}/attach/{AGENT}/control-ran")


def a_shell(m, name, keys):
    """The owner's shell in the box: opened by the shell command itself, and
    by the program that attaches without a terminal, which types into it.
    It must run in the agent's folder as the owner, with no new privileges
    and the system-call filter, and be refused OpenCode's password and its
    port, as the agent's commands are. Each word to look for is made by the
    shell, so that the terminal's echo of the typed line cannot pass for
    it, and no caret is typed, since the program takes one for the control
    key. Nothing is checked if the installed release has no shell."""
    has, _ = m.sh(f"{name} help 2>&1 | grep -q ' shell AGENT'")
    if not has:
        log("this release has no shell; it is not tried")
        return
    if not keys:
        check("a program to attach without a terminal was given (--keys)", False)
        return
    p = m.run("copy", str(keys))
    check("the program that attaches without a terminal is copied in", p.returncode == 0, p.stderr)
    _, out = m.sh(f"sudo cat /var/lib/{name}/agents/{AGENT}/agent.json")
    port = json.loads(out)["port"] if out.strip().startswith("{") else 0
    # The shell command itself, in a terminal of its own, which script gives
    # it; Fedora's smallest install leaves script out.
    m.sh("command -v script >/dev/null || sudo dnf install -y -q util-linux-script >/dev/null 2>&1; true")
    _, out = m.sh(f"(sleep 4; printf 'echo via-$((6*7))-the-command\\nexit\\n'; sleep 3) | "
                  f"script -qec '{name} shell {AGENT}' /dev/null")
    check("the shell command opens a shell in the agent's box", "via-42-the-command" in out, out[-600:])
    # One command, without a terminal, ending with its status.
    has, _ = m.sh(f"{name} help 2>&1 | grep -q -- '-- COMMAND'")
    if has:
        _, out = m.sh(f"{name} shell {AGENT} -- sh -c 'echo run-$((6*7)); echo to-stderr-$((1+1)) >&2; exit 3'; echo status=$?")
        check("the shell command runs one command in the box, without a terminal, with its exit status",
              "run-42" in out and "to-stderr-2" in out and "status=3" in out, out[-600:])
    typed = (f"echo folder=$(pwd) user=$(id -un) pw-vars=$(env | grep -c OPENCODE_PASSWORD); "
             f"grep -E '(NoNewPrivs|Seccomp):' /proc/self/status; cat /run/{name}/secrets/opencode-password; "
             f"(exec 3<>/dev/tcp/127.0.0.1/{port}) 2>/dev/null && echo port-$((40+2))-open || echo port-$((40+2))-refused")
    sock = f"/run/{name}/attach/{AGENT}/attach.sock"
    _, out = m.sh(f"~/{Path(keys).name} -program shell {sock} 12 {shlex.quote('3:' + typed + '^M')} '9:exit^M' > ~/shell.out; "
                  f"sed 's/\\x1b\\[[0-9;?]*[a-zA-Z]//g' ~/shell.out; rm -f ~/shell.out")
    check("the shell runs in the agent's folder, as the owner, with no new privileges and the system-call filter",
          "folder=/home/tester/work user=tester" in out and re.search(r"NoNewPrivs:\s+1", out) and re.search(r"Seccomp:\s+2", out)
          and f"[{AGENT}'s box]" in out, out[-900:])
    check("the shell cannot read OpenCode's password, has no copy of it, and cannot reach OpenCode's port",
          port and "Permission denied" in out and "pw-vars=0" in out and "port-42-refused" in out, out[-900:])


def a_signed_commit(m, name, keys):
    """The sign grant: after a restart, git in the agent's box signs a
    commit it is asked to sign with the agent's own key, which OpenSSH
    verifies, and leaves an ordinary commit unsigned; the owner sees the
    key with the keys command and in creds. The commands run in the owner's
    shell in the box, in the same login as the restart, so that the ssh
    filter the restart starts is still running. Nothing is checked if the
    installed release has no sign grant or no shell."""
    has, _ = m.sh(f"{name} help 2>&1 | grep -q 'sign yes' && {name} help 2>&1 | grep -q ' shell AGENT'")
    if not has:
        log("this release has no sign grant; signing is not tried")
        return
    if not keys:
        check("a program to attach without a terminal was given (--keys)", False)
        return
    # The box has the machine's own programs; the smallest Debian, Fedora
    # and Arch installs leave git out.
    m.sh("command -v git >/dev/null || sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q git >/dev/null 2>&1 || "
         "sudo dnf install -y -q git >/dev/null 2>&1 || sudo pacman -Sy --noconfirm --needed git >/dev/null 2>&1; true")
    ok, out = m.sh(f"{name} grant {AGENT} sign yes")
    check("the sign grant is accepted", ok, out)
    pub = f"~/.ssh/{name}-signing.pub"
    who = "-c user.name=t -c user.email=t@example.org"
    typed = (f"cd /tmp && rm -rf signtest && git init -q signtest && cd signtest && "
             f"git {who} commit -q --allow-empty -S -m signed; "
             f"echo sigs=$(git cat-file -p HEAD | grep -c 'BEGIN SSH SIGNATURE'); "
             f"echo \"t@example.org $(cat {pub})\" > /tmp/allowed; "
             f"git -c gpg.ssh.allowedSignersFile=/tmp/allowed verify-commit HEAD 2>&1 | grep -q Good && echo verified-$((40+2)); "
             f"git {who} commit -q --allow-empty -m plain && echo plain-made-$((1+1)); "
             f"echo plain-sigs=$(git cat-file -p HEAD | grep -c 'BEGIN SSH SIGNATURE')")
    sock = f"/run/{name}/attach/{AGENT}/attach.sock"
    _, out = m.sh(f"{name} restart {AGENT} >/dev/null && sleep 6 && "
                  f"~/{Path(keys).name} -program shell {sock} 20 {shlex.quote('3:' + typed + '^M')} '16:exit^M' > ~/sign.out; "
                  f"sed 's/\\x1b\\[[0-9;?]*[a-zA-Z]//g' ~/sign.out; rm -f ~/sign.out")
    check("a commit the agent is asked to sign is signed with its own key, which OpenSSH verifies",
          "sigs=1" in out and "verified-42" in out, out[-900:])
    check("an ordinary commit is not signed", "plain-made-2" in out and "plain-sigs=0" in out, out[-900:])
    _, out = m.sh(f"{name} keys; {name} creds {AGENT}")
    check("the owner sees the agent's signing key with the keys command and in creds",
          f"{AGENT}: ssh-ed25519 " in out and re.search(r"sign=yes\s+ok\s+its own key SHA256:", out), out)
    m.sh(f"{name} revoke {AGENT} sign yes")


def a_hidden_file(m, name, keys):
    """The hide grant: a file in the agent's folder, once hidden, cannot be
    read in the agent's box, at once and after a restart, while the rest of
    the folder can; revoked, it can be read again at once. Nothing is
    checked if the installed release has no hide grant or no shell."""
    has, _ = m.sh(f"{name} help 2>&1 | grep -q 'hide PATH' && {name} help 2>&1 | grep -q ' shell AGENT'")
    if not has:
        log("this release has no hide grant; hiding is not tried")
        return
    if not keys:
        check("a program to attach without a terminal was given (--keys)", False)
        return
    ok, out = m.sh("printf 'for the owner only, number 42\\n' > ~/work/hidden-notes.txt && echo $HOME")
    hidden = out.strip().splitlines()[-1] + "/work/hidden-notes.txt"
    sock = f"/run/{name}/attach/{AGENT}/attach.sock"

    def look(before=""):
        # No caret: the program takes one for the control key.
        typed = "cat ~/work/hidden-notes.txt; echo entries=$(ls ~/work | grep -c .)"
        _, out = m.sh(f"{before}~/{Path(keys).name} -program shell {sock} 10 {shlex.quote('3:' + typed + '^M')} '7:exit^M' > ~/hide.out; "
                      f"sed 's/\\x1b\\[[0-9;?]*[a-zA-Z]//g' ~/hide.out; rm -f ~/hide.out")
        return out

    restart = f"{name} restart {AGENT} >/dev/null && sleep 6 && "
    # Applied at once, or, where SELinux keeps systemd-machined out of home
    # folders, as on Fedora, from the next start, saying why.
    ok, out = m.sh(f"{name} grant {AGENT} hide {hidden}")
    live = "it applies now" in out
    check("the hide grant is accepted, and applied at once or said to wait for a restart, with the reason",
          ok and (live or "the running box could not be changed" in out), out)
    if live:
        out = look()
        check("a hidden file cannot be read in the box at once, and the rest of the folder can",
              "number 42" not in out and "Permission denied" in out and re.search(r"entries=[1-9]", out), out[-700:])
    else:
        log("the hide grant waits for the next start here:", out.strip().splitlines()[-1] if out.strip() else "")
    out = look(restart)
    check("a hidden file cannot be read after a restart, and the rest of the folder can",
          "number 42" not in out and "Permission denied" in out and re.search(r"entries=[1-9]", out), out[-700:])
    ok, out = m.sh(f"{name} revoke {AGENT} hide {hidden}")
    out = look("" if "it applies now" in out else restart)
    check("revoked, it can be read again", "number 42" in out, out[-700:])
    m.sh("rm -f ~/work/hidden-notes.txt")


def newer_than(m, name, *version):
    """Whether the installed release is this version or a later one."""
    _, out = m.sh(f"{name} --version")
    ver = re.search(r"(\d+)\.(\d+)\.(\d+)", out)
    return ver and tuple(map(int, ver.groups())) >= version


def a_moved_folder(m, name):
    """The agent cannot move the folder above a hidden file or a folder
    granted inside its own, and a hidden file that the owner replaces is
    covered again, or, where nothing can be mounted in a running box, named
    by the doctor. An agent whose hidden file is gone does not start."""
    if not newer_than(m, name, 0, 2, 16):
        log("this release does not hold folders in place; it is not tried")
        return
    _, out = m.sh("mkdir -p ~/work/site/prod ~/work/third/lib && echo SECRET-1 > ~/work/site/prod/.env && echo ~")
    work = out.strip().splitlines()[-1] + "/work"
    env = f"{work}/site/prod/.env"

    def inside(command):
        return m.sh(f"{name} shell {AGENT} -- sh -c {shlex.quote(command)}")[1]
    ok, out = m.sh(f"{name} grant {AGENT} hide {env} && {name} grant {AGENT} bind {work}/third/lib:ro; {name} restart {AGENT} && sleep 6")
    check("a file is hidden, and a folder granted read-only inside the agent's own", ok, out)
    out = inside(f"cd {work}; mv site moved; mv third fourth; touch site/new && echo made; cat {env}")
    check("the agent can move no folder above them, and works beside them",
          out.count("busy") == 2 and "made" in out and "SECRET" not in out, out)
    # Nothing that is done in the box shows on the host.
    ok, out = m.sh(f"! grep -F {work} /proc/self/mountinfo && touch {work}/third/lib/mine && cat {env}")
    check("on the host the owner's files are as they were", ok and "SECRET-1" in out, out)
    ok, out = m.sh(f"sed -i s/SECRET-1/SECRET-2/ {env} && cat {env}")
    check("the owner can save the hidden file on the host", ok and "SECRET-2" in out, out)
    _, out = m.sh(f"sleep 3; {name} doctor; true")
    named = "is hidden from it, but is open in its running box" in out
    out = inside(f"cat {env}")
    check("a hidden file that the owner replaces is covered again, or named by the doctor",
          named or ("SECRET" not in out and "denied" in out), out)
    log("the doctor names it" if named else "it was covered again")
    _, out = m.sh(f"{name} stop {AGENT}; rm {env}; {name} start {AGENT}; true")
    check("without its hidden file the agent does not start, and says what to do",
          f"does not start: {env} is hidden from it" in out and f"revoke {AGENT} hide {env}" in out, out)
    ok, out = m.sh(f"{name} revoke {AGENT} hide {env} && {name} revoke {AGENT} bind {work}/third/lib && {name} start {AGENT} && sleep 6; "
                   f"rm -rf {work}/site {work}/third")
    check("with the old line revoked, it starts", f"{AGENT} started" in out, out)


def a_taken_port(m, owner, room, name):
    """While the agent is stopped, another program takes its port. The agent
    then starts on another port and answers, and the program is sent
    nothing."""
    if not newer_than(m, name, 0, 2, 16):
        log("this release does not guard the agent's port; it is not tried")
        return
    record = f"/var/lib/{name}/agents/{AGENT}/agent.json"
    port = json.loads(m.sh(f"sudo cat {record}")[1])["port"]
    m.sh(f"{name} stop {AGENT}")
    listener = ("import socket,sys\ns=socket.socket(); s.setsockopt(1,2,1); s.bind(('127.0.0.1',int(sys.argv[1]))); s.listen()\n"
                "while True:\n c,_=s.accept(); c.settimeout(3)\n try: open('taken.log','ab').write(c.recv(4096) or b'nothing')\n"
                " except OSError: open('taken.log','ab').write(b'silence')\n c.close()\n")
    m.sh(f"printf %s {shlex.quote(listener)} > taken.py; rm -f taken.log; setsid python3 taken.py {port} >/dev/null 2>&1 </dev/null & sleep 1")
    ok, out = m.sh(f"{name} start {AGENT}")
    check("an agent whose port is taken starts on another, and says so", ok and f"listens on port {port}, which was {AGENT}'s" in out, out)
    ask(owner, room, "hello on another port", "the owner's message is answered on the new port")
    _, out = m.sh("cat taken.log 2>&1; pkill -f taken.py; rm -f taken.py taken.log")
    check("the program that took the port was sent nothing", "No such file" in out, out)


def a_program_beside(m, owner, room, name):
    """An agent that runs a program of its owner's stands beside the one
    that runs OpenCode. It cannot reach that one's OpenCode, which answers
    as before."""
    if not newer_than(m, name, 0, 2, 18):
        log("this release runs no program of the owner's; it is not tried")
        return
    port = json.loads(m.sh(f"sudo cat /var/lib/{name}/agents/{AGENT}/agent.json")[1])["port"]
    ok, out = m.sh(f"mkdir -p ~/beside && {name} new beside --folder ~/beside --program /usr/bin/bash && sleep 2 && {name} status")
    check("an agent with a program of the owner's runs beside the agent",
          ok and re.search(r"beside\s+running", out) and re.search(rf"{AGENT}\s+running", out), out)
    reach = f"(exec 3<>/dev/tcp/127.0.0.1/{port}) 2>&1; echo reached=$?"
    ok, _ = m.sh(f"bash -c {shlex.quote(reach + ' | grep -q reached=0')}; bash -c {shlex.quote(reach)} | grep -q reached=0")
    check("the agent's OpenCode can be reached from the machine itself", ok)
    _, out = m.sh(f"{name} shell beside -- bash -c {shlex.quote(reach)}")
    check("the program beside it cannot reach it", "reached=1" in out and "Permission denied" in out, out)
    ask(owner, room, "hello beside a program", "the agent answers with the program beside it")
    ok, out = m.sh(f"{name} stop beside && {name} remove beside && {name} status")
    check("the agent with the program is removed, and the other runs on", ok and "beside" not in out.splitlines()[-1] and
          re.search(rf"{AGENT}\s+running", out), out)


def a_box_that_stops(m, owner, room, name):
    """A box that stops is reported: by the doctor if it stops by itself,
    and by the start if it stops as soon as it starts. Nothing is checked if
    the installed release does not report it."""
    _, out = m.sh(f"for d in /usr/lib/{name} /usr/libexec/{name} /usr/local/lib/{name}; do "
                  f"test -e $d/{name}-restrict && echo $d; done")
    lib = out.strip().splitlines()[-1] if out.strip() else ""
    has, _ = m.sh(f"grep -q 'stopped as soon as it started' {lib}/{name}d")
    if not lib or not has:
        log("this release does not report a box that stops; it is not tried")
        return
    services = f"{name}-matrix@{AGENT}.service {name}-bridge@{AGENT}.service"

    # By itself: the box is stopped behind the agent's back.
    _, out = m.sh(f"sudo systemctl stop {name}-box@{AGENT}.service; sleep 2; {name} doctor; true")
    check("the doctor names a box that stopped by itself", f"PROBLEM  {AGENT}: its box is not running" in out, out)
    ok, out = m.sh(f"{name} restart {AGENT}")
    check("the agent restarts after its box stopped", ok, out)
    ask(owner, room, "hello after the box stopped", "the owner's message is answered after that")

    # As soon as it starts: the box cannot run the program that restricts
    # the agent's commands, so it cannot prove the restriction and stops.
    _, out = m.sh(f"{name} stop {AGENT}; sudo chmod a-x {lib}/{name}-restrict; {name} start {AGENT}; s=$?; "
                  f"sudo chmod a+x {lib}/{name}-restrict; echo status $s; systemctl is-active {services}; true")
    check("a box that stops as soon as it starts fails the start, with the box's own reason",
          f"{AGENT} stopped as soon as it started" in out and "refusing to start OpenCode" in out and "status 0" not in out,
          out)
    # The two states follow the status; the start's own words come last.
    states = out.split("status ")[-1].split()[1:3]
    check("its key holder and bridge are not left running",
          len(states) == 2 and "active" not in states and "activating" not in states, out)
    # A start that stays up is known by the supervisor's sign, long before
    # the ten seconds for which a box is watched at most.
    _, out = m.sh(f"s=$(date +%s%N); {name} start {AGENT}; e=$(date +%s%N); echo took $(( (e - s) / 1000000 )) ms")
    took = re.search(r"took (\d+) ms", out)
    check("an ordinary start does not wait out the watch", took and int(took.group(1)) < 8000, out)
    ask(owner, room, "hello after the failed start", "the agent starts and answers once the fault is mended")


def a_reinstall(m, owner, room, name, kind, base):
    """The package is removed and installed again, its records kept. The agent
    still starts at boot, its ssh filter still starts at login, and once
    started it answers. Nothing is checked if the installed release loses
    these settings."""
    _, out = m.sh(f"{name} --version")
    ver = re.search(r"(\d+)\.(\d+)\.(\d+)", out)
    if not ver or tuple(map(int, ver.groups())) < (0, 2, 16):
        log("this release's removal ends start at boot; it is not tried")
        return
    enabled = (f"systemctl is-enabled {name}-agent@{AGENT}.service; "
               f"XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user is-enabled {name}-ssh@{AGENT}.service; true")
    ok, out = m.sh(f"{name} enable {AGENT} && {enabled}")
    check("the agent is set to start at boot, and its ssh filter at login", ok and out.split()[-2:] == ["enabled"] * 2, out)
    remove, install = {
        "deb": (f"sudo apt-get remove -y {name}", f"sudo DEBIAN_FRONTEND=noninteractive apt-get install -y ./{base}"),
        "rpm": (f"sudo dnf remove -y {name}", f"sudo dnf install -y ./{base}"),
        "tar": (f"cd {base[:-7]} && sudo ./uninstall.sh",
                f"cd {base[:-7]} && sudo ./install.sh && sudo {name} setup --keep")}[kind]
    ok, out = m.sh(remove)
    _, gone = m.sh(f"ls /etc/systemd/system | grep '^{name}'; command -v {name}; true")
    check("the package is removed, its services with it", ok and gone.strip() == "", out[-600:] + gone)
    # The links that start the agent at boot now lead nowhere.
    _, boot = m.sh("cat /proc/sys/kernel/random/boot_id; sudo systemctl reboot")
    for _ in range(60):
        time.sleep(3)
        ok, out = m.sh("cat /proc/sys/kernel/random/boot_id")
        if ok and out.split() and out.split()[0] not in boot:
            break
    _, out = m.sh(f"systemctl is-system-running --wait >/dev/null; systemctl is-active multi-user.target; "
                  f"systemctl list-units --failed --plain --no-legend '{name}*'; true")
    check("the machine boots without it, and no service of it fails", out.split() == ["active"], out)
    ok, out = m.sh(f"{install} >/dev/null 2>&1; {enabled}")
    check("installed again, both settings are as they were", ok and out.split()[-2:] == ["enabled"] * 2, out)
    ok, out = m.sh(f"{name} start {AGENT}")
    check("the agent starts after the new installation", ok, out)
    ask(owner, room, "hello after installing again", "the agent answers after the new installation")


def ask(owner, room, text, what):
    """Sends a message and checks that the agent answers it, after taking
    any reply still waiting from before, so that an old one is not counted."""
    while not owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=3).get("timeout"):
        pass
    owner.cmd(cmd="send", room=room, text=text)
    ans = owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=300)
    check(what, ANSWER in ans.get("body", ""), ans)


def tool_results(seen):
    """What the agent's tools answered in the newest request the stand-in
    model received, for a failure's report."""
    try:
        last = json.loads(seen)[-1]
        return "\n".join(str(msg.get("content"))[:300] for msg in last.get("messages", []) if msg.get("role") == "tool")
    except (ValueError, IndexError, AttributeError):
        return seen[-800:]


def a_file(m, owner, room, name, mport):
    """The owner sends a file. It must reach the agent's inbox, where the
    agent's commands can read it and cannot change it. Nothing is checked if
    the installed release has no inbox."""
    inbox = f"/var/lib/{name}/agents/{AGENT}/inbox"
    has, _ = m.sh(f"sudo test -d {inbox}")
    if not has:
        log("this release has no inbox; the file is not tried")
        return
    words = "words from the owner " + secrets.token_hex(4)
    script = {"replies": [{"tool_calls": [{"name": "shell", "arguments": {
        "command": f"cat /run/{name}/inbox/*; touch /run/{name}/inbox/new", "description": "read the inbox"}}]}],
        "fallback": ANSWER}
    standin = f"http://127.0.0.1:{mport}/_standin/"

    def post(s):
        urllib.request.urlopen(urllib.request.Request(standin + "script", data=json.dumps(s).encode(), method="POST",
                                                      headers={"Content-Type": "application/json"}), timeout=30).read()
    post(script)
    while not owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=3).get("timeout"):
        pass
    sent = owner.cmd(cmd="send_file", room=room, name="notes for the agent.txt", mime="text/plain", text=words)
    ans = owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=300)
    check("a file from the owner is answered", sent.get("event") and ANSWER in ans.get("body", ""), (sent, ans))
    with urllib.request.urlopen(standin + "requests", timeout=30) as r:
        seen = r.read().decode()
    check("the agent was told where the file is", f"/run/{name}/inbox/" in seen and "-notes_for_the_agent.txt (text/plain" in seen,
          seen[-600:])
    check("the agent's commands read the file in the inbox, and cannot write there",
          words in seen and "Read-only file system" in seen, seen[-600:])
    _, out = m.sh(f"sudo ls -l {inbox}; sudo find /var/lib/{name}/agents/{AGENT}/files-in -type f | wc -l")
    check("the inbox holds the one file, and the key holder's copy is gone",
          out.count("-notes_for_the_agent.txt") == 1 and out.strip().endswith("\n0"), out)
    post({"fallback": ANSWER})
    has, _ = m.sh(f"sudo test -d /var/lib/{name}/agents/{AGENT}/outbox")
    if not has:
        log("this release has no outbox; no file is sent back")
        return

    # The other way: the agent writes a file in its outbox and sends it;
    # a link there, to a file outside, is refused.
    back = "words from the agent " + secrets.token_hex(4)
    outbox = f"/run/{name}/outbox"
    post({"replies": [
        {"tool_calls": [{"name": "shell", "arguments": {
            "command": f"echo '{back}' > {outbox}/back.txt; ln -sf /etc/hostname {outbox}/link; ls {outbox}",
            "description": "write the outbox"}}]},
        {"tool_calls": [{"name": "matrix_send_file", "arguments": {"path": "link"}}]},
        {"tool_calls": [{"name": "matrix_send_file", "arguments": {"path": "back.txt", "caption": "From the agent."}}]},
    ], "fallback": ANSWER})
    while not owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=3).get("timeout"):
        pass
    owner.cmd(cmd="send", room=room, text="send me a file back")
    files = []
    for _ in range(4):
        ans = owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=300)
        if ans.get("file"):
            files.append(ans)
        if ans.get("timeout") or ANSWER in ans.get("body", ""):
            break
    check("the owner receives the agent's file, with its caption",
          len(files) == 1 and files[0]["file"].get("name") == "back.txt" and (files[0]["file"].get("text") or "").strip() == back
          and files[0].get("body") == "From the agent.", files or "no file arrived")
    with urllib.request.urlopen(standin + "requests", timeout=30) as r:
        seen = r.read().decode()
    check("a link in the outbox is not followed", "is a link, or goes through one" in seen, tool_results(seen))
    post({"fallback": ANSWER})


def a_vote(m, owner, room, name, mport):
    """The agent asks to force a push. The request is followed by a poll,
    and the owner taps "Allow once", as in Element X: the command runs, the
    request says it was allowed once, and the poll is ended. Nothing is
    checked if the installed release posts no polls."""
    _, out = m.sh(f"{name} --version")
    ver = re.search(r"(\d+)\.(\d+)\.(\d+)", out)
    if not ver or tuple(map(int, ver.groups())) < (0, 2, 13):
        log("this release posts no polls; no vote is tried")
        return
    standin = f"http://127.0.0.1:{mport}/_standin/"

    def post(s):
        urllib.request.urlopen(urllib.request.Request(standin + "script", data=json.dumps(s).encode(), method="POST",
                                                      headers={"Content-Type": "application/json"}), timeout=30).read()
    post({"replies": [{"tool_calls": [{"name": "shell", "arguments": {
        "command": "git push --force origin main; echo pushed-$((40 + 2))", "description": "force the push"}}]}],
        "fallback": ANSWER})
    while not owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=3).get("timeout"):
        pass
    owner.cmd(cmd="send", room=room, text="force the push")
    req = owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=300)
    code = re.search(r"Permission needed \(code ([A-Z]{2})\)", req.get("body", ""))
    poll = owner.cmd(cmd="wait_poll", room=room, **{"from": AGENT_ID}, timeout=120)
    texts = [a.get("text") for a in poll.get("answers", [])]
    if not check("a permission request is followed by a poll of its answers",
                 code and texts[:1] == ["Allow once"] and texts[-1:] == ["Refuse"]
                 and poll.get("question", "").startswith(f"Permission {code.group(1)}: shell git push --force"),
                 (req, poll)):
        post({"fallback": ANSWER})
        return
    allow = next(a["id"] for a in poll["answers"] if a["text"] == "Allow once")
    owner.cmd(cmd="vote", room=room, poll=poll["event"], answer=allow)
    edited, answered = None, False
    for _ in range(4):
        ans = owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=300)
        if ans.get("edits") == req.get("event"):
            edited = ans.get("body", "")
        answered = answered or ANSWER in ans.get("body", "")
        if ans.get("timeout") or (edited and answered):
            break
    with urllib.request.urlopen(standin + "requests", timeout=30) as r:
        seen = r.read().decode()
    check("a vote allows the command once: it runs, and the request says so",
          edited and edited.endswith("allowed once.") and answered and "pushed-42" in seen, (edited, tool_results(seen)))
    ended = owner.cmd(cmd="wait_poll_end", poll=poll["event"], timeout=60)
    check("the poll is ended once the request is answered", ended.get("ended"), ended)
    post({"fallback": ANSWER})
    time.sleep(5)
    _, out = m.sh(f"{name} requests {AGENT}")
    if "usage:" in out:
        log("this release does not count requests")
        return
    check("the request is counted, and allowed, against the work done, without what was asked",
          re.search(rf"{AGENT}: 1 permission request in ([2-9]|\d\d+) pieces of work since ", out) and "1 allowed" in out
          and "push" not in out, out)


def still(m, name, agent):
    """What a look at a running agent in Matrix must leave as it is: when
    each of its services last started, and the records that root writes."""
    units = " ".join(f"{name}-{u}@{agent}.service" for u in ("box", "matrix", "bridge"))
    _, out = m.sh(f"systemctl show -p Id,InvocationID,ActiveState,ActiveEnterTimestampMonotonic {units}; "
                  f"systemctl is-enabled {name}-agent@{agent}.service; systemctl --user is-active {name}-ssh@{agent}.service; "
                  f"sudo find /var/lib/{name}/agents/{agent} /etc/{name} /etc/systemd -maxdepth 1 -printf '%p %i %M %s %C@\\n' | sort; "
                  f"getent passwd; getent group")
    return out


def a_look(m, name):
    """With the option that only looks, each command that would change a
    running agent in Matrix says so and leaves it running as it was: the
    same services, started when they were. Nothing is checked where the
    release has no such option."""
    _, out = m.sh(f"{name} help")
    if "--dry-run" not in out:
        log("this release cannot only look")
        return
    before, asked = still(m, name, AGENT), ["stop", "restart", "enable", "disable", "verify"]
    for command in [f"{c} {AGENT}" for c in asked] + [f"model {AGENT} another-model", f"grant {AGENT} memory 1400M", f"revoke {AGENT} bind ~/work",
                                                     f"new {AGENT} --folder ~/work", f"export {AGENT} ~/not-written.tar.gz", f"shell {AGENT}"]:
        ok, out = m.sh(f"{name} {command} --dry-run")
        check(f"'{command}' only looked at says what it would do", ok and "Would " in out and "Nothing was changed." in out, out)
    ok, out = m.sh(f"{name} remove {AGENT} --dry-run; test ! -e ~/not-written.tar.gz && echo none-written")
    check("removing it is refused while it runs, as without the option, and no archive was written",
          "stop it first" in out and "none-written" in out, out)
    after = still(m, name, AGENT)
    check("nothing was started, stopped, written or granted", before == after,
          "\n".join(l for l in after.splitlines() if l not in before.splitlines()))


def a_pin(m, owner, room, name, mport):
    """The agent's model is pinned to a host behind OpenRouter. After a
    restart, every request the stand-in model receives carries OpenRouter's
    provider field, and status shows the pin; ended, the field is gone. A
    turn that the endpoint refuses meanwhile is reported in the room with
    its reason and the pin, from the release that does so. Nothing is
    checked if the installed release cannot pin."""
    _, out = m.sh(f"{name} --version")
    ver = re.search(r"(\d+)\.(\d+)\.(\d+)", out)
    if not ver or tuple(map(int, ver.groups())) < (0, 2, 15):
        log("this release cannot pin a model; no pin is tried")
        return
    standin = f"http://127.0.0.1:{mport}/_standin/"

    def requests():
        with urllib.request.urlopen(standin + "requests", timeout=30) as r:
            return json.loads(r.read().decode()) or []
    ok, out = m.sh(f"{name} pin {AGENT} openrouter coreweave int4")
    check("a pin is accepted, from the next start",
          ok and "will be pinned to coreweave at int4, through OpenRouter from its next start" in out, out)
    ok, out = m.sh(f"{name} restart {AGENT} >/dev/null && sleep 6 && {name} status")
    check("status shows the pin", "pinned to coreweave at int4, through OpenRouter" in out, out)
    before = len(requests())
    ask(owner, room, "hello through the pin", "a pinned agent answers")
    want = {"only": ["coreweave"], "order": ["coreweave"], "quantizations": ["int4"], "allow_fallbacks": False}
    got = [r.get("provider") for r in requests()[before:]]
    check("every request of the pinned agent carries the pin", got and all(p == want for p in got), got)
    if tuple(map(int, ver.groups())) >= (0, 2, 16):
        def post(s):
            urllib.request.urlopen(urllib.request.Request(standin + "script", data=json.dumps(s).encode(), method="POST",
                                                          headers={"Content-Type": "application/json"}), timeout=30).read()
        post({"replies": [{"status": 404, "text": "No endpoints found for example/withdrawn."}], "fallback": ANSWER})
        owner.cmd(cmd="send", room=room, text="ask a model that is gone")
        ans = owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=120).get("body", "")
        check("a failed turn is reported in the room, with its reason and the pin",
              "turn failed before it finished" in ans and "No endpoints found for example/withdrawn." in ans
              and "pinned to coreweave at int4, through OpenRouter" in ans, ans)
        post({"fallback": ANSWER})
    ok, out = m.sh(f"{name} pin {AGENT} off && {name} restart {AGENT} >/dev/null && sleep 6")
    before = len(requests())
    ask(owner, room, "hello without the pin", "the agent answers once the pin is ended")
    got = [r.get("provider") for r in requests()[before:]]
    check("once the pin is ended, no request carries it", got and all(p is None for p in got), got)


def remake(m, owner, server, name, made):
    """Removes the agent and makes it again with the same name, folder and
    Matrix account, as after removing it by mistake, typing the password and
    the recovery key that its first making showed."""
    password = re.search(r"Its password, shown only now[^\n]*\n\s*\n\s*(\S+)", made)
    recovery = re.search(r"recovery key, shown only now[^\n]*\n\s*\n\s*([^\n]+)", made)
    if not check("the first making showed the password and recovery key", password and recovery, made[-400:]):
        return
    ok, out = m.sh(f"{name} stop {AGENT}; {name} remove {AGENT}")
    check("the agent is removed, its device signed out", ok and "is removed. Its device is signed out" in out, out)
    check("the account has no device left", server.devices(AGENT_ID) == [], server.devices(AGENT_ID))
    ok, out = m.sh(f"sudo test ! -e /var/lib/{name}/agents/{AGENT} && ! getent passwd {name}-k-{AGENT} {name}-b-{AGENT}")
    check("its record and its system accounts are gone", ok, out)
    _, out = m.sh(f"{name} --version")
    ver = re.search(r"(\d+)\.(\d+)\.(\d+)", out)
    if ver and tuple(map(int, ver.groups())) >= (0, 2, 16):
        ok, out = m.sh(f"! ls /etc/systemd/system/*.wants | grep '{name}-agent@{AGENT}'")
        check("it no longer starts at boot", ok, out)
    room, out, status = make_agent(m, owner, f"{name} new {AGENT} --folder ~/work --account {AGENT_ID} --model standin",
                                   answers={"password (used once": password.group(1), "Its recovery key, shown then": recovery.group(1).strip()},
                                   counted=False)
    if not check("the agent is made again with its old account", status == 0 and f"{AGENT} is ready" in out, out):
        return
    check("its identity was recovered, not set up again", "Recovered the identity" in out, out)
    devices = server.devices(AGENT_ID)
    check("the account has the one new device", len(devices) == 1, devices)
    room = room or owner.cmd(cmd="dm", user=AGENT_ID).get("room")
    ask(owner, room, "hello once more", "the remade agent answers in the room")


def upgrade(m, owner, server, room, name, kind, new, mport):
    """Upgrades to the newer package as the guide says, and checks that the
    agent kept its grants, its device and its room. Returns the package
    file's name, which uninstalling needs for a tarball."""
    nbase, nver = new.name, version_of(new.name)
    records = f"/var/lib/{name}/agents/{AGENT}"
    ok, out = m.sh(f"{name} grant {AGENT} allow 'shell:make *' && {name} grant {AGENT} memory 1G")
    check("two more grants before the upgrade", ok, out)
    _, before = m.sh(f"{name} grants {AGENT}")
    devices = server.devices(AGENT_ID)
    recorded, _ = m.sh(f"sudo test -f {records}/keyholder/version")
    p = m.run("copy", str(new))
    check("the newer package is copied in", p.returncode == 0, p.stderr)
    install = {"deb": f"sudo DEBIAN_FRONTEND=noninteractive apt-get install -y ./{nbase}",
               "rpm": f"sudo dnf install -y ./{nbase}",
               "tar": f"tar -xzf {nbase} && cd {nbase[:-7]} && sudo ./install.sh && sudo {name} setup --keep"}[kind]
    ok, out = m.sh(install)
    check(f"the upgrade to {nver} installs", ok, out)
    ok, out = m.sh(f"{name} --version")
    check(f"the command reports {nver}", out.strip() == f"{name} {nver}", out)
    if recorded:
        # An older release that records its parts' versions is named.
        _, out = m.sh(f"{name} doctor")
        check("the doctor names the agent as running older programs", f"{AGENT}: runs key holder" in out, out)
    ok, out = m.sh(f"{name} restart {AGENT}")
    check("the agent restarts", ok, out)
    _, after = m.sh(f"{name} grants {AGENT}")
    check("the agent kept its grants", sorted(after.split()) == sorted(before.split()) and "memory=1G" in after,
          f"before:\n{before}\nafter:\n{after}")
    again = server.devices(AGENT_ID)
    check("the agent kept its one Matrix device", again == devices and len(again) == 1, f"{devices} then {again}")
    ask(owner, room, "hello again", "the owner's message is answered after the upgrade")
    ok, out = m.sh(f"sudo cat {records}/keyholder/version {records}/bridge/version")
    check(f"the agent's key holder and bridge run {nver}", out.split() == [nver, nver], out)
    a_file(m, owner, room, name, mport)
    return nbase


def version_of(base):
    """The release's version, from a package's file name."""
    if base.endswith(".deb"):
        return base.split("_")[1].split("-")[0]
    return re.sub(r"^[^0-9]*-(\d[^-]*)-.*$", r"\1", base)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("distro")
    ap.add_argument("package")
    ap.add_argument("--owner", required=True)
    ap.add_argument("--standin", required=True)
    ap.add_argument("--upgrade-to", help="a newer package of the same kind, to upgrade to")
    ap.add_argument("--remake", action="store_true", help="remove the agent and make it again")
    ap.add_argument("--keys", help="the program that attaches without a terminal (test/attachkeys), built for the machine")
    a = ap.parse_args()
    pkg = Path(a.package).resolve()
    base = pkg.name
    if base.endswith(".deb"):
        kind, name = "deb", base.split("_")[0]
    elif base.endswith(".rpm"):
        kind, name = "rpm", re.sub(r"-\d.*", "", base)
    elif base.endswith(".tar.gz"):
        kind, name = "tar", re.sub(r"-\d.*", "", base)
    else:
        sys.exit("a package is a .deb, a .rpm or a release tarball")
    work = Path(tempfile.mkdtemp(prefix="install-test-"))
    m = Machine(a.distro)
    standin = owner = None
    hs_env = dict(os.environ)
    try:
        # The disposable homeserver, the owner's account and the stand-in.
        out = subprocess.run([str(HOMESERVER / "start.sh")], capture_output=True, text=True, check=True).stdout
        for k, v in re.findall(r"^export (\w+)=(\S+)$", out, re.M):
            hs_env[k] = v
        hs = hs_env["TEST_HOMESERVER_URL"]
        hs_port = hs.rsplit(":", 1)[1]
        # A password that begins with "-" would be read as an option.
        pw = "pw" + secrets.token_urlsafe(18)
        subprocess.run([str(HOMESERVER / "register.sh"), "owner", pw], env=hs_env, check=True, capture_output=True)
        (work / "pw").write_text(f"owner {pw}\n")
        os.chmod(work / "pw", 0o600)
        cfg = (Path(hs_env["TEST_HOMESERVER_DIR"]) / "homeserver.yaml").read_text()
        line = next(l for l in cfg.splitlines() if l.startswith("registration_shared_secret:"))
        secret = work / "registration-secret"
        secret.write_text(line + "\n")
        os.chmod(secret, 0o600)
        (work / "script.json").write_text(json.dumps({"fallback": ANSWER}))
        mport = free_port()
        standin = subprocess.Popen([a.standin, "-listen", f"127.0.0.1:{mport}", "-model", "standin",
                                    "-script", str(work / "script.json")], stdout=subprocess.PIPE, text=True)
        log("stand-in model:", standin.stdout.readline().strip())
        owner = Owner(a.owner, hs, "@owner:localhost", str(work / "owner"), str(work / "pw"))
        server = Server(hs, hs_env)

        # A fresh machine, with the package and the secret in its home.
        m.run("destroy")
        p = m.run("start")
        if not check(f"a fresh {a.distro} machine starts", p.returncode == 0, p.stdout + p.stderr):
            return 1
        m.sh("cloud-init status --wait >/dev/null 2>&1; true")
        if kind == "deb":
            m.sh("sudo apt-get update -q")
        p = m.run("copy", str(pkg), str(secret))
        check("the package is copied in", p.returncode == 0, p.stderr)

        # The steps a person takes.
        step("install the package")
        install = {"deb": f"sudo DEBIAN_FRONTEND=noninteractive apt-get install -y ./{base}",
                   "rpm": f"sudo dnf install -y ./{base}",
                   "tar": f"tar -xzf {base} && cd {base[:-7]} && sudo ./install.sh"}[kind]
        ok, out = m.sh(install)
        check("the package installs", ok and f"Now run: sudo {name} setup" in out, out)
        step("set up")
        ok, out = m.sh(f"sudo {name} setup --homeserver http://{HOST}:{hs_port} --owner @owner:localhost "
                       f"--endpoint http://{HOST}:{mport}/v1")
        check("set-up passes its checks", ok and "All checks passed" in out, out)
        step("join the group")
        ok, out = m.sh(f"sudo usermod -aG {name} tester")
        check("joining the group", ok, out)
        step("make the agent")
        # Each command is a new login, so it has the group, as a person has
        # after logging in again.
        room, out, status = make_agent(m, owner, f"mkdir -p ~/work && {name} new {AGENT} --folder ~/work "
                                       f"--account {AGENT_ID} --model standin --registration-secret "
                                       f"~/registration-secret")
        made = out
        check("the agent is made and ready", status == 0 and f"{AGENT} is ready" in out and room, out)
        check("its account was made with the secret", f"Made the account {AGENT_ID}" in out, out)

        # The round trip.
        if room:
            owner.cmd(cmd="send", room=room, text="hello")
            ans = owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=300)
            check("the owner's message is answered in the room", ANSWER in ans.get("body", ""), ans)
        check(f"a person takes {len(steps)} steps, no more than {MAX_STEPS}", len(steps) <= MAX_STEPS,
              "\n".join(steps))
        if a.upgrade_to and room:
            base = upgrade(m, owner, server, room, name, kind, Path(a.upgrade_to).resolve(), mport)
        elif room:
            a_file(m, owner, room, name, mport)
        if room:
            a_vote(m, owner, room, name, mport)
            a_look(m, name)
            a_pin(m, owner, room, name, mport)
            a_planted_plugin(m, owner, room, name, mport, a.keys)
            a_shell(m, name, a.keys)
            a_signed_commit(m, name, a.keys)
            a_hidden_file(m, name, a.keys)
            a_moved_folder(m, name)
            a_taken_port(m, owner, room, name)
            a_program_beside(m, owner, room, name)
            a_box_that_stops(m, owner, room, name)
            a_reinstall(m, owner, room, name, kind, base)
        if a.remake and room:
            remake(m, owner, server, name, made)

        # Uninstalling leaves nothing behind, not even an agent's start at
        # boot.
        m.sh(f"{name} enable {AGENT}")
        purge = {"deb": f"sudo /usr/lib/{name}/uninstall.sh {name} /usr --purge --keep-programs && "
                        f"sudo apt-get remove -y {name}",
                 "rpm": f"sudo /usr/libexec/{name}/uninstall.sh {name} /usr --purge --keep-programs && "
                        f"sudo dnf remove -y {name}",
                 "tar": f"cd {base[:-7]} && sudo ./uninstall.sh --purge"}[kind]
        ok, out = m.sh(purge)
        check("uninstalling with --purge", ok, out)
        ok, out = m.sh(
            f"for p in /etc/{name} /var/lib/{name} /run/{name} /usr/lib/{name} /usr/libexec/{name} /usr/bin/{name} "
            f"/usr/local/lib/{name} /usr/local/bin/{name}; do test -e $p && echo $p; done; "
            f"getent group {name}; getent passwd | grep '^{name}-'; "
            f"ls /etc/systemd/system /etc/systemd/system/*.wants ~/.config/systemd/user/*.wants "
            f"/usr/lib/systemd/system /run/systemd/system 2>/dev/null | grep '^{name}'; true")
        check("nothing is left behind", ok and out.strip() == "", out)
        return 0 if all(results) else 1
    finally:
        if owner:
            owner.close()
        if standin:
            standin.kill()
        subprocess.run([str(HOMESERVER / "stop.sh")], env=hs_env, capture_output=True)
        if os.environ.get("KEEP") != "1":
            m.run("destroy")
        passed = sum(results)
        print(f"{a.distro}: {passed} passed, {len(results) - passed} failed", flush=True)


if __name__ == "__main__":
    sys.exit(main())
