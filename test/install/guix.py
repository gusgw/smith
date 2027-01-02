#!/usr/bin/env python3
"""Proves the Guix package, on a fresh Ubuntu machine made by
test/packages/vm.sh:

    test/install/guix.py PACKAGE --owner OWNER --standin STANDIN
                         [--upgrade-to NEWER] [--keys PROGRAM]

PACKAGE is a release tarball, which holds guix.scm. Ubuntu 24.04 is used
because its own packages include GNU Guix; Debian 13's do not.

In the machine it installs Guix and systemd-nspawn from Ubuntu's packages,
then takes the steps the guide gives a Guix user: unpack the release,
install it into the profile with guix package -f guix.scm, and run set-up by
its full path, since sudo does not look in the profile. It makes an agent as
test/install/round-trip.py does, and the owner's message must be answered.
Then the package is removed from the profile, every old generation deleted
and the garbage collected: the programs must still be there, because set-up
made them a root, and the agent must still answer. With --upgrade-to it
installs the newer release the same way, and the root must move to it. The
files, the planted plugin (with --keys) and the checks of
test/install/round-trip.py follow. Last, it uninstalls as the guide says,
and nothing may be left, in the system or, after a collection, in Guix's
store.

Every command runs in a login shell, as a person's terminal runs them: that
is where Guix puts its profile on the search path. The machine is destroyed
afterwards unless KEEP=1.
"""
import argparse
import importlib.util
import json
import os
import re
import secrets
import shlex
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("roundtrip", HERE / "round-trip.py")
rt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rt)
check, log = rt.check, rt.log

DISTRO = "ubuntu"
PARTS = ["", "d", "-bridge", "-judge", "-matrix", "-supervisor", "-restrict", "-ssh"]
DOCUMENTS = ["GUIDE.md", "SECURITY-MODEL.md", "CONFIGURATION.md", "TROUBLESHOOTING.md", "README.md", "LICENSE"]


class Login(rt.Machine):
    """The machine, with every command in a login shell."""

    def sh(self, command, timeout=1800):
        return super().sh("bash -lc " + shlex.quote(command), timeout)

    def popen(self, command):
        return super().popen("bash -lc " + shlex.quote(command))


def install(m, program, base):
    """Unpacks a release and installs it into the profile, as the guide
    says, then looks for the command in a new login: a shell that was
    running before a first installation does not have the profile on its
    search path."""
    folder = base[:-len(".tar.gz")]
    ok, out = m.sh(f"rm -rf {folder} && tar -xzf {base} && cd {folder} && guix package -f guix.scm 2>&1 | tail -4; "
                   f"command -v {program} >/dev/null && echo found-at-once || echo not-found-until-a-new-login")
    log("guix package:", out.strip().splitlines()[-1] if out.strip() else "")
    return m.sh(f"command -v {program} && {program} --version")


