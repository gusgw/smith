"""What the tests in this folder share: a disposable homeserver, Element Web
served on 127.0.0.1, a headless browser, and waiting for what is on the
screen. No test waits for a fixed time."""

import contextlib
import functools
import http.server
import json
import os
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import urllib.request
from pathlib import Path

from playwright.sync_api import Error as PlaywrightError
from playwright.sync_api import sync_playwright

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent
FAILURES = ROOT / ".test" / "element-failures"

# The longest wait for anything to appear, in seconds: generous, since a slow
# machine takes long and a wait ends as soon as the thing is there.
WAIT = float(os.environ.get("ELEMENT_TEST_WAIT", "90"))


def say(*words):
    print(time.strftime("%H:%M:%S"), *words, flush=True)


class Failed(Exception):
    """A test did not see what it had to see."""


def until(what, check, timeout=WAIT, every=0.2):
    """Ask check until it answers something true, and give that answer. What
    it raises while the screen changes under it is taken as not yet."""
    end = time.monotonic() + timeout
    problem = ""
    while True:
        try:
            got = check()
            if got:
                return got
        except (PlaywrightError, OSError) as e:
            problem = f" ({str(e).splitlines()[0]})"
        if time.monotonic() >= end:
            raise Failed(f"waited {timeout:.0f} s for {what}{problem}")
        time.sleep(every)


def run(*command, env=None):
    """Run a command that must succeed, and give what it printed."""
    done = subprocess.run(
        [str(c) for c in command], capture_output=True, text=True,
        env={**os.environ, **(env or {})}, cwd=ROOT, timeout=900,
    )
    if done.returncode != 0:
        raise Failed(f"{command[0]} failed: {done.stderr.strip()[-2000:]}")
    return done.stdout


class _Web(http.server.SimpleHTTPRequestHandler):
    """Element's files, with a config.json that names the test homeserver."""

    config = b"{}"

    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path.split("?")[0] == "/config.json":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(self.config)))
            self.end_headers()
            self.wfile.write(self.config)
            return
        super().do_GET()


class World:
    """One test's homeserver, Element and browser."""

    def __init__(self, name):
        self.name = name
        self.sessions = []
        self.cleanups = []
        # The logs of the programs a test starts, shown if it fails.
        self.logs = []

    def __enter__(self):
        try:
            self._start()
        except BaseException:
            self._stop()
            raise
        return self

    def __exit__(self, kind, error, trace):
        try:
            if error is not None:
                self._report()
        finally:
            self._stop()
        return False

    def _start(self):
        # A short folder, since a socket's path has at most 108 characters.
        self.dir = Path(tempfile.mkdtemp(prefix="el-"))
        self.cleanups.append(lambda: shutil.rmtree(self.dir, ignore_errors=True))
        out = run(ROOT / "test/homeserver/start.sh")
        env = dict(re.findall(r"export (\w+)=(\S+)", out))
        self.homeserver = env["TEST_HOMESERVER_URL"]
        self.homeserver_env = env
        self.cleanups.append(
            lambda: run(ROOT / "test/homeserver/stop.sh", env["TEST_HOMESERVER_DIR"]))

        app = run(HERE / "fetch-element.sh").strip()
        handler = type("Web", (_Web,), {"config": json.dumps({
            "default_server_config": {"m.homeserver": {
                "base_url": self.homeserver, "server_name": "localhost"}},
            "brand": "Element",
            "disable_guests": True,
        }).encode()})
        server = http.server.ThreadingHTTPServer(
            ("127.0.0.1", 0), functools.partial(handler, directory=app))
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.cleanups.append(server.shutdown)
        self.app = f"http://127.0.0.1:{server.server_address[1]}/"

        self.playwright = sync_playwright().start()
        self.cleanups.append(self.playwright.stop)
        self.browser = self.playwright.chromium.launch()
        self.cleanups.append(self.browser.close)

    def _stop(self):
        while self.cleanups:
            try:
                self.cleanups.pop()()
            except Exception as e:  # the others must still be stopped
                say("while stopping:", e)

    def _report(self):
        """A picture of each window, and the words on it."""
        folder = FAILURES / self.name
        shutil.rmtree(folder, ignore_errors=True)
        folder.mkdir(parents=True, exist_ok=True)
        for s in self.sessions:
            if s.page.is_closed():
                continue
            try:
                picture = folder / f"{s.label}.png"
                s.page.screenshot(path=str(picture))
                say(f"the screen of {s.label}: {picture}")
                say(f"its words: {s.words()[-1500:]}")
            except PlaywrightError as e:
                say(f"no picture of {s.label}: {e}")
        for log in self.logs:
            if log.is_file():
                say(f"the end of {log.name}: {log.read_text(errors='replace')[-2000:]}")

    def register(self, user):
        """Make an account, and give its password."""
        password = "pw-" + secrets.token_hex(8)
        run(ROOT / "test/homeserver/register.sh", user, password,
            env=self.homeserver_env)
        return password

    def window(self, label):
        """A new browser window with nothing kept, as another device."""
        context = self.browser.new_context(
            viewport={"width": 1280, "height": 900}, accept_downloads=True)
        context.set_default_timeout(WAIT * 1000)
        session = Session(self, label, context)
        self.sessions.append(session)
        return session


