"""What a person does in Element, in the steps the tests share."""

import re

from lib import Failed, say, until

# The guide's **+** is a button that shows only a picture; this is the name
# Element gives it for those who cannot see it.
PICTURE_NAMES = {"+": "New"}

RECOVERY_KEY = re.compile(r"E[a-zA-Z0-9]{3}(?: [a-zA-Z0-9]{4}){11}")


def first_sign_in(session, user, password):
    """Sign the account's first session in, and answer what Element asks a
    new account, so that nothing lies over the rest."""
    session.sign_in(user, password)
    session.see("Back up your chats")
    session.press("Not now")
    session.see("Enable desktop notifications")
    session.press("Dismiss")
    session.see("Introducing Sections")
    session.press("Ok")


def open_room(session, room):
    session.page.goto(session.world.app + "#/room/" + room)
    session.page.locator(".mx_RoomHeader").first.wait_for()


def composer(session):
    return session.page.locator(".mx_BasicMessageComposer_input").last


def send(session, text):
    box = composer(session)
    box.click()
    box.press_sequentially(text)
    box.press("Enter")


def start_chat(session, guide, agent):
    """The third step of `new`, as the guide gives it, up to the terminal's
    question: the direct chat with the agent."""
    session.press(PICTURE_NAMES.get(guide.plus, guide.plus))
    menu = session.page.get_by_role("menu").last
    name = until(f"the menu to offer {guide.start_chat!r} or {guide.start_new_chat!r}",
                 lambda: next((n for n in (guide.start_chat, guide.start_new_chat)
                               if session.has(n, menu)), None))
    session.press(name, menu)
    session.dialog().get_by_role("textbox").first.fill(agent.user)
    session.see("Suggestions")
    session.press(guide.go, session.dialog())
    session.see("Start a chat with this new contact?")
    session.press(guide.go_on, session.dialog())
    # Element invites the agent with the first message.
    session.see("Send your first message to invite")
    send(session, "hello")
    session.see("Your message was sent")


def _ask(session, guide, keyholder, owner):
    """The fourth step of `new` up to the emoji: the key holder waits, and the
    owner asks for the comparison in the room."""
    process, lines = keyholder.verify(owner)
    agent = keyholder.user[1:].split(":")[0]
    # What the terminal tells the owner names the same buttons as the guide.
    for name in (guide.people, guide.verify_user, guide.start_verification, guide.by_emoji):
        if name not in lines.waiting:
            raise Failed(f"the key holder's words do not name {name!r}: {lines.waiting}")
    open_room(session, keyholder.room())
    session.see("joined the room")
    session.page.locator(".mx_RoomHeader").first.get_by_text(agent).first.click()
    panel = session.page.locator(".mx_RightPanel")
    session.press(guide.people, panel)
    # The list of members, and the agent in it.
    panel.get_by_text(re.compile(r"^\d+ Members$")).wait_for()
    panel.get_by_text(agent, exact=True).first.click()
    session.press(guide.verify_user, panel)
    session.press(guide.start_verification, panel)
    return process, lines, panel


def _dropped(session, guide, panel, agent):
    """Whether Element has lost the agent's answer. Element 1.12.38 starts to
    listen for the decryption of a verification message only after it may
    already have been decrypted, and then never acts on it. It goes on saying
    that it waits, although the answer is in the room. This happens when it
    holds the agent's room key already, as on a second comparison."""
    try:
        until("the agent's answer", lambda: session.has(guide.by_emoji, panel),
              timeout=30)
        return False
    except Failed:
        return f"Waiting for {agent} to accept" in panel.inner_text()


def compare(session, guide, keyholder, owner, answer="yes", again=False):
    """The fourth step of `new`: both sides compare emoji. With another
    answer than yes, the owner says that they differ. With again, a
    comparison that Element has lost (see _dropped) is begun again, as the
    guide says a person may."""
    agent = keyholder.user[1:].split(":")[0]
    for attempt in range(1, 5 if again else 2):
        process, lines, panel = _ask(session, guide, keyholder, owner)
        if not again or not _dropped(session, guide, panel, agent):
            break
        say(f"ELEMENT LOST THE AGENT'S ANSWER (attempt {attempt}); trying again")
        process.terminate()
        process.wait(timeout=30)
        session.page.reload()
    session.press(guide.by_emoji, panel)
    theirs = lines.next("emoji")["emoji"]
    mine = emoji(session)
    if [e["description"] for e in theirs] != [name for _, name in mine]:
        raise Failed(f"Element shows {mine}, and the agent {theirs}")
    if len(mine) != 7:
        raise Failed(f"{len(mine)} emoji were shown, not seven")
    say("the same seven emoji:", ", ".join(name for _, name in mine))
    # Both buttons must be there, whichever is then pressed.
    for name in (guide.they_match, guide.they_differ):
        session.offers(name, within=panel)
    if answer == "yes":
        process.stdin.write("yes\n")
        process.stdin.flush()
        session.press(guide.they_match, panel)
        lines.next("verified")
        session.see("You've successfully verified")
        session.press("Got it", panel)
        if process.wait(timeout=60) != 0:
            raise Failed("the key holder's verify ended badly")
    else:
        session.press(guide.they_differ, panel)
        process.stdin.write("no\n")
        process.stdin.flush()
        if process.wait(timeout=60) == 0:
            raise Failed("the key holder verified although the owner said they differ")


def emoji(session):
    """The emoji on the screen, each with its name, in order."""
    shown = session.page.locator(".mx_VerificationShowSas_emojiSas")
    shown.wait_for()
    lines = [line for line in shown.inner_text().splitlines() if line.strip()]
    return list(zip(lines[0::2], lines[1::2]))


def open_settings(session, tab, settings="All settings"):
    session.press("User menu")
    session.press(re.compile(re.escape(settings), re.IGNORECASE))
    session.press(tab, session.dialog())
