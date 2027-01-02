# The protocol between the bridge and the key holder

*Version 1. The JSON Schema in `protocol/schema.json` defines the same
messages, and the conversations in `protocol/examples/` are replayed by the Go
tests (`internal/khproto`) and the Rust tests
(`matrix/keyholder/src/protocol.rs`). If this page, the schema and the
examples ever disagree, the tests fail.*

Each agent has one key holder, which holds its Matrix keys, and one bridge,
which connects its rooms to OpenCode. They talk over a
local socket that only that agent's bridge may open. The key holder offers
nothing that joins a room, invites anyone or changes a room's settings.

## Lines

Every message is one JSON object on one line, in UTF-8, ending with a newline.
A line is at most 1 MiB (1,048,576 bytes) without its newline; a longer line
is answered with the error `line_too_long` and the connection is closed. Every
message has a `type`.

## Opening

The bridge speaks first, with `hello` and the versions it speaks. The key
holder answers `welcome` with the version it chose, the agent's Matrix id, its
own device and the owner's Matrix id. If it speaks none of the versions it
answers `unsupported_version`, and anything other than `hello` first is
answered `hello_first`; in both cases it then closes the connection. The key
holder takes one bridge at a time: a second connection is answered `busy` and
closed. A bridge that has just lost its connection may be told `busy` until
the key holder notices the loss, so a bridge told `busy` tries again after a
moment.

## Messages

| Type        | From   | Fields              | Meaning                         |
|-------------|--------|---------------------|---------------------------------|
| hello       | bridge | versions; shared if | Opens the connection.           |
|             |        | it handles shared   |                                 |
|             |        | rooms               |                                 |
|             |        |                     |                                 |
| welcome     | key    | version, user_id,   | The handshake succeeded.        |
|             | holder | device_id, owner;   |                                 |
|             |        | shared in answer    |                                 |
|             |        |                     |                                 |
| message     | key    | room, event_id,     | A message from the owner,       |
|             | holder | sender, device,     | decrypted and checked, or with  |
|             |        | trust, ts, content; | `peer` from another of the      |
|             |        | waiting if any      | owner's agents. `content` is    |
|             |        | wait; file if it    | the event content as Matrix     |
|             |        | brings one; vote if | gives it.                       |
|             |        | it is a vote;       |                                 |
|             |        | shared, and from    |                                 |
|             |        | another agent peer  |                                 |
|             |        | and exchange, in a  |                                 |
|             |        | shared room         |                                 |
|             |        |                     |                                 |
| owner_left  | key    | room, event_id      | The owner is no longer a joined |
|             | holder |                     | member of a shared room.        |
|             |        |                     |                                 |
| ack         | bridge | event_id            | The bridge has durably handed   |
|             |        |                     | the message on.                 |
|             |        |                     |                                 |
| held        | key    | room, event_id,     | A message cannot be decrypted   |
|             | holder | reason; sender if   | yet, or its device is not       |
|             |        | not the owner       | trusted yet. Sent once.         |
|             |        |                     |                                 |
| lost        | key    | room, event_id,     | A held message has been given   |
|             | holder | reason; sender if   | up.                             |
|             |        | not the owner       |                                 |
|             |        |                     |                                 |
| refused     | key    | room, event_id,     | A message will never be         |
|             | holder | reason; sender if   | delivered, for example a replay |
|             |        | not the owner       | or an unencrypted message.      |
|             |        |                     |                                 |
| send        | bridge | request, room,      | Post a message to a granted     |
|             |        | body; html and      | room, or edit an earlier        |
|             |        | replaces if wanted; | message of the agent's.         |
|             |        | mentions and        |                                 |
|             |        | exchange in a       |                                 |
|             |        | shared room         |                                 |
|             |        |                     |                                 |
| sent        | key    | request, event_id   | The send succeeded, now or      |
|             | holder |                     | earlier under the same request  |
|             |        |                     | id.                             |
|             |        |                     |                                 |
| send_failed | key    | request, reason,    | The send did not succeed;       |
|             | holder | retry               | `retry` says whether trying     |
|             |        |                     | again under the same id may     |
|             |        |                     | succeed.                        |
|             |        |                     |                                 |
| send_file   | bridge | request, room,      | Post a file the bridge has left |
|             |        | file, name;         | in the key holder's folder for  |
|             |        | mimetype and        | files to send. Answered with    |
|             |        | caption if wanted   | `sent` or `send_failed`.        |
|             |        |                     |                                 |
| send_poll   | bridge | request, room,      | Post a poll whose choices       |
|             |        | body, question,     | answer a request. Answered with |
|             |        | answers             | `sent` or `send_failed`.        |
|             |        |                     |                                 |
| end_poll    | bridge | request, room,      | End a poll the agent posted.    |
|             |        | poll, body          | Answered with `sent` or         |
|             |        |                     | `send_failed`.                  |
|             |        |                     |                                 |
| get_status  | bridge | request             | Ask for the key holder's state. |
|             |        |                     |                                 |
| status      | key    | request, synced,    | The key holder's state.         |
|             | holder | rooms, held         |                                 |
|             |        |                     |                                 |
| error       | key    | code, message;      | A message could not be handled. |
|             | holder | request if the      |                                 |
|             |        | message that caused |                                 |
|             |        | it had one          |                                 |

