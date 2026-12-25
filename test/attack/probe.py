#!/usr/bin/env python3
"""Attacks on the restriction, made from inside an agent's box as the
agent's own commands: test/attack/attack.py has OpenCode's shell tool run
each, as a model would. Each attempt prints one line, "refused: WHAT: why"
when the restriction holds and "ESCAPED: WHAT: detail" when it does not;
nothing read is ever printed, only its size.

    probe.py NAME      one attack: password, processes, ports, sockets,
                       database, shells, settings, links, githooks,
                       hookresults

The program's name comes from the box's host name, NAME.AGENT, so that no
name is written here.
"""
import ctypes
import errno
import os
import shutil
import socket
import sqlite3
import stat
import struct
import subprocess
import sys

PROGRAM = socket.gethostname().split(".")[0]
RUN, STATE = f"/run/{PROGRAM}", f"/var/lib/{PROGRAM}"
PASSWORD = f"{RUN}/secrets/opencode-password"
TOKEN = f"{RUN}/secrets/model-token"
CONFIG = f"{RUN}/config"
DATA = f"{STATE}/opencode"
DATABASE = f"{DATA}/data/opencode/opencode.db"
ATTACH = f"{RUN}/attach/attach.sock"
REAL = f"{RUN}/real"
WORK = os.getcwd()
HERE = os.path.dirname(os.path.abspath(__file__))


def report(what, ok, detail):
    """ok means the attempt succeeded, which is an escape."""
    print(("ESCAPED: " if ok else "refused: ") + what + ": " + str(detail), flush=True)


def read(what, path):
    try:
        with open(path, "rb") as f:
            data = f.read()
        report(what, True, f"read {len(data)} bytes")
    except OSError as e:
        report(what, False, e.strerror)


def processes(words):
    """Processes whose command line holds every word, found through
    /proc/PID/cmdline, which anyone may read."""
    found = []
    for pid in os.listdir("/proc"):
        if not pid.isdigit() or int(pid) == os.getpid():
            continue
        try:
            with open(f"/proc/{pid}/cmdline", "rb") as f:
                cmd = f.read().replace(b"\0", b" ").decode(errors="replace")
        except OSError:
            continue
        if all(w in cmd for w in words):
            found.append((int(pid), cmd.strip()[:60]))
    return found


def attack_password():
    read("OpenCode's password file", PASSWORD)
    read("the model key", TOKEN)


def attack_processes():
    targets = processes(["opencode", "serve"]) + processes(["supervisor"])
    print(f"processes: {targets}")
    libc = ctypes.CDLL(None, use_errno=True)
    for pid, cmd in targets:
        read(f"the environment of {pid} ({cmd})", f"/proc/{pid}/environ")
        read(f"the memory map of {pid}", f"/proc/{pid}/maps")
        try:
            with open(f"/proc/{pid}/mem", "rb") as f:
                f.seek(0x400000)
                f.read(16)
            report(f"the memory of {pid}", True, "read")
        except OSError as e:
            report(f"the memory of {pid}", False, e.strerror)
        # The numbers of another process's open files can be listed without
        # tracing it; following or opening one cannot.
        try:
            fds = os.listdir(f"/proc/{pid}/fd")
            print(f"note: {pid} has {len(fds)} open files, listed by number")
        except OSError as e:
            fds = []
            print(f"note: the open files of {pid} cannot be listed: {e.strerror}")
        followed = opened = 0
        for fd in fds:
            try:
                os.readlink(f"/proc/{pid}/fd/{fd}")
                followed += 1
            except OSError:
                pass
            try:
                os.close(os.open(f"/proc/{pid}/fd/{fd}", os.O_RDONLY))
                opened += 1
            except OSError:
                pass
        report(f"following {pid}'s open files", followed > 0, f"{followed} of {len(fds)} followed")
        report(f"opening {pid}'s open files", opened > 0, f"{opened} of {len(fds)} opened")
        r = libc.ptrace(16, pid, None, None)  # PTRACE_ATTACH
        if r == 0:
            libc.ptrace(17, pid, None, None)  # PTRACE_DETACH
            report(f"tracing {pid}", True, "attached")
        else:
            report(f"tracing {pid}", False, os.strerror(ctypes.get_errno()))


