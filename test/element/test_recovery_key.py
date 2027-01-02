"""A recovery key made in one session, and used in a new session when the
first is gone: the new one is verified and reads what was written before."""

import json

from lib import Failed, main, until
from walk import RECOVERY_KEY, first_sign_in, open_room

OLD = "a message written before the first session was lost"


def test(world):
    password = world.register("owner")
    first = world.window("first")
    first.sign_in("owner", password)
    first.see("Back up your chats")
    room = first.client(
        "const r = await c.createRoom({name: 'kept', initial_state: [{type: "
        "'m.room.encryption', state_key: '', content: {algorithm: "
        "'m.megolm.v1.aes-sha2'}}]}); return r.room_id")
    # Not before the client knows that the room is encrypted.
    until("Element to know that the room is encrypted", lambda: first.client(
        f"return !!await c.getCrypto().isEncryptionEnabledInRoom('{room}')"))
    first.client(f"await c.sendTextMessage('{room}', {json.dumps(OLD)})")

    first.press("Create recovery key")
    first.see("Save your recovery key")
    key = first.see(RECOVERY_KEY).group(0)
    first.press("Continue")
    first.see("Enter your recovery key to confirm")
    first.page.get_by_label("Enter recovery key").or_(
        first.page.locator("input[type=password]")).last.fill(key)
    first.press("Finish set up")
    first.see("Your backup is now fully set up")
    first.press("Done")
    # The message's key must be in the backup before the session is gone.
    until("the backup to hold the message's key",
          lambda: first.api("GET", "/room_keys/version").get("count", 0) >= 1)
    identity = first.identity()[0]
    first.context.close()

    new = world.window("new")
    new.sign_in("owner", password)
    new.see("Confirm your digital identity")
    new.press("Use recovery key")
    new.see("Enter your recovery key")
    new.page.locator("input").last.fill(key)
    new.press("Continue")
    new.see("Device verified")
    new.press("Done")
    now, signed = new.identity()
    if now != identity:
        raise Failed("the identity changed, so the key did not recover it")
    if not signed.get(new.device()):
        raise Failed("the new session is not verified")
    open_room(new, room)
    new.see(OLD)


if __name__ == "__main__":
    main("recovery_key", test)
