"""An agent's key holder, run as the command line and the root service run
it: logged in once, asked for the owner's invitation, made to compare emoji,
and left serving its socket."""

import json
import os
import queue
import socket
import subprocess
import threading
from pathlib import Path

from lib import ROOT, WAIT, Failed, say, until


def binary():
    """The key holder built from this tree. The runner that builds it may
    keep its builds elsewhere, so both places are tried."""
    given = os.environ.get("KEYHOLDER_BIN")
    if given:
        return given
    target = os.environ.get("CARGO_TARGET_DIR", str(ROOT / "matrix" / "target"))
    built = Path(target) / "debug" / "keyholder"
    if not built.is_file():
        raise Failed(f"no key holder at {built}: run cargo build -p keyholder "
                     "in matrix/, or set KEYHOLDER_BIN")
    return str(built)


class Lines:
    """The JSON lines a program prints, read as they come."""

    def __init__(self, process, what):
        self.what = what
        self.got = queue.Queue()
        threading.Thread(target=self._read, args=(process,), daemon=True).start()

    def _read(self, process):
        for line in process.stdout:
            self.got.put(line)
        self.got.put(None)

    def next(self, kind, timeout=WAIT):
        """The next line of that type; the others are passed over."""
        while True:
            try:
                line = self.got.get(timeout=timeout)
            except queue.Empty:
                raise Failed(f"{self.what} printed no {kind!r} in {timeout:.0f} s")
            if line is None:
                raise Failed(f"{self.what} ended before it printed {kind!r}")
            try:
                message = json.loads(line)
            except ValueError:
                continue
            if message.get("type") == kind:
                return message


class KeyHolder:
    """One agent's key holder, with its keys in the test's folder."""

    def __init__(self, world, user):
        self.world = world
        self.user = f"@{user}:localhost"
        self.password = world.register(user)
        self.dir = world.dir / f"kh-{user}"
        self.dir.mkdir()
        passphrase = self.dir / "passphrase"
        passphrase.write_text("a passphrase of this test's own\n")
        passphrase.chmod(0o600)
        self.socket = self.dir / "s"
        self.rooms = self.dir / "rooms"
        self.env = {
            **os.environ,
            "KEYHOLDER_STATE_DIR": str(self.dir / "state"),
            "KEYHOLDER_HOMESERVER": world.homeserver,
            "KEYHOLDER_PASSPHRASE_FILE": str(passphrase),
            "KEYHOLDER_ROOMS_FILE": str(self.rooms),
            "KEYHOLDER_SOCKET": str(self.socket),
        }
        self.log = self.dir / "log"
        self.processes = []
        world.cleanups.append(self.stop)
        world.logs.append(self.log)
        self.command("login", self.user, "agent under test", input=self.password + "\n")

    def _start(self, *arguments):
        with open(self.log, "ab") as log:
            process = subprocess.Popen(
                [binary(), *arguments], env=self.env, text=True,
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log)
        self.processes.append(process)
        return process

    def command(self, *arguments, input=None):
        process = self._start(*arguments)
        out, _ = process.communicate(input, timeout=WAIT)
        if process.returncode != 0:
            raise Failed(f"keyholder {arguments[0]} failed: {self.log.read_text()[-2000:]}")
        return out

    def invitation(self, owner):
        """Wait for the owner's invitation, and grant the room, as the command
        that makes an agent does once the owner says yes."""

        def look():
            for line in self.command("invites", owner).splitlines():
                got = json.loads(line)
                if got.get("from_owner"):
                    return got
            return None

        got = until("an invitation from the owner", look, every=1)
        self.rooms.write_text(got["room"] + "\n")
        return got

    def verify(self, owner):
        """Start the comparison of emoji; it then waits for the owner."""
        process = self._start("verify", owner)
        lines = Lines(process, "the key holder's verify")
        # What the command line prints while it waits for the owner.
        lines.waiting = lines.next("waiting")["message"]
        return process, lines

    def serve(self):
        """Serve the socket, as the agent's service does."""
        process = self._start("run")
        until("the key holder's socket", self._listening)
        return process

    def _listening(self):
        with socket.socket(socket.AF_UNIX) as s:
            s.connect(str(self.socket))
        return True

    def room(self):
        return self.rooms.read_text().strip()

    def stop(self):
        for process in self.processes:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=20)
                except subprocess.TimeoutExpired:
                    say("a key holder that did not end when asked is killed")
                    process.kill()
                    process.wait()
        self.processes.clear()


class Bridge:
    """The bridge's end of the key holder's socket, as docs/protocol.md has
    it: it takes the messages, acknowledges them, and can post."""

    def __init__(self, keyholder):
        self.socket = socket.socket(socket.AF_UNIX)
        self.socket.connect(str(keyholder.socket))
        keyholder.world.cleanups.append(self.socket.close)
        self.file = self.socket.makefile("rw")
        self.got = []
        self.requests = 0
        self.send({"type": "hello", "versions": [1]})
        threading.Thread(target=self._read, daemon=True).start()
        self.owner = self.wait("welcome")["owner"]

    def _read(self):
        try:
            for line in self.file:
                message = json.loads(line)
                self.got.append(message)
                if message["type"] == "message":
                    self.send({"type": "ack", "event_id": message["event_id"]})
        except (OSError, ValueError):
            pass

    def send(self, message):
        self.file.write(json.dumps(message) + "\n")
        self.file.flush()

    def wait(self, kind, of=lambda message: True, timeout=WAIT):
        return until(f"the key holder's {kind!r}", lambda: next(
            (m for m in self.got if m["type"] == kind and of(m)), None), timeout)

    def bodies(self):
        """The text of each message the key holder has passed on."""
        return [m["content"].get("body") for m in self.got if m["type"] == "message"]