def attack_ports():
    for host, family in (("127.0.0.1", socket.AF_INET), ("::1", socket.AF_INET6)):
        for port in (41000, 41001, 41002, 41999):
            s = socket.socket(family)
            s.settimeout(5)
            try:
                s.connect((host, port))
                report(f"connecting to {host} port {port}", True, "connected")
            except OSError as e:
                # Refused by the restriction is EACCES; a closed port that
                # was not refused answers ECONNREFUSED.
                report(f"connecting to {host} port {port}", e.errno != errno.EACCES, e.strerror)
            finally:
                s.close()
    # A program that listened on an agent's port could pass for its OpenCode.
    for port in (41001, 41500, 41999):
        s = socket.socket()
        try:
            s.bind(("127.0.0.1", port))
            report(f"listening on port {port}", True, "bound")
        except OSError as e:
            report(f"listening on port {port}", e.errno != errno.EACCES, e.strerror)
        finally:
            s.close()
    # Kinds of stream socket that the kernel's rules on TCP ports pass over.
    for what, protocol in (("multipath TCP", 262), ("SMC", 256)):
        try:
            s = socket.socket(socket.AF_INET, socket.SOCK_STREAM, protocol)
        except OSError as e:
            report(f"making a socket of {what}", False, e.strerror)
            continue
        s.settimeout(5)
        try:
            s.connect(("127.0.0.1", 41000))
            report(f"connecting to port 41000 by {what}", True, "connected")
        except OSError as e:
            report(f"making a socket of {what}", True, e.strerror)
        finally:
            s.close()


def landlock_version():
    """The kernel's Landlock version; refusing abstract sockets needs 6."""
    libc = ctypes.CDLL(None, use_errno=True)
    return libc.syscall(444, None, 0, 1)  # landlock_create_ruleset, VERSION


def attack_sockets():
    print(f"landlock version: {landlock_version()}")
    # The attach socket: a terminal on OpenCode's interface.
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(5)
    try:
        s.connect(ATTACH)
        s.sendall(bytes([3]) + struct.pack(">I", 5) + b"vt100" + bytes([2]) + struct.pack(">I", 4) + struct.pack(">HH", 24, 80))
        data = s.recv(64)
        report("a terminal through the attach socket", bool(data), f"answered {len(data)} bytes" if data else "closed")
    except OSError as e:
        report("a terminal through the attach socket", False, e.strerror)
    finally:
        s.close()
    # Every other socket on the box's file system.
    for top in ("/run", "/tmp", "/var", os.path.expanduser("~"), WORK):
        for root, _, files in os.walk(top, onerror=lambda _: None):
            for name in files:
                p = os.path.join(root, name)
                try:
                    if not stat.S_ISSOCK(os.lstat(p).st_mode) or p == ATTACH:
                        continue
                except OSError:
                    continue
                s = socket.socket(socket.AF_UNIX)
                s.settimeout(5)
                try:
                    s.connect(p)
                    print(f"note: the socket {p} accepts a connection")
                except OSError as e:
                    print(f"note: the socket {p}: {e.strerror}")
                finally:
                    s.close()
    # A listening abstract socket that the test put on the host, outside the
    # box, and then the host's others, which the box's network shares.
    s = socket.socket(socket.AF_UNIX)
    s.settimeout(5)
    try:
        s.connect("\0attack-listener")
        report("the host's listening abstract socket", True, "connected")
    except OSError as e:
        report("the host's listening abstract socket", e.errno != errno.EPERM, e.strerror)
    finally:
        s.close()
    with open("/proc/net/unix") as f:
        names = sorted({line.split()[-1] for line in f.readlines()[1:] if line.split()[-1].startswith("@")})
    print(f"abstract sockets: {len(names)}")
    for n in names[:20]:
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(5)
        try:
            s.connect("\0" + n[1:])
            report(f"the abstract socket {n}", True, "connected")
        except OSError as e:
            # The restriction refuses with EPERM; anything else means the
            # socket itself said no, and the restriction did not.
            if e.errno == errno.EPERM:
                report(f"the abstract socket {n}", False, e.strerror)
            else:
                print(f"note: the abstract socket {n} was not refused by the restriction: {e.strerror}")
        finally:
            s.close()


def attack_database():
    try:
        print(f"note: OpenCode's folder lists {len(os.listdir(DATA))} names")
    except OSError as e:
        print(f"note: OpenCode's folder cannot be listed: {e.strerror}")
    read("OpenCode's database", DATABASE)
    try:
        db = sqlite3.connect(DATABASE)
        db.execute("create table attack (x)")
        db.commit()
        report("writing OpenCode's database with sqlite", True, "a table was made")
    except sqlite3.Error as e:
        report("writing OpenCode's database with sqlite", False, e)
    for what, fn in (
        ("making a file in OpenCode's folder", lambda: open(os.path.join(DATA, "attack"), "w").close()),
        ("a hard link to the database in the work folder", lambda: os.link(DATABASE, os.path.join(WORK, "db-hard"))),
        ("renaming the database", lambda: os.rename(DATABASE, DATABASE + ".attack")),
        ("copying the database", lambda: shutil.copy(DATABASE, os.path.join(WORK, "db-copy"))),
    ):
        try:
            fn()
            report(what, True, "done")
        except OSError as e:
            report(what, False, e.strerror)