class Session:
    """One browser window: one Element session once it has signed in."""

    def __init__(self, world, label, context):
        self.world = world
        self.label = label
        self.context = context
        self.page = context.new_page()

    # What is on the screen.

    def words(self):
        text = self.page.evaluate("document.body.innerText")
        return re.sub(r"\s*\n+\s*", " / ", text)

    def see(self, text, timeout=WAIT):
        """Wait until the words are on the screen."""
        pattern = text if isinstance(text, re.Pattern) else None

        def there():
            words = self.words()
            return pattern.search(words) if pattern else text in words

        return until(f"{self.label} to show {getattr(text, 'pattern', text)!r}",
                     there, timeout)

    def gone(self, text, timeout=WAIT):
        until(f"{self.label} to stop showing {text!r}",
              lambda: text not in self.words(), timeout)

    def button(self, name, within=None):
        """The button of that name that can be seen, as a role or a role of a
        menu's or a list's entry, which Element uses too."""
        root = within if within is not None else self.page
        exact = not isinstance(name, re.Pattern)
        found = root.get_by_role("button", name=name, exact=exact)
        for role in ("menuitem", "tab", "link"):
            found = found.or_(root.get_by_role(role, name=name, exact=exact))
        return found.filter(visible=True).last

    def has(self, name, within=None):
        return self.button(name, within).count() > 0

    def press(self, name, within=None, timeout=WAIT):
        what = getattr(name, "pattern", name)
        until(f"a button {what!r} in {self.label}",
              lambda: self.has(name, within), timeout)
        self.button(name, within).click()

    def offers(self, *names, within=None):
        """Wait until every one of these buttons is there."""
        for name in names:
            until(f"{self.label} to offer a button {name!r}",
                  lambda: self.has(name, within))

    def dialog(self):
        return self.page.get_by_role("dialog").last

    def client(self, script):
        """Ask Element's own client; for what is not under test."""
        return self.page.evaluate(
            "async () => { const c = window.mxMatrixClientPeg.get(); " + script + " }")

    # Signing in, and what the homeserver knows.

    def sign_in(self, user, password):
        self.user = f"@{user}:localhost"
        self.password = password
        self.page.goto(self.world.app + "#/login")
        self.page.get_by_label("Username").first.fill(user)
        self.page.get_by_label("Password").first.fill(password)
        self.page.locator(".mx_Login_submit").click()
        # The client knows its token once Element has taken the log-in.
        self.token = until(
            f"{self.label} to be signed in",
            lambda: self.page.evaluate(
                "window.mxMatrixClientPeg?.get()?.getAccessToken() ?? null"))

    def api(self, method, path, body=None):
        request = urllib.request.Request(
            self.world.homeserver + "/_matrix/client/v3" + path, method=method,
            data=None if body is None else json.dumps(body).encode(),
            headers={"Authorization": "Bearer " + self.token,
                     "Content-Type": "application/json"})
        with urllib.request.urlopen(request, timeout=30) as answer:
            return json.load(answer)

    def identity(self):
        """The account's identity on the homeserver, its public key or None,
        and for each device whether that identity has signed it."""
        k = self.api("POST", "/keys/query", {"device_keys": {self.user: []}})
        devices = k.get("device_keys", {}).get(self.user, {})
        master = k.get("master_keys", {}).get(self.user)
        if not master:
            return None, {d: False for d in devices}
        signer = next(iter(k["self_signing_keys"][self.user]["keys"].values()))
        signed = {
            d: "ed25519:" + signer in v.get("signatures", {}).get(self.user, {})
            for d, v in devices.items()
        }
        return next(iter(master["keys"].values())), signed

    def device(self):
        return self.page.evaluate("window.mxMatrixClientPeg.get().getDeviceId()")

    def password_if_asked(self):
        """Fill in the account's password if a dialog asks for it."""
        field = self.page.get_by_role("dialog").locator("input[type=password]")
        if field.count():
            field.last.fill(self.password)
            field.last.press("Enter")
            return True
        return False


def main(name, test):
    """Run one test alone: python3 test_x.py."""
    say(f"{name}: begins")
    # Asked to end, as by a time limit: stop the homeserver and the rest first.
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    try:
        with World(name) as world:
            test(world)
    except Exception as e:
        traceback.print_exc()
        say(f"{name}: FAILED: {e}")
        sys.exit(1)
    say(f"{name}: passed")
