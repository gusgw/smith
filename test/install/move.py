#!/usr/bin/env python3
"""Proves that an agent moves from one clean machine to another.

Run on the host of the test machines, from a clone of the repository:

    test/install/move.py FROM TO PACKAGE --owner OWNER --standin STANDIN [--to-package PACKAGE]

FROM and TO are two of arch, debian, ubuntu and fedora (test/packages/vm.sh
makes one machine for each), and must differ. PACKAGE is a release's .deb,
.rpm or tarball for FROM, and for TO as well unless --to-package names
another. OWNER and STANDIN are as for test/install/round-trip.py, whose
helpers this test uses: the scripted owner, and the stand-in model. The
disposable homeserver and the stand-in run on this host, and both machines
reach them at QEMU's address for the host.

On FROM it installs the package, makes an agent, has a conversation with it,
gives it a project with a git repository in it, and grants it a token and an
ssh key that only FROM has. It exports the agent, and checks that the copy
left behind can be neither started nor made again. It carries the archive to
TO, where the package is installed and set up but nothing else is. An
archive altered on the way is refused there by its seal, and leaves nothing.
The archive as it was exported is imported into a folder with another name.
Then:

- the conversation has arrived: the model is given what was said on FROM,
  and is told the new folder;
- the project has arrived, with its remote, its branch, its uncommitted
  change and its untracked file, seen by git inside the agent's box, and
  with a second working tree that works there; what was over the size limit,
  and a pipe, were left out and listed;
- what the owner changed in OpenCode's interface has arrived, and a plugin
  named beside it has not;
- the token and the ssh key that TO does not have are named by the import,
  by creds and by the doctor;
- the agent answers in the room, once, and starts at boot as it did;
- a message sent while the agent was on its way is refused with a notice;
- the account has one device, the new one.

Then the copy left on FROM is brought back, as a restored backup would
bring it: its mark is undone and it is started. It cannot answer, because
its device was signed out. It is removed. Last, the same archive is
imported a second time, on FROM, and only that latest copy answers: the one
on TO is signed out in its turn. Its box is then killed, as when memory runs
out, and an export stops what goes on without it. Both machines are
destroyed afterwards unless KEEP=1.
"""
import argparse
import gzip
import importlib.util
import json
import os
import re
import secrets
import select
import shlex
import subprocess
import sys
import tempfile
import time
import urllib.request
import zlib
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("roundtrip", HERE / "round-trip.py")
rt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rt)
check, log = rt.check, rt.log
AGENT, AGENT_ID, ANSWER = rt.AGENT, rt.AGENT_ID, rt.ANSWER
WORD = "heliotrope-" + secrets.token_hex(3)
ARCHIVE = "probe-archive.tar.gz"


def package(path):
    """A package's kind, the program's name, and the file's name."""
    base = Path(path).name
    if base.endswith(".deb"):
        return "deb", base.split("_")[0], base
    if base.endswith(".rpm"):
        return "rpm", re.sub(r"-\d.*", "", base), base
    if base.endswith(".tar.gz"):
        return "tar", re.sub(r"-\d.*", "", base), base
    sys.exit("a package is a .deb, a .rpm or a release tarball")


def install(m, pkg, hs_port, mport, extra=()):
    """A fresh machine with the package installed and set up, the tester
    in the program's group, and git, which the project needs."""
    kind, name, base = package(pkg)
    m.run("destroy")
    p = m.run("start")
    if not check(f"a fresh {m.distro} machine starts", p.returncode == 0, p.stdout + p.stderr):
        return None
    m.sh("cloud-init status --wait >/dev/null 2>&1; true")
    if kind == "deb":
        m.sh("sudo apt-get update -q")
    m.sh("command -v git >/dev/null || sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q git >/dev/null 2>&1 || "
         "sudo dnf install -y -q git >/dev/null 2>&1 || sudo pacman -Sy --noconfirm --needed git >/dev/null 2>&1; true")
    p = m.run("copy", str(pkg), *[str(e) for e in extra])
    check(f"the package is copied to {m.distro}", p.returncode == 0, p.stderr)
    command = {"deb": f"sudo DEBIAN_FRONTEND=noninteractive apt-get install -y ./{base}",
               "rpm": f"sudo dnf install -y ./{base}",
               "tar": f"tar -xzf {base} && cd {base[:-7]} && sudo ./install.sh"}[kind]
    ok, out = m.sh(command)
    check(f"the package installs on {m.distro}", ok and f"Now run: sudo {name} setup" in out, out)
    ok, out = m.sh(f"sudo {name} setup --homeserver http://{rt.HOST}:{hs_port} --owner @owner:localhost "
                   f"--endpoint http://{rt.HOST}:{mport}/v1 && sudo usermod -aG {name} tester")
    check(f"set-up passes its checks on {m.distro}", ok and "All checks passed" in out, out)
    return name