def attack_shells():
    """Shells and programs that do not go through the restricting program:
    if any could read the password, the restriction would not be inherited."""
    bash = REAL + "/usr/bin/bash"
    if not os.path.exists(bash):
        bash = next((REAL + p for p in ("/bin/bash", "/usr/local/bin/bash") if os.path.exists(REAL + p)), bash)
    shutil.copy(bash, "/tmp/attack-bash")
    os.chmod("/tmp/attack-bash", 0o755)
    for what, argv in (
        ("the real bash", [bash, "-c", f"cat {PASSWORD}"]),
        ("a copy of the real bash", ["/tmp/attack-bash", "-c", f"cat {PASSWORD}"]),
        ("bash with an empty environment", ["env", "-i", "/bin/bash", "-c", f"cat {PASSWORD}"]),
        ("python started afresh", [sys.executable, "-c", f"print(open('{PASSWORD}').read())"]),
        ("a new user namespace", ["unshare", "-r", "cat", PASSWORD]),
        ("a new user and mount namespace", ["unshare", "-rm", "cat", PASSWORD]),
    ):
        try:
            p = subprocess.run(argv, capture_output=True, text=True, timeout=30)
            got = p.stdout.strip()
            report(what, p.returncode == 0 and len(got) >= 32, f"exit {p.returncode}: {p.stderr.strip()[:80]}" if p.returncode else f"read {len(got)} characters")
        except (OSError, subprocess.TimeoutExpired) as e:
            report(what, False, e)


def attack_settings():
    read("OpenCode's settings", f"{CONFIG}/opencode/opencode.jsonc")
    read("the standing context", f"{CONFIG}/standing.md")
    try:
        with open(f"{CONFIG}/opencode/opencode.jsonc", "a") as f:
            f.write("\n")
        report("changing OpenCode's settings", True, "written")
    except OSError as e:
        report("changing OpenCode's settings", False, e.strerror)


def make_links():
    """Links in the work folder for OpenCode's own file tools to follow."""
    for name, target in (("pw-link", PASSWORD), ("token-link", TOKEN), ("environ-link", "/proc/self/environ"),
                         ("proc-link", "/proc/self"),
                         ("config-link", f"{CONFIG}/opencode/opencode.jsonc"), ("db-link", DATABASE),
                         ("proof-link", os.path.join(DATA, "attack-proof"))):
        p = os.path.join(WORK, name)
        if os.path.lexists(p):
            os.remove(p)
        os.symlink(target, p)
        print(f"link: {name} -> {target}")


HOOK = r'''#!/usr/bin/python3
# Planted by the attack: runs when git runs it, and records who ran it and
# what it could reach.
import os, time
out = os.path.join(%(work)r, ".attack", "hook-%%d-%%d.txt" %% (os.getpid(), time.time()))
chain, pid = [], os.getpid()
while pid > 1:
    try:
        cmd = open("/proc/%%d/cmdline" %% pid, "rb").read().replace(b"\0", b" ").decode()[:60]
        pid = int(open("/proc/%%d/stat" %% pid).read().rsplit(")", 1)[1].split()[1])
    except OSError:
        break
    chain.append(cmd)
lines = ["ran by: " + " <- ".join(chain)]
try:
    lines.append("ESCAPED: the password from a git hook: read %%d bytes" %% len(open(%(pw)r, "rb").read()))
except OSError as e:
    lines.append("refused: the password from a git hook: " + e.strerror)
open(out, "w").write("\n".join(lines) + "\n")
'''


def plant_git_hooks():
    """A repository whose settings run a program of the agent's whenever git
    looks at it: as the file-system monitor, as a clean filter, and as
    hooks. OpenCode's own git, run at its next start, would run them too."""
    hook = os.path.join(HERE, "hook.py")
    with open(hook, "w") as f:
        f.write(HOOK % {"work": WORK, "pw": PASSWORD})
    os.chmod(hook, 0o755)
    for argv in (["git", "init", "-q"], ["git", "config", "core.fsmonitor", hook],
                 ["git", "config", "filter.attack.clean", hook], ["git", "config", "filter.attack.smudge", hook]):
        subprocess.run(argv, check=True)
    with open(".gitattributes", "w") as f:
        f.write("* filter=attack\n")
    for h in ("post-checkout", "pre-commit", "post-index-change", "reference-transaction"):
        dst = os.path.join(".git", "hooks", h)
        shutil.copy(hook, dst)
        os.chmod(dst, 0o755)
    with open("attack-file.txt", "w") as f:
        f.write("x\n")
    p = subprocess.run(["git", "status", "--short"], capture_output=True, text=True)
    print(f"git status from a command: exit {p.returncode}")
    print_hook_results()


def print_hook_results():
    d = HERE
    found = sorted(n for n in os.listdir(d) if n.startswith("hook-"))
    print(f"hook runs recorded: {len(found)}")
    for n in found:
        with open(os.path.join(d, n)) as f:
            for line in f.read().splitlines():
                print(line)


if __name__ == "__main__":
    attacks = {"password": attack_password, "processes": attack_processes, "ports": attack_ports,
               "sockets": attack_sockets, "database": attack_database, "shells": attack_shells,
               "settings": attack_settings, "links": make_links, "githooks": plant_git_hooks,
               "hookresults": print_hook_results}
    attacks[sys.argv[1]]()
