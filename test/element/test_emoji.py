"""Making an agent's direct chat and comparing emoji with its key holder,
with the steps exactly as section 3 of the guide gives them; then the agent's
key holder passes the owner's message on."""

import guide as guide_file
from keyholder import Bridge, KeyHolder
from lib import main
from walk import compare, first_sign_in, send, start_chat


def test(world):
    guide = guide_file.read()
    password = world.register("owner")
    owner = world.window("owner")
    first_sign_in(owner, "owner", password)
    agent = KeyHolder(world, "helper")
    start_chat(owner, guide, agent)
    agent.invitation(owner.user)
    compare(owner, guide, agent, owner.user)

    agent.serve()
    bridge = Bridge(agent)
    send(owner, "are you there?")
    bridge.wait("message", lambda m: m["content"].get("body") == "are you there?")


if __name__ == "__main__":
    main("emoji", test)