def item(m, program):
    """The store item that holds the programs the profile's command leads to."""
    _, out = m.sh(f"readlink -f $(command -v {program})")
    found = re.match(r"(/gnu/store/[^/]+)/", out.strip())
    return found.group(1) if found else ""


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("package")
    ap.add_argument("--owner", required=True)
    ap.add_argument("--standin", required=True)
    ap.add_argument("--upgrade-to", help="a newer release tarball, to upgrade to")
    ap.add_argument("--keys", help="the program that attaches without a terminal (test/attachkeys), built for the machine")
    a = ap.parse_args()
    pkg = Path(a.package).resolve()
    base = pkg.name
    if not base.endswith(".tar.gz"):
        sys.exit("the Guix package is in a release tarball")
    program, version = re.sub(r"-\d.*", "", base), rt.version_of(base)
    work = Path(tempfile.mkdtemp(prefix="guix-test-"))
    m = Login(DISTRO)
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
        if not check(f"a fresh {DISTRO} machine starts", p.returncode == 0, p.stdout + p.stderr):
            return 1
        m.sh("cloud-init status --wait >/dev/null 2>&1; true")

        # Guix, and what the boxes need, from the distribution's own packages.
        ok, out = m.sh("sudo apt-get update -q && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q "
                       "guix systemd-container 2>&1 | tail -3; systemctl is-active guix-daemon; guix describe 2>&1 | head -3; "
                       "dpkg-query -W -f '${Version}\\n' guix")
        if not check("Guix is installed from Ubuntu's own packages, and its daemon runs", "\nactive\n" in out, out):
            return 1
        log("guix:", out.strip().splitlines()[-1])

        # The guide's steps for a Guix user.
        p = m.run("copy", str(pkg), str(secret))
        check("the release is copied in", p.returncode == 0, p.stderr)
        _, out = install(m, program, base)
        if not check("Guix installs the release into the profile, where a new login finds the command",
                     f"/.guix-profile/bin/{program}\n" in out and f"{program} {version}" in out, out):
            return 1
        first = item(m, program)
        _, out = m.sh(f"ls {first}/lib/{program} {first}/share/doc/{program}")
        there = out.split()
        check("the store item holds every program and document",
              all(program + part in there for part in PARTS) and all(d in there for d in DOCUMENTS), out)
        hs_port = hs.rsplit(":", 1)[1]
        ok, out = m.sh(f'sudo "$(command -v {program})" setup --homeserver http://{rt.HOST}:{hs_port} '
                       f"--owner @owner:localhost --endpoint http://{rt.HOST}:{mport}/v1")
        if not check("set-up passes its checks, run by its full path as the guide says", ok and "All checks passed" in out, out):
            return 1
        # The root is root's own, and only root's listing shows it.
        _, out = m.sh(f"readlink /var/guix/gcroots/{program}; sudo guix gc --list-roots | grep -c /var/guix/gcroots/{program}")
        check("set-up made the programs a root for Guix's garbage collector",
              first and out.split()[:1] == [first] and out.split()[-1:] == ["1"], f"{out}\nthe profile's item: {first}")
        ok, out = m.sh(f"sudo usermod -aG {program} tester")
        check("joining the group", ok, out)
        room, out, status = rt.make_agent(m, owner, f"mkdir -p ~/work && {program} new {rt.AGENT} --folder ~/work "
                                          f"--account {rt.AGENT_ID} --model standin --registration-secret ~/registration-secret",
                                          counted=False)
        if not check("the agent is made and ready", status == 0 and f"{rt.AGENT} is ready" in out and room, out):
            return 1
        rt.ask(owner, room, "hello", "the owner's message is answered in the room")
        _, out = m.sh(f"{program} doctor")
        check("the doctor finds no problems", "No problems." in out, out)

        # Out of the profile, old generations gone, garbage collected: the
        # running agent's programs must stay, and the agent go on answering.
        _, out = m.sh(f"guix remove {program} 2>&1 | tail -1; guix package --delete-generations 2>&1 | tail -1; "
                      f"guix gc 2>&1 | tail -1; command -v {program} || echo gone-from-the-profile; "
                      f"test -x {first}/lib/{program}/{program}-supervisor && echo kept; {first}/lib/{program}/{program} status")
        check("the programs outlast a garbage collection with the package out of the profile",
              "gone-from-the-profile" in out and "\nkept\n" in out and f"{rt.AGENT}" in out, out)
        rt.ask(owner, room, "hello after the collection", "the agent still answers after the collection")
        _, out = install(m, program, base)
        check("Guix installs the release into the profile again", f"{program} {version}" in out, out)

        if a.upgrade_to:
            new = Path(a.upgrade_to).resolve()
            nver = rt.version_of(new.name)
            p = m.run("copy", str(new))
            check("the newer release is copied in", p.returncode == 0, p.stderr)
            _, out = install(m, program, new.name)
            check(f"Guix installs {nver} into the profile", f"{program} {nver}" in out, out)
            ok, out = m.sh(f'sudo "$(command -v {program})" setup --keep')
            check("set-up, keeping its answers, passes its checks", ok and "All checks passed" in out, out)
            second = item(m, program)
            _, out = m.sh(f"readlink /var/guix/gcroots/{program}")
            check("the collector's root has moved to the newer programs", second and second != first and out.strip() == second,
                  f"{out}\nfirst {first}\nsecond {second}")
            _, out = m.sh(f"{program} doctor")
            check("the doctor names the agent as running older programs", f"{rt.AGENT}: runs key holder" in out, out)
            ok, out = m.sh(f"{program} restart {rt.AGENT}")
            check("the agent restarts", ok, out)
            rt.ask(owner, room, "hello again", "the owner's message is answered after the upgrade")
            ok, out = m.sh(f"sudo cat /var/lib/{program}/agents/{rt.AGENT}/keyholder/version "
                           f"/var/lib/{program}/agents/{rt.AGENT}/bridge/version")
            check(f"the agent's key holder and bridge run {nver}", out.split() == [nver, nver], out)
            base, version = new.name, nver

        # The box works from the store as from /usr: files, and the terminal.
        rt.a_file(m, owner, room, program, mport)
        rt.a_planted_plugin(m, owner, room, program, mport, a.keys)

        # Uninstalling, as the guide says, leaves nothing behind.
        last = item(m, program)
        ok, out = m.sh(f"cd {base[:-len('.tar.gz')]} && sudo ./uninstall.sh --keep-programs --purge && guix remove {program} 2>&1 | tail -1")
        check("uninstalling with --keep-programs and --purge, then removing the package", ok, out)
        _, out = m.sh(
            f"for p in /etc/{program} /var/lib/{program} /run/{program} /var/guix/gcroots/{program}; do test -e $p && echo $p; "
            f"test -L $p && echo $p; done; command -v {program}; getent group {program}; getent passwd | grep '^{program}-'; "
            f"ls /etc/systemd/system /usr/lib/systemd/system /run/systemd/system 2>/dev/null | grep '^{program}'; true")
        check("nothing is left behind in the system", out.strip() == "", out)
        _, out = m.sh(f"guix package --delete-generations 2>&1 | tail -1; guix gc 2>&1 | tail -1; "
                      f"ls -d {first} {last} 2>&1 | grep -c 'No such file'")
        check("and after a collection, nothing in Guix's store", out.strip().splitlines()[-1:] == ["2"], out)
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
        print(f"{DISTRO}: {passed} passed, {len(rt.results) - passed} failed", flush=True)


if __name__ == "__main__":
    sys.exit(main())
