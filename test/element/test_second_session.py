"""A second session confirmed from the first by comparing emoji: the guide
asks that every session be verified, since the agent refuses messages from
one that is not."""

from lib import Failed, main
from walk import emoji, first_sign_in


def test(world):
    password = world.register("owner")
    first = world.window("first")
    first_sign_in(first, "owner", password)
    second = world.window("second")
    second.sign_in("owner", password)
    second.see("Confirm your digital identity")
    second.press("Use another device")
    first.see("Verification requested")
    first.press("Start Verification")
    second.press("Start")
    second.see("Compare emojis")
    first.see("Compare emojis")
    if emoji(first) != emoji(second) or len(emoji(first)) != 7:
        raise Failed("the two sessions do not show the same seven emoji")
    first.press("They match")
    second.press("They match")
    for session in (first, second):
        session.see("Device verified")
        session.press("Got it")
    identity, signed = first.identity()
    if not signed.get(second.device()):
        raise Failed("the second session's device is not signed by the identity")


if __name__ == "__main__":
    main("second_session", test)
