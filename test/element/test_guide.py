"""Every name that the guide gives for Element is on the screen: the walk
through steps 3 and 4 of `new` with "They don't match", after which nothing
is trusted, then the room's "Roles & Permissions" and the place where Element
shows the homeserver's address."""

import json

import guide as guide_file
from keyholder import KeyHolder
from lib import Failed, main
from walk import compare, first_sign_in, open_settings, start_chat


def test(world):
    guide = guide_file.read()
    password = world.register("owner")
    owner = world.window("owner")
    first_sign_in(owner, "owner", password)
    agent = KeyHolder(world, "helper")
    start_chat(owner, guide, agent)
    agent.invitation(owner.user)
    compare(owner, guide, agent, owner.user, answer="no")

    trusted = json.loads(agent.command("whoami"))
    if trusted.get("owner") or trusted.get("identity"):
        raise Failed(f"something is trusted although the emoji differed: {trusted}")

    # The room's settings.
    owner.page.reload()
    owner.page.locator(".mx_RoomHeader").first.get_by_text("helper").first.click()
    owner.press("Settings", owner.page.locator(".mx_RightPanel"))
    owner.press(guide.roles, owner.dialog())
    owner.see("Permissions")
    owner.press("Close dialog", owner.dialog())

    # Where set-up's first question is answered from. The guide says
    # "Settings", which the menu calls "All settings".
    open_settings(owner, guide.help_about, guide.settings)
    owner.see(world.homeserver)


if __name__ == "__main__":
    main("guide", test)
