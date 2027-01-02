"""Signing in, and what Element then asks: a new account is asked to keep a
recovery key; a second session is asked to confirm who it is, and the first
is asked whether it was the owner."""

from lib import Failed, main


def test(world):
    password = world.register("owner")
    first = world.window("first")
    first.sign_in("owner", password)
    first.see("Back up your chats")
    first.see("you will need your recovery key")
    first.offers("Not now", "Create recovery key")
    identity, signed = first.identity()
    if identity is None or not signed.get(first.device()):
        raise Failed("the first session was not verified by being the first")
    first.press("Not now")

    second = world.window("second")
    second.sign_in("owner", password)
    second.see("Confirm your digital identity")
    second.offers("Use another device", "Can't confirm?", "Sign out")
    # With no recovery key made, that button is there and cannot be pressed;
    # Element names it then by the reason.
    second.see("Use recovery key")
    reason = "This option is not available because you have not set up a recovery key"
    second.offers(reason)
    if second.button(reason).is_enabled():
        raise Failed("'Use recovery key' can be pressed although no key was made")
    first.see("New login. Was this you?")
    first.offers("Yes, it was me", "No")
    if second.identity()[1].get(second.device()):
        raise Failed("the second session is verified before it was confirmed")


if __name__ == "__main__":
    main("sign_in", test)
