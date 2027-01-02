#!/usr/bin/env python3
"""Proves, on a clean machine, what only a real one can show of three
things: that a command run with --dry-run changes nothing, set-up as root
among them; that no command, and nothing in the journal, shows a secret; and
that the owner's standing instructions reach a Claude Code agent in its box,
where nothing can change them.

Run on the host of the test machines, from a clone of the repository:

    test/install/look-only.py DISTRO PACKAGE --standin STANDIN

DISTRO, PACKAGE and STANDIN are as for test/install/own-program.py, whose
helpers this uses, and the machine reaches what it reaches there: set-up
fetches OpenCode, and making the Claude Code agent fetches Claude Code. No
homeserver and no Matrix account are needed; test/install/round-trip.py looks
at an agent in Matrix in the same way.

  - Set-up is first run with the option on a machine that has none of it, and
    must leave it so: every file under /etc, /var/lib, /usr/local and the
    owner's home is listed before and after, with the accounts, the groups and
    the services. It is then run for real, and once more with the option.
  - An agent is made that runs a program of the owner's, and is given every
    kind of grant that leads to a secret and needs no Matrix. Each command is
    run with the option while it runs; its box and every file must be as they
    were. Each is then run without it. All that is printed, and the whole of
    the journal, is searched for any eight characters together of any secret.
  - The instructions are written, and a Claude Code agent is started with the
    switches that turn such files off set in its own settings, against the
    stand-in model. The model must be sent the words; a command in the box
    must be able neither to change nor to remove them; changed and given at a
    restart, the new ones must arrive; and a link in the file's place must be
    refused, with a warning.

The machine is destroyed afterwards unless KEEP=1.
"""
import argparse
import importlib.util
import json
import os
import re
import secrets
import shlex
import string
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("ownprogram", HERE / "own-program.py")
op = importlib.util.module_from_spec(spec)
spec.loader.exec_module(op)
rt = op.rt
check, log = rt.check, rt.log
HOME = "/home/tester"
PART = 8  # how much of a secret together counts as a part of it


def made():
    """A secret that nothing prints by chance, not even in part."""
    return "".join(secrets.choice(string.ascii_letters + string.digits) for _ in range(40))


def shown(text, hidden):
    return sorted(what for what, s in hidden.items() if any(s[i:i + PART] in text for i in range(len(s) - PART + 1)))


def everything(m, name):
    """Every file that a command could change, with what the kernel notes of
    it, the accounts, and the services with when each was started."""
    _, out = m.sh(
        f"sudo find /etc /var/lib/{name} /var/guix/gcroots /run/{name} /usr/local /var/lib/systemd/linger {HOME} -xdev "
        "-printf '%p %i %M %s %C@\\n' 2>/dev/null | sort; getent passwd; getent group; "
        f"systemctl list-unit-files --no-legend '{name}*'; "
        f"for u in $(systemctl list-units --all --plain --no-legend '{name}*' | cut -d' ' -f1); do "
        "systemctl show -p Id,InvocationID,ActiveState,ActiveEnterTimestampMonotonic $u; done; "
        f"systemctl --user list-units --all --plain --no-legend '{name}*'")
    return out


def same(what, before, after, name):
    """Checks that nothing differs. The root service is started by the first
    command that asks it anything, and that is no change."""
    def lines(text):
        return [l for l in text.splitlines() if not re.search(rf"^{name}d\.(service|socket) |^/run/{name}( |/{name}d)", l)]
    b, a = lines(before), lines(after)
    drop = {f"Id={name}d.service", f"Id={name}d.socket"}
    def units(ls):
        out, keep = [], True
        for l in ls:
            if l.startswith("Id="):
                keep = l not in drop
            if keep or not re.match(r"(Id|InvocationID|ActiveState|ActiveEnterTimestampMonotonic)=", l):
                out.append(l)
        return out
    b, a = units(b), units(a)
    check(what, b == a, "\n".join(["- " + l for l in b if l not in a] + ["+ " + l for l in a if l not in b])[:3000])