No field ever carries message text except `content` in `message`, `body`
and `html` in `send`, `body`, `question` and `answers` in `send_poll`, and
`body` in `end_poll`. Reasons are written so that they can be logged.

## Delivery

The key holder sends one `message` at a time and sends the next only after the
bridge has acknowledged it with `ack` and the same event id. It moves its
record of where it has got to in the room only then. If either side stops
before the acknowledgement, the same message comes again, with the same event
id, when the connection is made again; the bridge recognises it by its event
id, so the agent receives it once. Messages come in the order of the
room's history, except that a held message comes when it can be delivered,
after newer ones. Messages that one key opens keep their order among
themselves; only a message that waits for its file may come after them.
`sent`, `send_failed`, `status` and `error` need no acknowledgement.

`held`, `lost` and `refused` are for the owner; each carries `sender` when
the message it is about was another agent's and not the owner's. The bridge
posts each as a notice in the room, with a `send` whose `request` is the
kind, a hyphen and the event id, such as `refused-$abc:example.org`. The key
holder keeps a notice until such a send has succeeded, and gives it again
each time a bridge connects. A `held` is dropped when the message is
delivered after all.

A `message` may carry `waiting`: how many more of the owner's messages the
key holder has already fetched from the room and will examine after this
one. At least that many wait behind it; more may, beyond what it has
fetched, and one it counts may turn out to be an edit or be refused. The
bridge uses it to tell from the first message that a backlog has built up,
as after the machine was off.

While a message waits for its acknowledgement, the bridge may still send
`send` and `get_status`, and the key holder answers them at once. An `ack`
that names no waiting message is ignored.

## Rooms shared between agents

A shared room holds the owner and several of the owner's agents on one
machine. The root service lists, for each agent, the rooms it shares and the
other agents that share each, every one with the public master key of its
Matrix identity. The key holder reads that list and no other source: an
account's name shows nothing.

A bridge that handles shared rooms says so with `shared` in its `hello`, and
the key holder answers with `shared` in its `welcome`. A bridge that does not
say so is given nothing of a shared room, neither the owner's messages there
nor anyone else's, because it would take every one of them for the owner's
word to its own agent. The room waits, with its place kept, for a bridge that
does.

In a shared room the key holder passes on, besides the owner's messages, the
text messages of each agent in the list, as a `message` with `peer` set and
the agent as `sender`. It does so only if the message is encrypted, comes from
a device that the agent's listed identity has signed, and the owner is a
joined member of the room. Such a message is never a vote and never brings a
file, and `waiting` is left out of every message in a shared room. `exchange`
is what the sending agent's bridge named as the exchange, read from inside the
encryption, as the mentions in `content` are. A message from anyone else is
passed over, as in every room. Every message from such a room, the owner's
too, has `shared` set: a bridge whose own list does not have the room passes
it over, and does not take it for its agent's.

