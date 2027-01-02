"""A permission request answered with its poll in Element. The key holder,
the bridge and OpenCode are the real ones, with the stand-in model; OpenCode
runs outside a box, since a test cannot start one, and pushes to a
repository of the test's own."""

import json
import os
import re
import secrets
import subprocess

import guide as guide_file
from agent import start_agent
from keyholder import KeyHolder
from lib import Failed, main, until
from walk import compare, first_sign_in, open_room, send, start_chat

COMMAND = "git push --force origin main"


def git(*arguments, cwd):
    return subprocess.run(
        ["git", "-c", "user.name=test", "-c", "user.email=test@example.org", *arguments],
        cwd=cwd, check=True, capture_output=True, text=True,
        env={**os.environ, "GIT_CONFIG_GLOBAL": "/dev/null"}).stdout.strip()


def repository(world):
    """A working folder with one commit not yet pushed to its remote."""
    remote = world.dir / "remote.git"
    work = world.dir / "work"
    work.mkdir()
    git("init", "--bare", "-b", "main", str(remote), cwd=world.dir)
    git("init", "-b", "main", cwd=work)
    (work / "file").write_text(secrets.token_hex(8))
    git("add", "file", cwd=work)
    git("commit", "-m", "a commit", cwd=work)
    git("remote", "add", "origin", str(remote), cwd=work)
    return work, remote


def test(world):
    guide = guide_file.read()
    password = world.register("owner")
    owner = world.window("owner")
    first_sign_in(owner, "owner", password)
    agent = KeyHolder(world, "helper")
    start_chat(owner, guide, agent)
    agent.invitation(owner.user)
    compare(owner, guide, agent, owner.user)

    work, remote = repository(world)
    agent.serve()
    start_agent(world, agent, work, replies=[
        {"tool_calls": [{"name": "shell", "arguments": {
            "command": COMMAND, "description": "push"}}]},
        {"tool_calls": [{"name": "matrix_reply", "arguments": {
            "text": "Pushed, or tried to."}}]},
        {"text": "Done."},
    ])
    open_room(owner, agent.room())
    send(owner, "please force-push")
    code = owner.see(re.compile(r"Permission needed \(code ([A-Z]{2})\)")).group(1)
    owner.see(COMMAND)
    poll = owner.page.locator(".mx_MPollBody").last
    for answer in guide.poll:
        until(f"the poll to offer {answer!r}", lambda: answer in poll.inner_text())
    if git("ls-remote", str(remote), cwd=work):
        raise Failed("the command ran before it was allowed")

    poll.get_by_text(guide.poll[0], exact=True).click()
    # The request's own message is changed to say how it ended.
    owner.see(re.compile(rf"Permission {code}: [^/]*allowed once\."))
    owner.see("Pushed, or tried to.")
    if git("ls-remote", str(remote), "main", cwd=work).split()[:1] != [
            git("rev-parse", "HEAD", cwd=work)]:
        raise Failed("the allowed command did not run")
    # Ended, so that it takes no more votes.
    until("the poll to be ended", lambda: "Final result" in poll.inner_text())


if __name__ == "__main__":
    main("poll", test)