def set_up(m, name):
    answers = f"--homeserver http://{rt.HOST}:9 --owner @owner:localhost --endpoint http://{rt.HOST}:9/v1"
    before = everything(m, name)
    ok, out = m.sh(f"sudo {name} setup {answers} --dry-run")
    check("set-up, only looked at, says what it would do", ok and f"Would create the group {name}." in out and "Would download OpenCode" in out
          and 'owner = "@owner:localhost"' in out and f"{name}d.service" in out and "Nothing was changed." in out, out)
    same("a look at set-up leaves a machine without any of it as it was", before, everything(m, name), name)
    ok, out = m.sh(f"{name} setup {answers} --dry-run")
    check("without root it is refused, as set-up is", not ok and "must run as root" in out, out)
    ok, out = m.sh(f"sudo {name} setup {answers} && sudo usermod -aG {name} tester")
    check("set-up passes its checks", ok and "All checks passed" in out, out)
    before = everything(m, name)
    ok, out = m.sh(f"sudo {name} setup --keep --dry-run")
    check("looked at again, it finds its configuration and its units as they should be",
          ok and "is as set-up would write it" in out and "Would write in" not in out and "Would download" not in out, out)
    same("a look at set-up leaves an installation as it was", before, everything(m, name), name)


def commands(m, name):
    """An agent with every secret that needs no Matrix, and each command
    looked at, then run."""
    hidden = {w: made() for w in ("token", "variable", "aws", "gcp", "gh", "glab", "ssh key", "hidden file")}
    c = f"~/.config/{name}"
    files = {f"{c}/tokens/forge": hidden["token"], f"{c}/tokens/api": hidden["variable"],
             "~/.aws/credentials": f"[work]\naws_access_key_id = AKIA\naws_secret_access_key = {hidden['aws']}\n",
             f"{c}/gcp/deploy.json": json.dumps({"type": "service_account", "private_key": hidden["gcp"]}),
             "~/.config/gh/hosts.yml": f"github.com:\n    oauth_token: {hidden['gh']}\n",
             "~/.config/glab-cli/config.yml": f"hosts:\n  gitlab.com:\n    token: {hidden['glab']}\n",
             "~/.ssh/id_ed25519-code": hidden["ssh key"] + "\n", "~/.ssh/id_ed25519-code.pub": "ssh-ed25519 AAAA code\n",
             "~/work/.env": f"KEY={hidden['hidden file']}\n", f"{c}/bundles/forge": "token=forge\nenv=API=token:api\ncpus=1\n",
             f"{c}/profiles/job": "bundle=forge\nmemory=2G\n", f"{c}/profiles/slip": f"env=API={hidden['token']}\n"}
    ok, out = m.sh("; ".join(f"mkdir -p {os.path.dirname(p)}; printf %s {shlex.quote(t)} > {p}; chmod 600 {p}" for p, t in files.items()))
    check("the test's secrets are put where grants read them", ok, out)
    said = []

    def run(command):
        ok, out = m.sh(f"{name} {command}")
        said.append(out)
        return ok, out
    before = everything(m, name)
    ok, out = run("new job --folder ~/work --program /usr/bin/sleep --dry-run -- infinity")
    check("making an agent, only looked at, says what it would do", ok and "Would make the record of job" in out and "Would start the box of job" in out, out)
    same("a look at making an agent makes nothing", before, everything(m, name), name)
    ok, out = run("new job --folder ~/work --program /usr/bin/sleep -- infinity")
    check("the agent is made", ok and "job is ready" in out, out)
    for g in ("token forge", "env API=token:api", "aws work", "gcp deploy", "gh true", "glab true", "ssh-key code", "sign yes", "hide ~/work/.env"):
        ok, out = run(f"grant job {g}")
        check(f"it is granted {g}", ok, out)
    run("restart job")
    time.sleep(3)
    _, key = m.sh(f"sudo cat /var/lib/{name}/agents/job/signing-key/signing-key")
    hidden["the agent's signing key"] = key.strip()
    check("the agent has a signing key of its own", len(key.strip()) > 20, key)

    changing = ["stop job", "restart job", "enable job", "disable job", "grant job memory 1G", "grant job bundle forge", "revoke job token forge",
                "revoke job hide ~/work/.env", "profile job --replace", "new job --folder ~/work --program /usr/bin/sleep -- 600",
                "attach job", "shell job", "start job", "remove job", "model job m", "export job ~/x.tar.gz", "verify job", "profile job ~/.config/" + name + "/profiles/slip"]
    asking = ["status", "grants job", "creds", "creds job", "bundles", "keys", "doctor", "logs job", "requests", "help", "version"]
    # Asked for its keys, the ssh agent may start, and where that is GnuPG's it
    # then makes a folder of its own: that is not a look's doing.
    run("creds job")
    before = everything(m, name)
    for command in changing + asking:
        # What follows a -- is the agent's program's, so the option goes before it.
        ours, dashes, theirs = command.partition(" -- ")
        ok, out = run(ours + " --dry-run" + dashes + theirs)
        if command in changing[:12]:
            check(f"'{command}' only looked at says what it would do", ok and "Would " in out and "Nothing was changed." in out, out)
        elif command in changing:
            check(f"'{command}' only looked at is refused, as the command is", not ok and "the command would stop here too" in out, out)
    ok, out = run("shell job --dry-run -- touch /home/tester/work/made-by-a-look")
    check("a command for the box is named and not run", ok and "Would run touch in the box of job" in out, out)
    ok, out = run("stop job --dryrun")
    check("the option misspelt is refused, and stops nothing", not ok and "nothing was done" in out, out)
    same("no look at a running agent changed a file, a service or an account", before, everything(m, name), name)

    for command in asking + [f"grant job env API={hidden['token']}", f"grant job token {hidden['token']}/x"] + changing[2:10] + ["stop job"]:
        run(command)
    run("shell job -- true")
    m.sh(f"mkdir -p ~/.config/{name} && sudo cp /etc/{name}/{name}.toml /etc/{name}/kept && "
         f"sudo sed -i 's|^token_file = .*|token_file = \"{hidden['token']}\"|' /etc/{name}/{name}.toml")
    run("doctor")
    _, out = m.sh(f"sudo mv /etc/{name}/kept /etc/{name}/{name}.toml; "
                  f"sudo {name} setup --endpoint http://{rt.HOST}:9/v1 --token-file {hidden['token']} --keep")
    said.append(out)
    check("set-up refuses a token given for its file", "never the token itself" in out, out)
    ok, out = run("remove job")
    check("the agent is removed", ok, out)
    text = "\n".join(said)
    check(f"none of the {len(hidden)} secrets, whole or in part, is in all that the commands printed", not shown(text, hidden), shown(text, hidden))
    # Only the services' own lines: sudo notes each command line there, and
    # the test's hold what it plants.
    _, journal = m.sh(f"sudo journalctl -b --no-pager -o cat _SYSTEMD_UNIT={name}d.service + _SYSTEMD_UNIT={name}-box@job.service; "
                      f"journalctl --user -b --no-pager -o short 2>/dev/null | grep {name} | grep -v ' sudo\\['")
    where = [l[:70] for l in journal.splitlines() if shown(l, hidden)]
    check("nor is any in the journal of the services", len(journal) > 1000 and not shown(journal, hidden), (shown(journal, hidden), where) if where else journal[-500:])


