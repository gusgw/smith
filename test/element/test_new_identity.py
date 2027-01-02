"""A new identity of the owner's: what the agent's room then shows in
Element, that the agent holds the owner's messages meanwhile, and that
comparing emoji again releases them."""

import guide as guide_file
from keyholder import Bridge, KeyHolder
from lib import Failed, main, until
from walk import compare, first_sign_in, open_room, open_settings, send, start_chat


def test(world):
    guide = guide_file.read()
    password = world.register("owner")
    owner = world.window("owner")
    first_sign_in(owner, "owner", password)
    agent = KeyHolder(world, "helper")
    start_chat(owner, guide, agent)
    agent.invitation(owner.user)
    compare(owner, guide, agent, owner.user)

    serving = agent.serve()
    bridge = Bridge(agent)
    send(owner, "before the new identity")
    bridge.wait("message")

    old = owner.identity()[0]
    open_settings(owner, "Encryption")
    owner.press("Reset digital identity")
    owner.see("reset your digital identity")
    owner.press("Continue")
    until("Element to ask for the password", owner.password_if_asked)
    owner.see("Export keys")
    owner.press("Close dialog")
    if owner.identity()[0] == old:
        raise Failed("the identity is still the old one")

    # What the agent's room then shows.
    open_room(owner, agent.room())
    owner.see("helper's (@helper:localhost) digital identity was reset")
    owner.offers("Withdraw verification")
    send(owner, "after the new identity")
    until("the key holder to hold the message",
          lambda: "the owner's identity is not verified" in agent.log.read_text())
    if "after the new identity" in bridge.bodies():
        raise Failed("the agent took a message from an identity it has not confirmed")

    # Compare emoji again, as in step 4. A member's panel that was open says
    # "Verified" until Element is loaded afresh, so it is loaded afresh.
    serving.terminate()
    serving.wait(timeout=30)
    owner.page.reload()
    # Element often loses the agent's answer here; see walk.py.
    compare(owner, guide, agent, owner.user, again=True)
    agent.serve()
    bridge = Bridge(agent)
    bridge.wait("message", lambda m: m["content"].get("body") == "after the new identity")
    owner.gone("digital identity was reset")


if __name__ == "__main__":
    main("new_identity", test)
