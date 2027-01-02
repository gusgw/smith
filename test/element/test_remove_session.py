"""Removing a session from another: the homeserver no longer has its device,
and that window is told so."""

from lib import Failed, main, until
from walk import first_sign_in, open_settings


def test(world):
    password = world.register("owner")
    first = world.window("first")
    first_sign_in(first, "owner", password)
    second = world.window("second")
    second.sign_in("owner", password)
    second.see("Confirm your digital identity")
    gone = second.device()

    open_settings(first, "Devices")
    first.see("Other devices")
    row = first.dialog().locator(".mx_FilteredDeviceList_listItem", has_text=gone)
    first.press("Show details", row)
    first.press("Remove this session", row)
    first.see("Are you sure you want to remove 1 device?")
    first.press("Remove 1 device")
    until("Element to ask for the password", first.password_if_asked)
    until("the homeserver to forget the device",
          lambda: gone not in first.identity()[1])
    if first.device() not in first.identity()[1]:
        raise Failed("the wrong session was removed")
    second.see("This device was removed")


if __name__ == "__main__":
    main("remove_session", test)