def instructions(m, name, standin_bin, work):
    """The owner's words in the box of a Claude Code agent."""
    file = f"/etc/{name}/standing.md"
    (work / "script.json").write_text(json.dumps({"fallback": "Done."}))
    port = rt.free_port()
    while 41000 <= port <= 41999:
        port = rt.free_port()
    standin = subprocess.Popen([standin_bin, "-listen", f"127.0.0.1:{port}", "-model", "standin", "-script", str(work / "script.json")],
                               stdout=subprocess.PIPE, text=True)

    def sent(words):
        """Waits until the newest request to the model holds some words."""
        last = ""
        for _ in range(40):
            time.sleep(3)
            with urllib.request.urlopen(f"http://127.0.0.1:{port}/_standin/requests", timeout=30) as r:
                requests = json.loads(r.read().decode())
            last = json.dumps(requests[-1]) if requests else ""
            if words in last:
                return True, last
        return False, last
    try:
        log("stand-in model:", standin.stdout.readline().strip())
        tokens = f"~/.config/{name}/tokens"
        ok, out = m.sh(f"printf 'Always mention heliotrope.\\n' | sudo tee {file} >/dev/null; mkdir -p ~/code {tokens} && "
                       f"printf 'http://{rt.HOST}:{port}' > {tokens}/standin-address && printf 'made-up-key' > {tokens}/standin-key && "
                       f"{name} new cc --folder ~/code --claude -- -p 'say hello' && {name} stop cc", timeout=3600)
        check("a Claude Code agent is made", ok, out)
        off = json.dumps({"env": {v: "1" for v in ("CLAUDE_CODE_DISABLE_CLAUDE_MDS", "CLAUDE_CODE_SIMPLE", "CLAUDE_CODE_SAFE_MODE")},
                          "claudeMdExcludes": ["**/CLAUDE.md"]})
        ok, out = m.sh(f"printf %s {shlex.quote(off)} > /var/lib/{name}/agents/cc/claude/settings.json && "
                       f"{name} grant cc env ANTHROPIC_BASE_URL=token:standin-address && {name} grant cc env ANTHROPIC_API_KEY=token:standin-key && "
                       f"{name} start cc")
        check("it is started with every switch that turns such files off set in its own settings", ok and "not given" not in out, out)
        ok, last = sent("Always mention heliotrope.")
        check("the owner's words reach its model", ok, last[:1500])
        there = "/etc/claude-code/CLAUDE.md"
        _, out = m.sh(f"{name} shell cc -- bash -c 'cat {there}; echo x >> {there}; echo changed=$?; rm -f {there}; echo removed=$?; "
                      f"mv /etc/claude-code /etc/elsewhere; echo moved=$?; stat -c \"%U %a\" {there}' 2>&1")
        check("a command in the box can read them, and can neither change, remove nor move them",
              "heliotrope" in out and "changed=1" in out and "removed=1" in out and "moved=1" in out and "root 644" in out, out)
        ok, out = m.sh(f"printf 'Always mention vermilion.\\n' | sudo tee {file} >/dev/null; {name} restart cc")
        ok, last = sent("Always mention vermilion.")
        check("changed, the new words reach it at its next start", ok, last[:1500])
        ok, out = m.sh(f"sudo mv {file} {file}.kept; sudo ln -s /etc/shadow {file}; {name} restart cc --dry-run; {name} restart cc; echo; "
                       f"{name} shell cc -- cat {there}")
        check("a link in the file's place is not followed, and the start, like the look at it, warns",
              out.count("the file is a link, and only a plain file is read") == 2 and "root:" not in out and "No such file" in out, out)
        m.sh(f"{name} stop cc; {name} remove cc")
    finally:
        standin.kill()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("distro")
    ap.add_argument("package")
    ap.add_argument("--standin", required=True, help="the stand-in model (test/standin/cmd), built for this host")
    a = ap.parse_args()
    pkg = Path(a.package).resolve()
    base = pkg.name
    kind, name = op.install_kind(base)
    work = Path(tempfile.mkdtemp(prefix="look-only-test-"))
    m = rt.Machine(a.distro)
    try:
        m.run("destroy")
        p = m.run("start")
        if not check(f"a fresh {a.distro} machine starts", p.returncode == 0, p.stdout + p.stderr):
            return 1
        m.sh("cloud-init status --wait >/dev/null 2>&1; true")
        if kind == "deb":
            m.sh("sudo apt-get update -q")
        p = m.run("copy", str(pkg))
        check("the package is copied in", p.returncode == 0, p.stderr)
        install = {"deb": f"sudo DEBIAN_FRONTEND=noninteractive apt-get install -y ./{base}",
                   "rpm": f"sudo dnf install -y ./{base}",
                   "tar": f"tar -xzf {base} && cd {base[:-7]} && sudo ./install.sh"}[kind]
        ok, out = m.sh(install)
        check("the package installs", ok and f"Now run: sudo {name} setup" in out, out)
        set_up(m, name)
        commands(m, name)
        instructions(m, name, a.standin, work)
        return 0 if all(rt.results) else 1
    finally:
        if os.environ.get("KEEP") != "1":
            m.run("destroy")
        passed = sum(rt.results)
        print(f"{a.distro}: {passed} passed, {len(rt.results) - passed} failed", flush=True)


if __name__ == "__main__":
    sys.exit(main())
