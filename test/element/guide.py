"""The names that docs/GUIDE.md gives for what is on Element's screen, read
from the guide itself, so that the tests press what the guide says and fail
when Element no longer shows it."""

import re
from types import SimpleNamespace

from lib import ROOT, Failed


def _text():
    return (ROOT / "docs" / "GUIDE.md").read_text()


def _flat(words):
    return " ".join(words.split())


def _between(text, start, end):
    a = text.find(start)
    b = text.find(end, a + len(start))
    if a < 0 or b < 0:
        raise Failed(f"the guide no longer has the passage from {start!r} to {end!r}; "
                     "test/element/guide.py must follow it")
    return text[a:b]


def _bold(passage, count, where):
    """The names in bold there, leaving out the steps' own headings."""
    names = [_flat(n) for n in re.findall(r"\*\*(.+?)\*\*", passage, re.S)
             if not n.startswith("`")]
    if len(names) != count:
        raise Failed(f"the guide's {where} names {len(names)} things in bold, {names}, "
                     f"and the tests follow {count}; test/element/guide.py and "
                     "walk.py must follow the guide")
    return names


def read():
    text = _text()
    g = SimpleNamespace()
    # Section 3, step 5, the third step of `new`: starting the direct chat.
    g.plus, g.start_chat, g.start_new_chat, g.go, g.go_on = _bold(
        _between(text, "**`3. Granting", "**`4. Comparing"), 5, "third step of new")
    # Its fourth step: comparing emoji.
    (g.people, g.verify_user, g.start_verification, g.by_emoji,
     g.they_match, g.they_differ) = _bold(
        _between(text, "**`4. Comparing", "**`5. Starting"), 6, "fourth step of new")
    # Lowering the agent's power in the room.
    (g.roles,) = _bold(
        _between(text, "In a direct chat, Element gives the agent", "## 4."),
        1, "paragraph on the agent's power")
    # Where Element shows the homeserver's address: a cell of a table, which
    # is wrapped over several rows.
    cells = _flat(" ".join(
        line.split("|")[2] for line in _between(text, "## 2.", "## 3.").splitlines()
        if line.strip().startswith("|")))
    found = re.search(r"Element shows it under ([^.]+)\.", cells)
    if not found:
        raise Failed("the guide no longer says where Element shows the homeserver's address")
    g.settings, g.help_about = (part.strip() for part in found.group(1).split(",", 1))
    # The choices of the poll under a request.
    poll = _between(_flat(text), "comes a poll of the same answers:", "or the question's")
    g.poll = re.findall(r'"([^"]+)"', poll)
    if len(g.poll) != 3:
        raise Failed(f"the guide gives the poll's answers as {g.poll}, and the tests follow three")
    return g
