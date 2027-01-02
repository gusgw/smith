"""An agent that answers: OpenCode as a box runs it, but outside one, the
stand-in model, and the bridge."""

import json
import os
import secrets
import subprocess
from pathlib import Path

from lib import Failed, say, until


def _binary(name):
    folder = os.environ.get("ELEMENT_TEST_BIN")
    if not folder:
        raise Failed("run this test with test/element/run.sh, which builds what it needs")
    return str(Path(folder) / name)


def _start(world, command, log, env=None, **options):
    world.logs.append(log)
    with open(log, "ab") as out:
        options.setdefault("stdout", out)
        process = subprocess.Popen(command, env=env, stderr=out, text=True, **options)

    def stop():
        process.terminate()
        try:
            process.wait(timeout=20)
        except subprocess.TimeoutExpired:
            say("a program that did not end when asked is killed:", log.name)
            process.kill()
            process.wait()

    world.cleanups.append(stop)
    return process


def start_agent(world, keyholder, work, replies):
    """Start the model, OpenCode in the folder work, and the bridge."""
    root = world.dir / "agent"
    folders = {n: root / n for n in ("home", "config", "data", "state", "cache", "bridge")}
    for folder in folders.values():
        folder.mkdir(parents=True, exist_ok=True)

    script = root / "script.json"
    script.write_text(json.dumps({"replies": replies}))
    model = _start(world, [_binary("standin"), "-model", "test-model", "-script", str(script)],
                   root / "model.log", stdin=subprocess.DEVNULL, stdout=subprocess.PIPE)
    url = model.stdout.readline().strip()

    box = json.loads(subprocess.run(
        [_binary("boxside"), "-model-url", url], check=True, capture_output=True).stdout)
    conf = folders["config"] / "opencode"
    conf.mkdir(exist_ok=True)
    (conf / "opencode.jsonc").write_text(json.dumps(box["settings"]))
    password = secrets.token_hex(16)
    # Nothing of the caller's own environment but where programs are.
    env = {
        "PATH": os.environ["PATH"], "HOME": str(folders["home"]),
        "XDG_CONFIG_HOME": str(folders["config"]), "XDG_DATA_HOME": str(folders["data"]),
        "XDG_STATE_HOME": str(folders["state"]), "XDG_CACHE_HOME": str(folders["cache"]),
        "OPENCODE_CONFIG_DIR": str(conf), "OPENCODE_PASSWORD": password,
        **dict(pair.split("=", 1) for pair in box["env"]),
    }
    # Its standard input stays open: OpenCode ends when it closes.
    opencode = _start(
        world, [os.environ["OPENCODE_BIN"], "serve", "--stdio", "--hostname", "127.0.0.1",
                "--port", "0"],
        root / "opencode.log", env=env, cwd=work, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    address = json.loads(opencode.stdout.readline())["url"]

    password_file = root / "password"
    password_file.write_text(password)
    password_file.chmod(0o600)
    bridge_log = root / "bridge.log"
    _start(world, [_binary("bridge")], bridge_log, stdin=subprocess.DEVNULL, env={
        **os.environ,
        "BRIDGE_AGENT": "helper",
        "BRIDGE_STATE_DIR": str(folders["bridge"]),
        "BRIDGE_KEYHOLDER_SOCKET": str(keyholder.socket),
        "BRIDGE_OPENCODE_URL": address,
        "BRIDGE_OPENCODE_PASSWORD_FILE": str(password_file),
        "BRIDGE_DIRECTORY": str(work),
    })
    until("the bridge to give the agent its reply tool",
          lambda: "the reply tool is available" in bridge_log.read_text())
