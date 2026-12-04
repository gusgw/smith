#!/usr/bin/env python3
"""Proves voice messages against a real speech-to-text server, on a fresh
Debian or Ubuntu machine made by test/packages/vm.sh:

    test/install/voice.py DISTRO PACKAGE --owner OWNER --standin STANDIN

In the machine it builds whisper.cpp's server at a fixed release, with its
smallest English model, and starts it on the machine's own loopback,
answering at the OpenAI-compatible address. It installs the package, names
that server under [speech] in the configuration, and makes an agent as
test/install/round-trip.py does. The scripted owner then sends a voice
message as Element does, in Ogg Opus: a recording that comes with
whisper.cpp, of a well-known sentence. The owner must be shown what was
heard, and the agent must get the words, marked as a machine's hearing.

It is not part of the usual tests: it downloads and builds for some minutes.
The machine is destroyed afterwards unless KEEP=1.
"""
import argparse
import base64
import importlib.util
import json
import os
import re
import secrets
import subprocess
import sys
import tempfile
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("roundtrip", HERE / "round-trip.py")
rt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rt)
check, log = rt.check, rt.log

# The speech-to-text server: its source, the release built, and its port.
SOURCE = "https://github.com/ggml-org/whisper.cpp"
RELEASE = "v1.7.4"
PORT = 8090
# What the recording says, as any transcript of it should hold.
SPOKEN = "ask not what your country can do for you"


def words(text):
    return re.sub(r"[^a-z ]", "", text.lower())


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("distro", choices=["debian", "ubuntu"])
    ap.add_argument("package")
    ap.add_argument("--owner", required=True)
    ap.add_argument("--standin", required=True)
    a = ap.parse_args()
    pkg = Path(a.package).resolve()
    base, program = pkg.name, pkg.name.split("_")[0]
    work = Path(tempfile.mkdtemp(prefix="voice-test-"))
    m = rt.Machine(a.distro)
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
        if not check(f"a fresh {a.distro} machine starts", p.returncode == 0, p.stdout + p.stderr):
            return 1
        m.sh("cloud-init status --wait >/dev/null 2>&1; true")

        # The speech-to-text server, built in the machine.
        ok, out = m.sh("sudo apt-get update -q && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q "
                       "git cmake g++ make ffmpeg curl")
        check("the tools to build the server are installed", ok, out)
        ok, out = m.sh(f"git clone -q --depth 1 --branch {RELEASE} {SOURCE} whisper && cd whisper && "
                       "cmake -B build -DCMAKE_BUILD_TYPE=Release >/dev/null && "
                       "cmake --build build -j2 --target whisper-server 2>&1 | tail -2 && "
                       "sh models/download-ggml-model.sh tiny.en >/dev/null 2>&1 && ls -l models/ggml-tiny.en.bin && "
                       "ffmpeg -loglevel error -y -i samples/jfk.wav -c:a libopus -b:a 24k voice.ogg && ls -l voice.ogg",
                       timeout=3600)
        if not check(f"whisper.cpp's server {RELEASE} is built, with its model and a recording", ok, out):
            return 1
        m.sh(f"cd whisper && setsid -f build/bin/whisper-server -m models/ggml-tiny.en.bin --host 127.0.0.1 --port {PORT} "
             "--inference-path /v1/audio/transcriptions --convert > server.log 2>&1 < /dev/null")
        ok, out = m.sh(f"for i in $(seq 1 30); do curl -s -F file=@whisper/voice.ogg -F model=whisper-1 -F response_format=json "
                       f"http://127.0.0.1:{PORT}/v1/audio/transcriptions && break; sleep 2; done")
        check("the server transcribes the recording when asked directly", SPOKEN in words(out), out)

        # The package, with the server named for speech.
        p = m.run("copy", str(pkg), str(secret))
        check("the package is copied in", p.returncode == 0, p.stderr)
        ok, out = m.sh(f"sudo DEBIAN_FRONTEND=noninteractive apt-get install -y ./{base}")
        check("the package installs", ok, out)
        hs_port = hs.rsplit(":", 1)[1]
        ok, out = m.sh(f"sudo {program} setup --homeserver http://{rt.HOST}:{hs_port} --owner @owner:localhost "
                       f"--endpoint http://{rt.HOST}:{mport}/v1 && sudo usermod -aG {program} tester && "
                       f"printf '\\n[speech]\\nendpoint = \"http://127.0.0.1:{PORT}/v1\"\\nmodel = \"whisper-1\"\\n' | "
                       f"sudo tee -a /etc/{program}/{program}.toml >/dev/null && sudo {program} setup --keep && "
                       f"grep -A2 speech /etc/{program}/{program}.toml")
        check("set-up accepts the speech setting and keeps it", ok and f"127.0.0.1:{PORT}/v1" in out, out)
        room, out, status = rt.make_agent(m, owner, f"mkdir -p ~/work && {program} new {rt.AGENT} --folder ~/work "
                                          f"--account {rt.AGENT_ID} --model standin --registration-secret ~/registration-secret",
                                          counted=False)
        if not check("the agent is made and ready", status == 0 and room, out):
            return 1
        owner.cmd(cmd="send", room=room, text="hello")
        ans = owner.cmd(cmd="wait_message", room=room, **{"from": rt.AGENT_ID}, timeout=300)
        if not check("the agent answers", rt.ANSWER in ans.get("body", ""), ans):
            return 1

        # The voice message, as Element sends one.
        ok, out = m.sh("echo BEGIN; base64 -w0 whisper/voice.ogg; echo; echo END")
        recording = work / "voice.ogg"
        recording.write_bytes(base64.b64decode(re.search(r"BEGIN\n(.*)\nEND", out, re.S).group(1)))
        while not owner.cmd(cmd="wait_message", room=room, **{"from": rt.AGENT_ID}, timeout=3).get("timeout"):
            pass
        sent = owner.cmd(cmd="send_file", room=room, name="Voice message.ogg", mime="audio/ogg", path=str(recording))
        check("the owner sends a voice message", sent.get("event"), sent)
        heard = owner.cmd(cmd="wait_message", room=room, **{"from": rt.AGENT_ID}, timeout=300)
        check("the owner is shown what was heard", heard.get("body", "").startswith("Heard:") and SPOKEN in words(heard.get("body", "")),
              heard)
        ans = owner.cmd(cmd="wait_message", room=room, **{"from": rt.AGENT_ID}, timeout=300)
        check("the agent answers the voice message", rt.ANSWER in ans.get("body", ""), ans)
        with urllib.request.urlopen(f"http://127.0.0.1:{mport}/_standin/requests", timeout=30) as r:
            seen = r.read().decode()
        check("the agent got the words, marked as a machine's hearing, with the recording's path",
              "[The owner sent a voice message. A machine wrote down the words below" in seen and SPOKEN in words(seen)
              and re.search(rf"/run/{program}/inbox/[0-9a-f]{{8}}-Voice_message\.ogg", seen), rt.tool_results(seen) or seen[-600:])
        _, out = m.sh(f"sudo journalctl -b --no-pager -o cat -u {program}-bridge@{rt.AGENT}.service | grep -i 'transcri' | tail -3")
        log("the bridge:", out.strip())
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
        print(f"{a.distro}: {passed} passed, {len(rt.results) - passed} failed", flush=True)


if __name__ == "__main__":
    sys.exit(main())