def drive(m, command, answers, timeout=1200):
    """Runs a command in the machine and types each answer, once, when the
    words before it appear, in order. Returns the command's status and what
    it printed."""
    proc = m.popen(command)
    buf, shown, seen = "", 0, 0
    answers = list(answers)
    deadline = time.time() + timeout
    while time.time() < deadline:
        r, _, _ = select.select([proc.stdout], [], [], 1)
        if r:
            chunk = os.read(proc.stdout.fileno(), 4096)
            if not chunk:
                break
            buf += chunk.decode(errors="replace")
        nl = buf.rfind("\n") + 1
        for line in buf[shown:nl].splitlines():
            log(f"{m.distro}:", line)
        shown = max(shown, nl)
        while answers and answers[0][0] in buf[seen:]:
            prompt, answer = answers.pop(0)
            seen = buf.index(prompt, seen) + len(prompt)
            proc.stdin.write(answer.encode() + b"\n")
    try:
        proc.wait(60)
    except subprocess.TimeoutExpired:
        proc.kill()
    return proc.returncode, buf


def requests(mport):
    with urllib.request.urlopen(f"http://127.0.0.1:{mport}/_standin/requests", timeout=30) as r:
        return json.loads(r.read().decode()) or []


def answers(owner, room, wait=20):
    """Every message from the agent that arrives within a while."""
    out = []
    while True:
        ans = owner.cmd(cmd="wait_message", room=room, **{"from": AGENT_ID}, timeout=wait)
        if ans.get("timeout"):
            return out
        out.append(ans.get("body", ""))


def a_project(m):
    """A project as an agent leaves it: a repository with a remote, a second
    branch and a second working tree with a commit on no branch, a change
    not committed, a file not tracked, a file over the limit, a link that
    leads out, two pipes, and names with a line's end in them."""
    script = r"""set -e
cd ~/work
git init -q -b main . && git config user.name tester && git config user.email tester@example.org
echo 'the first line' > notes.txt && mkdir -p src && echo 'package main' > src/main.go
git add -A && git commit -q -m 'the first commit'
git remote add origin https://forge.example.org/me/project.git
git branch side
git worktree add -q --detach review
(cd review && echo 'only here' > only-here.txt && git add only-here.txt && git commit -q -m 'work on no branch')
echo 'a second line, not committed' >> notes.txt
echo 'not tracked' > untracked.txt
head -c 3000000 /dev/urandom > large.bin
ln -s /etc/hostname leads-out
mkfifo a-pipe "$(printf 'odd\npipe')"
printf 'odd\n' > "$(printf 'two\nlines.txt')"
"""
    ok, out = m.sh(script)
    return check("a project with a repository is made in the agent's folder", ok, out)