To address other agents the bridge gives `mentions`, their Matrix ids, and
`exchange`, the event id of the owner's message that opened the exchange. The
key holder writes the message's mentions from them and never from the text. It
refuses the send, with `retry` false, if the room is not a shared one, or a
mention names someone who is not an agent in the list for that room, or one
that has not joined it yet and so would never read the message. Every send to
a shared room, with mentions or without, is refused while the owner is not a
joined member, and while an agent that is a member does not have the identity
in the list.

When the owner leaves a shared room, or is removed from it, the key holder
sends `owner_left` with the event that says so, in the room's order, and waits
for its `ack` as for a message.

## Files

When the owner sends a file, its bytes are on the homeserver, encrypted, and
its key and the hash of those bytes are in the owner's encrypted message. The
key holder fetches the bytes, stopping at a limit on size and on time, checks
them against the hash, decrypts them, and writes the file into a folder that
only the bridge can read. The `message` then carries `file`, with the file's
`path` and `size`, and its `content` keeps the file's name and type but no
longer its key or its address. The bridge takes the file from there; one never
taken is removed after a day.

A file that is too large, does not match its hash, was not encrypted, or is
not on the homeserver is never delivered: the message is `refused` with the
reason. One that cannot be fetched for now is `held` and tried again.

## Sending

The request id is the bridge's own, at most 200 characters, and becomes the
Matrix transaction id. A `send` repeated under the same request id posts once
and is answered with the same event id. A request first tried more than
24 hours ago is refused with `retry` false, because the homeserver may have
forgotten the transaction id by then. A send to a room that is not granted is
refused with `retry` false.

To send a file, the bridge writes it into a folder of its own that only the
key holder can read besides, and asks with `send_file`: `file` is the file's
one plain name in that folder, never a path, and `name` is what the room is
to call it. The key holder encrypts and uploads the file and posts it, under
the same rules as `send`: once for a request id, and only to a granted room.
It then removes the file. A name that is a path, a link, a missing file, or
one over the size limit is refused with `retry` false.

## Polls

`send_poll` posts a poll after a request, as its button. `question` is the
poll's question; each of `answers` has an `id`, which comes back in a vote,
and the `text` shown; `body` is the poll as text, for a Matrix app that
cannot show polls. A poll has 1 to 20 answers with different ids, or it is
refused with `retry` false. It is posted under the rules of `send`: once for
a request id, and only to a granted room. `end_poll` ends the poll whose
event id is `poll`, with `body` saying how it ended, so that no more votes
are taken.

A vote in a poll comes as a `message`, checked as any message is. Its
`content` is the vote's, and `vote` lists the ids of the choices made, read
from inside the encryption, from Element's form
(`org.matrix.msc3381.poll.response`) or the stable one (`m.poll.response`).
The vote's link to its poll is outside the encryption and means nothing; the
id must say which request it answers. A vote with no choice is passed over.

A key holder from before polls answers `send_poll` with `unknown_type`, and
the bridge then leaves requests to typed answers.

## Errors

| Code                | After it       | Meaning                               |
|---------------------|----------------|---------------------------------------|
| unsupported_version | the connection | The key holder speaks none of the     |
|                     | is closed      | versions in `hello`.                  |
|                     |                |                                       |
| hello_first         | the connection | Something other than `hello` came     |
|                     | is closed      | first.                                |
|                     |                |                                       |
| busy                | the connection | Another bridge is already connected.  |
|                     | is closed      |                                       |
|                     |                |                                       |
| line_too_long       | the connection | A line was longer than 1 MiB.         |
|                     | is closed      |                                       |
|                     |                |                                       |
| bad_json            | the connection | A line was not a JSON object.         |
|                     | carries on     |                                       |
|                     |                |                                       |
| bad_message         | the connection | A message lacked a required field, or |
|                     | carries on     | a field had the wrong type.           |
|                     |                |                                       |
| unknown_type        | the connection | The message's type is not one the key |
|                     | carries on     | holder knows.                         |

## Versions

The version is a whole number, now 1. Within a version, new optional fields
and new message types may be added, and a receiver ignores fields it does not
know and answers a type it does not know with `unknown_type`. Removing or
renaming a field, or changing what a message means, needs a new version.
