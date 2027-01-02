# Tests in a real Element

The guide tells the owner which buttons to press in Element. These tests press
them: a script drives Element Web in a headless browser against a homeserver
that lives only for the test, with the agent's real key holder. When Element
changes its words, a test fails and says which.

## Running them

    test/element/run.sh              every test
    test/element/run.sh emoji poll   only those named

They need Go, Rust, `uv`, `git` and `curl`. The first run downloads the pinned
Element Web release, Playwright, its headless browser and the homeserver into
cache folders under `~/.cache`; nothing is installed on the machine. A test
takes half a minute to a few minutes, by the load on the machine, and the
browser takes much memory.

`KEYHOLDER_BIN` and `OPENCODE_BIN` name programs to use instead of the ones
that `run.sh` builds or fetches. `ELEMENT_TEST_WAIT` is the longest wait in
seconds for anything to appear, 90 by default. No test waits a fixed time.

## What each one shows

| Test             | What it does in Element                              |
|------------------|------------------------------------------------------|
| `sign_in`        | Signs in twice, and reads what Element asks.         |
| `second_session` | Confirms a second session from the first.            |
| `recovery_key`   | Makes a recovery key, and uses it in a new session.  |
| `emoji`          | Starts the agent's chat and compares emoji with it.  |
| `new_identity`   | Resets the identity, reads the room, compares again. |
| `remove_session` | Removes one session from another.                    |
| `poll`           | Allows an agent's command with its poll.             |
| `guide`          | Presses "They don't match", and finds the rest.      |

The names of the buttons for the agent's chat, the comparison of emoji, the
room's settings and the poll are read from `docs/GUIDE.md` by `guide.py`. If
the guide comes to name more or fewer things in those passages, the tests fail
until `guide.py` and `walk.py` follow it. The other names are written in the
tests.

In `poll`, the key holder, the bridge and OpenCode are the real ones and the
model is the stand-in. No test can start a box, so OpenCode runs outside one.

Element 1.12.38 often loses the agent's answer when the same agent is
compared with a second time, and then says for ever that it is waiting.
`new_identity` starts that comparison again when it sees this, and prints
`ELEMENT LOST THE AGENT'S ANSWER`. When moving to a newer Element, see whether
the line still appears; if it does not, take the repeat out of `walk.py`.

## When a test fails

The words on each window and the end of each program's log are printed, and a
picture of each window is left in `.test/element-failures/`.

## Moving to a newer Element

1. In `element.pin`, change `VERSION` and `URL` to the new release on
   <https://github.com/element-hq/element-web/releases>, and set `SHA256` to
   the checksum of that file, which `sha256sum` prints.
2. Run `test/element/run.sh`.
3. Where a button has a new name, change the guide if it names it, and the
   test if it does not. Then run the tests again.

Playwright and its browser are pinned in `requirements.txt`. Move them only
if the new Element does not work in the old browser.