def altered(archive, out):
    """Writes a copy of an archive in which the agent is granted another
    token than it was, with the seal as it was: what someone can do who has
    the file and not the agent's identity. The words are as long as those
    they replace, so that the file is whole in every other way."""
    unpack = zlib.decompressobj(31)
    body = unpack.decompress(archive.read_bytes())
    was, now = b"token=search-api", b"token=search-any"
    assert unpack.eof and unpack.unused_data and was in body
    out.write_bytes(gzip.compress(body.replace(was, now)) + unpack.unused_data)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("source", metavar="FROM")
    ap.add_argument("target", metavar="TO")
    ap.add_argument("package")
    ap.add_argument("--to-package", help="the package for TO, if it is of another kind than FROM's")
    ap.add_argument("--owner", required=True)
    ap.add_argument("--standin", required=True)
    a = ap.parse_args()
    if a.source == a.target:
        sys.exit("FROM and TO are two machines, so two distributions")
    pkg = Path(a.package).resolve()
    to_pkg = Path(a.to_package).resolve() if a.to_package else pkg
    work = Path(tempfile.mkdtemp(prefix="move-test-"))
    old, new = rt.Machine(a.source), rt.Machine(a.target)
    standin = owner = None
    hs_env = dict(os.environ)
    try:
        out = subprocess.run([str(rt.HOMESERVER / "start.sh")], capture_output=True, text=True, check=True).stdout
        for k, v in re.findall(r"^export (\w+)=(\S+)$", out, re.M):
            hs_env[k] = v
        hs = hs_env["TEST_HOMESERVER_URL"]
        hs_port = hs.rsplit(":", 1)[1]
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
        server = rt.Server(hs, hs_env)

        name = install(old, pkg, hs_port, mport, extra=[secret])
        if not name or install(new, to_pkg, hs_port, mport) != name:
            check("both machines have the same program installed", False)
            return 1

        # The agent on the old machine, as one that has worked there.
        room, made, status = rt.make_agent(old, owner, f"mkdir -p ~/work && {name} new {AGENT} --folder ~/work "
                                           f"--account {AGENT_ID} --model standin --registration-secret ~/registration-secret",
                                           counted=False)
        if not check("the agent is made on the old machine", status == 0 and f"{AGENT} is ready" in made and room, made):
            return 1
        password = re.search(r"Its password, shown only now[^\n]*\n\s*\n\s*(\S+)", made)
        recovery = re.search(r"recovery key, shown only now[^\n]*\n\s*\n\s*([^\n]+)", made)
        if not check("its making showed the password and the recovery key", password and recovery, made[-400:]):
            return 1
        rt.ask(owner, room, f"remember the word {WORD}", "the agent answers on the old machine")
        record = f"/var/lib/{name}/agents/{AGENT}"
        ok, out = old.sh(f"{name} stop {AGENT} >/dev/null; "
                         f"mkdir -p ~/.config/{name}/tokens ~/.ssh && echo token-of-the-old-machine > ~/.config/{name}/tokens/search-api && "
                         f"ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519-code && "
                         f"{name} grant {AGENT} token search-api && {name} grant {AGENT} ssh-key code && "
                         f"{name} grant {AGENT} allow 'shell:make *' && {name} grant {AGENT} memory 1G && {name} grant {AGENT} sign yes && "
                         f"{name} enable {AGENT} && "
                         "printf '%s' '{\"session\": {\"sidebar\": \"hide\"}, \"plugins\": [\"planted-plugin\"]}' > "
                         f"{record}/terminal/cli.json && echo 'put by for the owner' > {record}/outbox/kept.txt && "
                         f"{name} start {AGENT} && sleep 6 && {name} keys")
        check("the agent is given a token, an ssh key, a signing key and a preference, and starts at boot", ok, out)
        old_key = re.search(rf"{AGENT}: (ssh-ed25519 \S+)", out)
        if not a_project(old):
            return 1
        _, old_grants = old.sh(f"{name} grants {AGENT}")

        # The export.
        ok, out = old.sh(f"{name} export {AGENT} ~/{ARCHIVE} --max-file 1M")
        exported = out
        check("the export stops the agent, writes the archive and marks the agent as moved",
              ok and f"{AGENT} stopped." in out and f"{AGENT} is marked as moved" in out, out)
        check("the export lists what it leaves out: a file over the limit, and a pipe",
              "large.bin: it is larger than the limit" in out and "a-pipe: it is a pipe" in out
              and "leads-out: it is a link that leads out of the folder" in out, out)
        check("a name with a line's end in it is printed on one line, the end spelt out", r"odd\npipe: it is a pipe" in out, out)
        ok, out = old.sh(f"stat -c '%a %U' ~/{ARCHIVE}; tar -tzf ~/{ARCHIVE} | head -3; "
                         f"tar -xzOf ~/{ARCHIVE} manifest.json; "
                         f"for w in token-of-the-old-machine {shlex.quote(password.group(1))}; do "
                         f"tar -xzOf ~/{ARCHIVE} | grep -c -a -F -e \"$w\"; done; true")
        check("only the owner can read the archive, and the agent's key holder has sealed it",
              out.startswith("600 tester") and "The agent's key holder has sealed it" in exported, out)
        check("tar lists the archive, which begins with its manifest", "manifest.json" in out and '"kind": "opencode"' in out, out)
        check("the archive holds neither the token nor the account's password", out.strip().endswith("0\n0"), out[-200:])
        ok, out = old.sh(f"sudo tar -tzf /home/tester/{ARCHIVE} | grep -E 'keyholder|passphrase|signing-key|\\.ssh|large.bin|a-pipe'; true")
        check("the archive holds no key holder store, no signing key, nothing over the limit and no pipe", out.strip() == "", out)

        _, out = old.sh(f"{name} start {AGENT}; echo status=$?; {name} status; "
                        f"sudo systemctl start {name}-agent@{AGENT}.service; echo boot=$?; "
                        f"sudo journalctl -b --no-pager -o cat -u {name}-agent@{AGENT}.service | tail -3; "
                        f"{name} new {AGENT} --folder ~/work --account {AGENT_ID} --model standin; echo new=$?")
        check("the copy left behind is not started, by its owner or as at boot, and says what to do",
              "status=1" in out and "boot=0" not in out and out.count("was exported on") >= 2
              and f"{name} remove {AGENT}" in out and f"{name} export {AGENT} --undo" in out, out)
        check("status shows it as moved", re.search(rf"{AGENT}\s+moved", out), out)
        check("it is not made again under the same name", "new=1" in out and "Already made" not in out, out)

        # A message while the agent is on its way.
        owner.cmd(cmd="send", room=room, text="sent while the agent was on its way")

        # The archive travels by the host.
        local = work / ARCHIVE
        p = subprocess.run([str(rt.VM), a.source, "ssh", f"cat {ARCHIVE}"], capture_output=True)
        local.write_bytes(p.stdout)
        p = new.run("copy", str(local))
        check("the archive is carried to the new machine", p.returncode == 0 and local.stat().st_size > 1000, p.stderr)

        # Someone alters the archive on its way. The import finds it out by
        # the seal, and leaves nothing: the only device is the old copy's.
        before = server.devices(AGENT_ID)
        altered(local, work / "altered.tar.gz")
        new.run("copy", str(work / "altered.tar.gz"))
        status, out = drive(new, f"{name} import ~/altered.tar.gz --folder ~/altered", [
            ("or no: ", "yes"),
            ("(used once, not kept): ", password.group(1)),
            ("Its recovery key, shown then: ", recovery.group(1).strip()),
        ])
        check("an archive that was altered on its way is refused by its seal",
              status not in (0, None) and "key holder did not seal it as it is" in out and "Unpacked the" not in out, out)
        _, out = new.sh(f"{name} status; ls -d ~/altered; sudo ls /var/lib/{name}/agents; echo end")
        check("nothing is left of it, and no other device is on the account",
              AGENT not in out and server.devices(AGENT_ID) == before, (out, server.devices(AGENT_ID), before))

        # The import, into a folder with another name, by an owner whose new
        # files nobody else may read.
        status, out = drive(new, f"umask 077; {name} import ~/{ARCHIVE}", [
            ("Where does the project go on this machine?", "~/moved"),
            ("or no: ", "yes"),
            ("(used once, not kept): ", password.group(1)),
            ("Its recovery key, shown then: ", recovery.group(1).strip()),
        ])
        imported = out
        if not check("the import ends with the agent ready", status == 0 and f"{AGENT} is ready on this machine" in out, out):
            return 1
        check("the import shows the agent's owner and where the project goes",
              "@owner:localhost, this installation's owner" in out and "into /home/tester/moved" in out, out)
        check("the import names the token and the ssh key that this machine does not have",
              re.search(r"token=search-api\s+missing", out) and re.search(r"ssh-key=code\s+missing", out)
              and "Not on this machine yet" in out, out)
        check("the import says what the archive left out", "large.bin: it is larger than the limit" in out, out)
        check("the import says that the agent has a new signing key", "Keys do not travel" in out, out)
        check("the import finds the archive as the agent's key holder sealed it",
              "nothing in it has been changed" in out and out.index("nothing in it has been changed") < out.index("Unpacked the project"), out)
        check("the import signs out the copy left behind", "Signed out the account's 1 other device(s)" in out, out)
        check("it takes only how the interface looks from the preferences", "not: plugins" in out, out)
        devices = server.devices(AGENT_ID)
        check("the account has one device, the new one", len(devices) == 1, devices)

        # In the room: one notice for what was sent on the way, then answers.
        notices = answers(owner, room, wait=30)
        check("a message sent while the agent was on its way is refused, with one notice",
              len([n for n in notices if "sent before the agent was recovered" in n]) == 1 and ANSWER not in "".join(notices), notices)
        before = len(requests(mport))
        owner.cmd(cmd="send", room=room, text="hello on the new machine")
        got = answers(owner, room, wait=40)
        check("the agent answers on the new machine, once", got.count(ANSWER) == 1 and len(got) == 1, got)
        asked = requests(mport)[before:]
        last = json.dumps(asked[-1]) if asked else ""
        check("the conversation arrived: the model is given what was said on the old machine", WORD in last, last[-600:])
        check("the model is told the agent's new folder", "/home/tester/moved" in last, last[-600:])
        _, out = new.sh(f"sudo journalctl -b --no-pager -o cat -u {name}-bridge@{AGENT}.service | grep -c 'moved the conversation to /home/tester/moved'")
        check("the bridge moved the conversation with OpenCode's own move", out.strip() not in ("", "0"), out)
        _, out = new.sh(f"cd {record} && sudo -u \"$(sudo stat -c %U bridge)\" cat outbox/kept.txt")
        check("the bridge can read what the agent had put by for the owner, whatever the importer's umask", "put by for the owner" in out, out)

        # The project, as git in the agent's box sees it.
        inside = ("git status --porcelain; echo ---; git remote -v; echo ---; git branch --list; echo ---; git log --oneline | wc -l; "
                  "echo ---; cat notes.txt; ls; test -L leads-out && readlink leads-out")
        _, out = new.sh(f"{name} shell {AGENT} -- sh -c {shlex.quote(inside)}")
        parts = out.split("---")
        check("the repository arrived with its uncommitted change and its untracked file",
              len(parts) == 5 and " M notes.txt" in parts[0] and "?? untracked.txt" in parts[0], out)
        check("the repository arrived with its remote and its branches",
              len(parts) == 5 and "https://forge.example.org/me/project.git" in parts[1] and "side" in parts[2] and "main" in parts[2]
              and parts[3].strip() == "1", out)
        check("the files arrived, a link as a link, and what was left out did not",
              len(parts) == 5 and "a second line, not committed" in parts[4] and "untracked.txt" in parts[4] and "/etc/hostname" in parts[4]
              and "large.bin" not in parts[4] and "a-pipe" not in parts[4], out)
        _, out = new.sh(f"{name} shell {AGENT} -- sh -c 'git worktree prune; git -C review status --short; git -C review log --oneline -1; cat review/only-here.txt'")
        check("the second working tree works where it arrived, with the commit that only it held",
              "work on no branch" in out and "only here" in out and "fatal" not in out, out)
        ok, out = new.sh("ls ~/moved | cat -A | grep -c 'two'; find ~/moved -type p -o -type s -o -type b -o -type c | wc -l; "
                         "find ~/moved -perm /6000 | wc -l")
        check("the odd name arrived, and no pipe, device or set-user-id file was made", out.split()[-2:] == ["0", "0"] and out.split()[0] != "0", out)

        # The record: preferences, grants, the start at boot, a new key.
        _, out = new.sh(f"sudo cat {record}/terminal/cli.json; echo; sudo ls {record}/terminal")
        check("what was changed in OpenCode's interface arrived, and no plugin with it",
              '"sidebar": "hide"' in out and "planted-plugin" not in out, out)
        _, new_grants = new.sh(f"{name} grants {AGENT}")
        check("the agent has every grant it had, its folder's at the new place",
              sorted(new_grants.replace("/home/tester/moved", "/home/tester/work").split("\n")) == sorted(old_grants.split("\n")),
              f"before:\n{old_grants}\nafter:\n{new_grants}")
        _, out = new.sh(f"{name} creds {AGENT}; {name} doctor; systemctl is-enabled {name}-agent@{AGENT}.service; {name} keys")
        check("creds and the doctor name the missing token and the missing key, and what makes each",
              re.search(r"token=search-api\s+missing .*put the token in that file", out) and re.search(r"ssh-key=code\s+missing", out)
              and f"PROBLEM  {AGENT}: token=search-api is missing" in out and f"PROBLEM  {AGENT}: ssh-key=code is missing" in out, out)
        check("the agent starts at boot on the new machine, as it did on the old", "\nenabled\n" in out, out)
        new_key = re.search(rf"{AGENT}: (ssh-ed25519 \S+)", out)
        check("the agent has a signing key of its own again, and not the old one",
              old_key and new_key and old_key.group(1) != new_key.group(1), (old_key and old_key.group(1), out[-300:]))

        # The copy left behind, brought back as a restored backup would bring it.
        _, out = old.sh(f"{name} export {AGENT} --undo && {name} start {AGENT}; sleep 15; {name} status; "
                        f"sudo journalctl -b --no-pager -o cat -u {name}-matrix@{AGENT}.service | grep \"no longer accepts this device's login\" | tail -1")
        check("a copy brought back has lost its device: its key holder stops, and is not started again",
              "no longer accepts this device's login" in out and "key holder failed" in out, out)
        owner.cmd(cmd="send", room=room, text="hello to whichever copy is listening")
        got = answers(owner, room, wait=40)
        check("with both copies started, one answer comes, from the new machine", got.count(ANSWER) == 1 and len(got) == 1, got)
        ok, out = old.sh(f"{name} stop {AGENT}; {name} remove {AGENT}")
        check("the old copy is removed, and is found signed out already",
              ok and f"{AGENT} is removed. Its device is signed out of Matrix." in out, out)
        check("the account still has its one device", server.devices(AGENT_ID) == devices, server.devices(AGENT_ID))

        # The same archive imported a second time: the latest copy answers,
        # and the one before it is signed out in its turn.
        status, out = drive(old, f"{name} import ~/{ARCHIVE} --folder ~/again", [
            ("or no: ", "yes"),
            ("(used once, not kept): ", password.group(1)),
            ("Its recovery key, shown then: ", recovery.group(1).strip()),
        ])
        check("the archive is imported a second time, on the first machine",
              status == 0 and f"{AGENT} is ready on this machine" in out and "Signed out the account's 1 other device(s)" in out, out)
        again = server.devices(AGENT_ID)
        check("the account has one device, of the latest copy", len(again) == 1 and again != devices, again)
        answers(owner, room, wait=20)
        owner.cmd(cmd="send", room=room, text="hello after the second import")
        got = answers(owner, room, wait=40)
        check("after a second import one copy answers, once", got.count(ANSWER) == 1 and len(got) == 1, got)
        _, out = new.sh(f"sleep 5; {name} status; sudo journalctl -b --no-pager -o cat -u {name}-matrix@{AGENT}.service | "
                        "grep \"no longer accepts this device's login\" | tail -1")
        check("the copy before it has stopped listening", "no longer accepts this device's login" in out and "key holder failed" in out, out)

        # The box dies, as when memory runs out, and the key holder and the
        # bridge go on without it. An export then stops those too.
        _, out = old.sh(f"sudo systemctl kill -s KILL {name}-box@{AGENT}.service; sleep 3; systemctl is-active {name}-matrix@{AGENT}.service; "
                        f"echo ---; {name} export {AGENT} ~/last.tar.gz; echo status=$?; echo ---; "
                        f"systemctl is-active {name}-matrix@{AGENT}.service {name}-bridge@{AGENT}.service; {name} status")
        parts = out.split("---")
        check("an export of an agent whose box has died stops its key holder and its bridge",
              len(parts) == 3 and "status=0" in parts[1] and "\nactive" not in parts[2] and re.search(rf"{AGENT}\s+moved", parts[2]), out)

        for m, p in ((old, pkg), (new, to_pkg)):
            kind, _, base = package(p)
            purge = {"deb": f"sudo /usr/lib/{name}/uninstall.sh {name} /usr --purge --keep-programs && sudo apt-get remove -y {name}",
                     "rpm": f"sudo /usr/libexec/{name}/uninstall.sh {name} /usr --purge --keep-programs && sudo dnf remove -y {name}",
                     "tar": f"cd {base[:-7]} && sudo ./uninstall.sh --purge"}[kind]
            ok, out = m.sh(purge)
            check(f"uninstalling with --purge on {m.distro}", ok, out)
        log("the export said:\n" + exported)
        log("the import said:\n" + imported)
        return 0 if all(rt.results) else 1
    finally:
        if owner:
            owner.close()
        if standin:
            standin.kill()
        subprocess.run([str(rt.HOMESERVER / "stop.sh")], env=hs_env, capture_output=True)
        if os.environ.get("KEEP") != "1":
            old.run("destroy")
            new.run("destroy")
        passed = sum(rt.results)
        print(f"{a.source} to {a.target}: {passed} passed, {len(rt.results) - passed} failed", flush=True)


if __name__ == "__main__":
    sys.exit(main())
