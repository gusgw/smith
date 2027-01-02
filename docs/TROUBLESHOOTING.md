# Troubleshooting

When something is wrong with smith, start here. Each entry gives a message as
smith prints it, what it means, and what to do. The guide,
[GUIDE.md](GUIDE.md), says how things work when they work; the examples here
use its agent, called `helper`.

## 1. Start with the doctor

    smith doctor

It checks the machine, the installation and every agent, and names every
problem at once. Each line starts `ok`, `WARNING` or `PROBLEM`; a warning or
a problem is followed by `To fix it:` and what to do. It ends with "No
problems." when there are none. Sections 2 to 4 below say more about each
line it can print.

Three more commands show what the doctor summarises:

| Command              | What it shows                                      |
|----------------------|----------------------------------------------------|
| `smith status`       | Each agent: running or stopped, its folder, its    |
|                      | model, and the state of its key holder and bridge; |
|                      | or, in their place, the program it runs.           |
|                      |                                                    |
| `smith logs helper`  | The last 200 lines logged by the agent's key       |
|                      | holder, its bridge and its box, oldest first.      |
|                      |                                                    |
| `smith creds helper` | Each of the agent's grants, and whether it is      |
|                      | `ok`, `locked` or `missing`. Never a value.        |

The logs never contain the text of your messages or the agent's replies. If
`smith logs` answers "reading the logs failed", your account may not read the
system's logs: join the group `systemd-journal` and log in again, or run it
with `sudo`.

## 2. What the doctor says about the machine

A problem here stops every agent, because every box needs these things.
Set-up checks the same before it asks you anything.

- **"systemd was not found"** or **"could not read systemd's version"**:
  smith needs a Linux system that runs systemd. `systemctl --version` should
  print a version on its first line.
- **"systemd … is too old; … or later is needed"**: smith needs systemd 254
  or later. Upgrade systemd, which usually means a newer release of the
  distribution. Debian 13, Ubuntu 24.04, Fedora and Arch are new enough.
- **"systemd-nspawn is not installed"**: install it. On Debian, Ubuntu and
  Fedora it is in the package `systemd-container`.
- **"control groups are not the unified hierarchy (version 2), which the boxes
  need"**: every current distribution uses it. On an old one, boot with
  `systemd.unified_cgroup_hierarchy=1`.
- **"the control groups lack the … controller(s)"** (a warning): boxes still
  run, but a `memory` or `cpus` grant will not hold. Enable the controllers
  in the kernel or at boot.
- **"this kernel has no user namespaces"**: use the distribution's own
  kernel, which has them. **"user namespaces are switched off
  (user.max_user_namespaces is 0)"**: switch them on with
  `sudo sysctl user.max_user_namespaces=15000`, and put the same setting in a
  file under `/etc/sysctl.d` to keep it.
- **"this kernel has no system-call filtering (seccomp)"**: use the
  distribution's own kernel, which has it.
- **"the kernel's Landlock is missing or switched off"**: Landlock is the
  kernel feature that keeps an agent's commands away from what they do not
  need, and an agent does not start without it. `cat /sys/kernel/security/lsm`
  lists the security modules in use; if `landlock` is not among them, add it
  to the kernel's `lsm=` boot setting.
- **"the kernel's Landlock is version …; version … (Linux 6.7) or later is
  needed"**: upgrade the kernel. `uname -r` shows its version.

## 3. What the doctor says about the installation

- **"the configuration … is not in order"**: the line goes on to say what
  is wrong with `/etc/smith/smith.toml`. Correct the file, or run
  `sudo smith setup` to answer its questions afresh.
  [CONFIGURATION.md](CONFIGURATION.md) describes every setting.
- **"the root service is version … and this command …, as after an upgrade
  that did not restart it"**: restart it with
  `sudo systemctl restart smithd.service`. Agents that are running keep
  running.
- **"you may not use the root service at …"**: your account is not in smith's
  group. Run `sudo usermod -aG smith $USER`, then log out and in again: a
  group only takes effect in a new login.
- **"the root service is not reachable at …"**: set-up has not been run, or
  the service's socket is down. Run `sudo smith setup`, or look at
  `systemctl status smithd.socket`.
- **"the root service: …"**: the service answered with an error, which
  follows. `sudo journalctl -u smithd` shows what it logged.
- **"the homeserver does not answer at …"** or **"the model endpoint does not
  answer at …"**: check the address and this machine's network. The doctor
  only asks whether anything answers there, so a wrong address and a service
  that is down look the same. Change an address with `sudo smith setup`. The
  doctor asks after neither while every agent on the machine runs a program
  of its own, and says so.

## 4. What the doctor says about an agent

Each of these lines starts with the agent's name.

- **"its box is not running, though its key holder or bridge is: the box
  stopped by itself"**: the box ended while the agent was meant to be
  running. `smith logs helper` shows its last lines; then
  `smith restart helper`.
- **"running, but its key holder is … and its bridge …"**: one of the two
  services beside the box has stopped or failed. `smith logs helper` says
  why; then `smith restart helper`. A key holder whose device was signed
  out, or whose store cannot be used, is not started again by systemd: see
  the end of section 5.
- **"your Matrix identity is not the one you confirmed by emoji"**: you reset
  your identity in Element, or somebody else made a new one for your account.
  The agent holds your messages, and cannot say so in the room, because
  whoever made the new identity could read it. If it was you, run `smith
  verify helper` and compare emoji; your other agents on the machine then
  trust the new identity too. If one of them has compared emoji already, run
  `smith verify --from` with its name instead. If it was not you, change your
  account's password first.
- **"… is hidden from it, but is open in its running box"**: the file was
  replaced on this machine, which took its cover away in the running box, and
  smith could not cover it again, as where SELinux enforces. `smith restart
  helper` covers it.
- **"self-check has not run since …"**, **"… message(s) not yet delivered
  after … min"** or **"self-check failed"**: every ten minutes the key holder
  compares what it has passed on with the room's history. These say that the
  check itself is late, that a message is stuck, or that the check could not
  be made, with the reason. `smith logs helper` shows more. "self-check has
  found … missing message(s) in all, each passed on" also counts as a
  problem, so that you learn of it, but needs nothing from you: the check
  found the messages and passed them on.
- **"stopped acting in … room(s) that changed"**: someone joined the room,
  or its settings or anyone's power changed. Run `smith accept helper`, which
  shows what changed and asks whether to accept it.
- **"its ssh filter is not running"**: the line gives the command that
  starts it, `systemctl --user start …`. **"no ssh keys"**: your own ssh
  agent is not running or holds no keys; load the key with `ssh-add`.
- **"runs …, and this installation is …, as after an upgrade"**: the line
  names the agent's key holder or bridge, or both, with the version each
  runs; for an agent that runs a program of its own, it names the box's
  supervisor. The agent still runs the programs from before the upgrade.
  `smith restart helper`.
- **"its judge is not running, so nothing is recorded of what it would have
  decided"**: the agent is set to have a judge, and the judge's service has
  stopped or did not start. Nothing else is affected: every request comes to
  you, as always. `smith logs helper` shows the judge's last lines; then
  `smith restart helper`.
- **"has no model, and there is no default"**: give it one with
  `smith model helper NAME`.
- **A grant, then `is missing` or `is locked`**: what the grant names is not
  there, or is an ssh key behind a passphrase you have not entered. The
  reason follows, such as a token's file that does not exist or a key that
  is not in your ssh agent, with what would put it right. `smith creds
  helper` shows every grant. An agent that has moved from another machine
  keeps every grant it had, and those that the new machine cannot give yet
  are named here until it can.
- **"its import was not finished, so it cannot be started"**: `smith
  import` stopped part of the way, as after a mistyped recovery key or a
  full disk. Run the same `smith import` command again: it goes on from
  where it stopped. To give the import up instead, `smith remove helper`;
  the archive is as it was, and can be imported again, here or elsewhere.

## 5. When a command fails

A command that fails says what went wrong and, on the next line, `To fix
it:`. These are the failures that need more than that line.

- **`smith start helper` answers "helper stopped as soon as it started: …"**:
  the box started and ended within a moment, and the words after the colon
  are the box's own. The usual one is "refusing to start OpenCode", which
  means the box could not prove that the agent's commands would be
  restricted: `smith doctor` then names the cause under "The machine",
  usually the kernel's Landlock.
- **"helper is not ready: …; run smith new helper to finish setting it
  up"**: making the agent stopped part of the way, before it logged in to
  Matrix or before you compared emoji. Run `smith new` again with the
  options you gave before; it says "carrying on" at each step already done.
- **"the command is version … but the root service is version …"**: as in
  section 3, `sudo systemctl restart smithd.service`.
- **"… takes no option …; nothing was done"** or **"… is not an option;
  nothing was done"**: the command was given a word that begins with a dash
  and that it does not know. To see what a command would do before it does
  it, the option is `--dry-run`, written in full.
- **A command with `--dry-run` warns "… has never run, and only its key
  holder, which is not asked here, knows whether it has compared emoji with
  you"**: smith cannot tell without starting something, which `--dry-run`
  never does. `smith start helper` itself finds out, and says what to do if
  the comparison is still to be made.
- **`smith new` answers "logging in failed"**: the account's password is
  wrong, or the homeserver's address is. **"no room was granted"**: invite the
  agent to a direct chat from Element, then run `smith new` again. **"the
  emoji comparison did not finish"**: run `smith verify helper`. If Element
  stays at "Waiting for helper to accept…", press Ctrl-C at the terminal, load
  Element again, and run the command once more: Element 1.12.38 sometimes
  misses the agent's answer, mostly when you have compared emoji with that
  agent before.
- **`smith new` waits for an invitation although you have sent one**: the
  chat may be with a name that does not exist. Element can invite such a
  name, and capital and small letters make different names, so start the
  chat with the name exactly as `smith new` printed it in its step 3.
- **`smith new` asks for a recovery key**: the account already has an
  identity, from an agent made with it before. Give the recovery key that
  agent's making showed. Without it, use a new account.
- **`sudo smith setup` answers "this machine cannot run boxes yet"**: the
  problems are listed above that line, and section 2 covers each.
  **"downloading OpenCode failed"**: check the network and run it again.
  **"the OpenCode download's checksum does not match the pinned one"**: do
  not go round this; report it, as section 9 says.
  **"there is no file where the endpoint's token was said to be"**: set-up
  wants the path of a file that holds the token. It does not repeat what you
  gave, in case that was the token itself, and has written nothing.
- **A bundle or a profile answers "… line …: a bad line"**: the line of that
  number is not a grant, for the reason that follows. The line is not
  repeated, since a secret may have been written there by a slip: a grant
  such as `env` or `token` names the file that holds the secret, as
  [CONFIGURATION.md](CONFIGURATION.md) says, and never holds the secret.
- **`smith attach helper` or `smith shell helper` answers "… as the owner,
  not as root"**: run it without `sudo`. **"is not running, or its box has
  no terminal service"**: start the agent first. **"helper's box was started
  by an older release"**: the agent still runs programs from before
  `smith shell` existed. `smith restart helper`.
- **OpenCode's interface says it failed to update its CLI config** when you
  change something in it, such as hiding the sidebar: the agent still runs
  programs from before release 0.2.11, which gave the interface nowhere to
  keep its preferences. `smith restart helper`.
- **A grant answers "the running box could not be changed (…); this
  applies from its next start"**: the grant is recorded, but could not be
  put into the agent's running box. On Fedora, SELinux keeps systemd's
  container manager out of home folders, so a folder or a hidden file never
  reaches a running box; elsewhere the reason is in the brackets. Restart
  the agent when it suits you: `smith restart helper`.
- **`smith start helper` warns "your standing instructions, …, are not given
  to helper: …"**: the agent has started without them, for the reason at the
  end. "the file is a link, and only a plain file is read": copy the text into
  `/etc/smith/standing.md` itself. "they are longer than … KiB" or "they are
  not plain text in UTF-8": shorten the file, or save it as plain text. "is
  there in their place": you granted the agent the machine's own
  `/etc/claude-code`; write the instructions in the `CLAUDE.md` there. Then
  `smith restart helper`.
- **The turns of an agent whose model is pinned keep failing**: none of the
  hosts in the pin serves the model, or every one is busy, and OpenRouter
  refuses the request because the pin allows no others. Check the model's offers in OpenRouter's list, change the pin with
  `smith pin helper openrouter HOST`, or end it with `smith pin helper off`;
  then `smith restart helper`.
- **"helper does not start: … is hidden from it, and may have been moved to
  where it can be read"**: a file or folder you hid is not where it was, and
  smith cannot tell whether it was moved or deleted. If it was moved, hide it
  where it is now and revoke the old line, `smith revoke helper hide PATH`;
  if it is gone, only revoke the old line.
- **"… leads through the link …, in a folder where an agent can write and may
  have made it"**: smith grants and hides no path that such a link could turn
  elsewhere. Give the path that the link leads to, if it is yours.
- **A key holder that will not start** says why in `smith logs helper`.
  "the homeserver no longer accepts this device's login" means its device
  was signed out of Matrix; "opening the store" or "restoring the session"
  means its encrypted store cannot be used. In either case the agent has to
  be made again: `smith stop helper`, `smith remove helper`, then `smith new`
  with the same account, which asks for the account's password and its
  recovery key. Section 6 of the guide describes this. A device is also
  signed out when the agent is imported on another machine, which signs out
  every other copy: then the agent lives there, and this copy is only to be
  removed.
- **`smith start helper`, or `smith new helper`, answers "helper was exported
  on … to …, to move to another machine, and is kept here only until it
  answers there"**: the agent was exported with `smith export`, and is marked
  as moved, so that it cannot answer from two machines. Once it answers on the
  other machine, `smith remove helper`. To keep it on this machine after all,
  `smith export helper --undo`, then `smith start helper`; section 7 of the
  guide says what that means for the file. An agent that starts at boot fails
  to start, with the same words in the system's log, until it is removed or
  kept. `smith status` shows such an agent as `moved`, and `smith doctor` as
  "moved to another machine", which is no problem.
- **"helper is still being imported"**: `smith import` did not finish, as in
  section 4. Run the same `smith import` command again.
- **`smith export` answers "helper was started, or another export of it begun,
  while it was being exported"**: the file might not hold the agent's latest
  work, so it is not kept and the agent is not marked. Run the export again.
  **"… is already there, and an export writes over nothing"**: give the file
  another name. **"…'s own folder, which the archive is made from"**: write
  the file somewhere outside the agent's folder. Whenever an export fails, it
  says whether the agent is marked, and whether it stopped the agent, with the
  command that starts it again.
- **`smith export` warns that the file lies in "a folder of the agent …, which
  can read the archive there"**: an agent can read that folder, and change the
  file unless the folder is granted read-only. Move the file to where no agent
  can reach it.
- **`smith export` ends with "Secrets that you granted helper are written in
  these files, and so are in the archive"**: a token or login that you granted
  the agent is written, as it is, in a file of its project or in its
  conversation. The lines below name each file and grant, never a value. Keep
  the file as you would the secret; or run `smith export helper --undo`,
  change the secret or take it out, and export again.
- **`smith import` answers "… is not imported: …"**: the words after the colon
  say why. "it was cut short" or "it is damaged": the file did not arrive
  whole, so copy it again. "it has form …, of a later release": upgrade smith
  on this machine first. "it holds …, which an export never writes", or
  "something follows its end": the file is not as `smith export` wrote it. Do
  not use it: export the agent again.
- **`smith import` answers "helper's key holder did not seal it as it is"**:
  the file is not, byte for byte, the one that was exported, or it is another
  agent's. It may have been damaged on its way, or somebody has changed it.
  Nothing in it was unpacked, and what the import had made is gone again. Copy
  the file afresh from the machine it was written on; if that one is refused
  as well, export the agent again.
- **An export or an import says of a repository that "git needs what lies
  outside the folder, and is not in the archive"**: the repository is a
  working tree of another, or borrows another's objects, and that other one
  lies outside the agent's folder. It does not work without it. Bring the
  other repository to the new machine yourself; or, before you export, make
  the one in the agent's folder whole, with a clone of its own.
- **`smith export` answers "the folder of helper cannot be exported: … leads
  through the link …"**: the agent's folder lies inside another agent's, and a
  link has been put in its place, perhaps by that agent. See where the link
  leads before you do anything else. The agent cannot be started either until
  the folder is there again.
- **A moved agent takes nothing that you type at its terminal**: you had
  stopped it with messages waiting, and nobody has written to it in the room
  since the move. OpenCode takes no words for a conversation whose folder is
  gone. Write to the agent in the room, which moves its conversation to the
  new folder and lets the messages that waited go first.
- **`smith import` answers "the archive says that helper obeys …, and here it
  would obey …"**: an agent keeps its owner when it moves, and the file names
  another Matrix id than this machine's owner. If the id in the file is yours,
  give it with `--owner`. If it is not, the file is not one of your agents'.
- **"there is already an agent called helper on this machine, and an agent
  keeps its name when it moves"**: if that agent is the file's own, imported
  here before, it needs only `smith start helper`. If it is another, remove it
  first, if it is the one you do not want, or import the file on another
  machine.
- **`smith import` says that a folder "is not empty"**: an import writes over
  nothing. Name a folder that is empty or not yet there. **"… has room for …,
  and what the archive holds needs …"**: the import counts what the file holds
  before it writes any of it. Make room, or name a folder on another disk; if
  the folder it names is smith's own, under `/var/lib`, the conversation and
  the agent's files go there, so make room there.
- **`smith import` shows a grant as `refused`, "not a grant this release can
  make"**: the file names a grant that this release does not know, or one with
  a character in it that does not show. It is left out, and the rest is
  imported. If you know what it should be, grant it afterwards with `smith
  grant`.
- **`smith import` answers "the import of helper began with … for its …, and
  this one names …"**: an import that is taken up again changes nothing that
  was settled when it began, neither the agent's owner, nor its model, nor its
  model token. Run it with the options you gave then; the model can be changed
  afterwards with `smith model`.
- **`smith import` answers "the archive does not name a Matrix account for the
  agent"**, or that it names "more than any agent has" of grants: the file is
  not as `smith export` wrote it. Do not use it: export the agent again.
- **`smith import` answers "recovering the agent's identity failed"**: the
  account's password or its recovery key was mistyped. Run the same command
  again; nothing has been signed out.
- **`smith import` warns "the account's other devices could not be signed out
  here"**: the homeserver would not delete them with the account's password,
  for the reason in the brackets. The agent on this machine works, but a copy
  left elsewhere could answer beside it. Run `smith remove helper` on the
  machine the agent came from, which signs that copy's device out itself.
- **`smith import` ends "helper is made, and not started yet: these were
  hidden from it"**: what you hide from an agent does not travel. Put each
  file or folder it names back where it was, or take the grant away with
  `smith revoke helper hide PATH`, then `smith start helper`.
- **"the archive's conversation was kept by OpenCode …, and this installation
  has the older …"**: upgrade smith on this machine, which brings a newer
  OpenCode, then import the file again.
- **`smith judge helper record` answers "the configuration names no model for
  the judge"**: add a `[judge]` section to `/etc/smith/smith.toml`, as
  [CONFIGURATION.md](CONFIGURATION.md) describes, then run
  `sudo smith setup --keep` and the command again.
- **`smith start helper` warns "the judge of helper is not started: …"** or
  **"the judge of helper did not start: …"**: the agent has started and works
  as always. Only its judge is missing, so nothing is recorded. The reason
  follows. "the address of the judge's endpoint, …, could not be looked up"
  means that the endpoint's name could not be turned into addresses when the
  agent started: the judge may reach those addresses and nothing else, so it
  is not started without them. Check the name and this machine's network, or
  give the endpoint by its address. "reading the judge's key" means that
  `judge.token_file` names a file that is not there. Then
  `smith restart helper`.
- **`smith judge helper` says "It gave no verdict on …"**: for those requests
  the judge would have asked you, which is what it does whenever it cannot
  judge. The reason follows each number.
  - "the model did not answer in time": the model took longer than
    `judge.deadline_seconds`.
  - "the endpoint could not be reached": the judge may connect only to the
    addresses that its endpoint had when the agent started. If the endpoint
    has moved, `smith restart helper` looks them up again.
  - "the endpoint answered with an error": the key or the model's name may be
    wrong.
  - "the model's answer was not in the form": the model wrote something other
    than the one short answer that the judge takes. Another model may do
    better.
  - "the month's tokens are used up" and "the judge has stopped until a
    request is allowed": the judge's own limits, which section 4 of
    [GUIDE.md](GUIDE.md) describes.
- **`smith share` answers "no room has an invitation of yours waiting for
  every one of …"**: it offers only a room that you have invited every agent
  you named to. Invite each agent's Matrix account to the room in Element. An
  agent sees its invitation within a minute, and only while it runs: start it
  if `smith status` shows it stopped. An agent that shares the room already
  needs no invitation. An agent that has not been restarted since smith was
  upgraded to a release with shared rooms does not write its invitations down:
  run `smith restart` with its name.
- **`smith grant` answers "… already has that room as …; revoke it first"**: a
  room is an agent's own, with you, or one that it shares with other agents,
  and not both. Revoke it as the one, with the command the message gives,
  before you grant it as the other.
- **A grant of a shared room, or `smith share`, warns "… does not yet take …
  for one of your agents: …"**: the two agents hold the same shared room, but
  the first will not be given what the second says there, for the reason that
  follows. "is not logged in to Matrix": finish making that agent with
  `smith new`. "belongs to another owner": agents share a room only with
  agents of the same owner. "has not recorded its own identity": that agent
  has not run since smith was upgraded to a release with shared rooms; restart
  it with `smith restart`. Then run the grant or `smith share` again, which
  changes no grant and brings each agent's list of the others up to date.

## 6. What the agent says in the room

smith posts these itself; the agent's model has not seen the message they
are about.

**Messages held, lost or refused**

- **"A message of yours cannot be read yet (…). I will pass it on when I
  can."** The reason is in the brackets. "cannot decrypt yet" means the
  agent has not been sent the message's key; it is passed on when the key
  arrives. "the owner's device is not cross-signed yet" means you wrote from
  a session you have not verified: verify it from one of your others in
  Element. "its file cannot be fetched yet" means the homeserver did not
  give the file. Every held message is tried again each minute.
- **"A message of yours is held: … run smith accept helper"**: the room
  changed, as in section 4.
- **"A message of yours is held: … run smith verify helper"**: your identity
  changed, for example after you reset it in Element. Compare emoji again.
- **"A message of yours has not reached the agent yet: …"**: a message has
  waited longer than it should, for the reason given. `smith status` and
  `smith logs helper` show what is wrong.
- **"A message of yours had not been passed on to the agent, and the
  self-check has found it."** Nothing to do: it is being passed on.
- **"A message of yours could not be read and has been given up (…). Please
  send it again."** It was held for a week and never became readable.
- **"A message was refused and not passed on: …"** The reason follows. "the
  message was not encrypted": the room or your app sent it in the clear, and
  smith obeys only encrypted messages. "replay of …": the homeserver sent an
  old message again as if new. "it was sent before the agent was
  recovered or made again, and may have been dealt with already": send it
  again if it has not been. A message sent while an agent was moving to
  another machine meets the same refusal. For a file:
  "its file is larger than the limit of … MB", "its file was not encrypted",
  "its file does not match the hash in the owner's message", or "its file
  could not be fetched: …" with the homeserver's reason.

**Requests and waiting messages**

- **"No request is waiting with code …"**: the request was already answered,
  withdrawn or expired. Its own message in the room says which: "allowed
  once", "refused", "withdrawn: the agent's turn was stopped", "expired after
  four hours and refused", or "no longer waiting".
- **A count of messages that waited "… while the agent was away, the oldest
  for …"**: answer `yes` and the code to pass them on in order, or `no` and
  the code to drop them. Until you do, new messages wait with them ("Kept
  with the messages that wait"), though commands still work. If you do
  nothing for a day they are dropped.
- **"Nothing has happened for … while the agent works"** or **"The agent
  has made the same call … times in a row"**: the agent may be stuck,
  or only busy. `!status` says what it is doing, `!stop` stops it, and
  `!now` with text steers it. Each is said once for a piece of work.
- **"The agent has been cut off … times while working on your message, so it
  is not set to work on it again."** Something the agent does stops OpenCode
  or the whole box, such as a command that uses more memory than the box may
  have. `smith logs helper` shows what happened. Write to the agent to go on,
  and tell it what to avoid.
- **"The agent kept sending the same reply, so its turn was stopped"**: the
  model fell into repeating itself. Write to it again.
- **"The agent's turn failed before it finished."** Usually the model
  endpoint refused the request, or did not answer although OpenCode tried
  several times. The reason is the endpoint's own, on one line and cut short
  if it is long; "[hidden]" stands where it held a key, or something that
  looked like one. If it says that the model does not exist or has no hosts,
  give the agent another with `smith model helper MODEL`, then `smith restart
  helper`. If it says that the key was refused or its budget is spent, that
  is for whoever runs the endpoint. Otherwise write to the agent again.

**Files and voice**

- **"That message brings a file, which this agent cannot take yet"**: the
  agent's key holder handed over no file, or its bridge has nowhere to put
  one, as when the agent still runs programs from before an upgrade.
  `smith restart helper`.
- **"That kind of message cannot be passed on to the agent"**: smith passes
  on text, files, images, audio and video; a location or a poll, for
  example, it does not.
- **"Voice messages are not transcribed here, because no speech-to-text
  endpoint is set"**: add a `[speech]` section to the configuration, as
  [CONFIGURATION.md](CONFIGURATION.md) describes. **"Your voice message
  could not be transcribed (…)"**: the service did not answer as it should;
  the reason is in the brackets. In both cases the agent has the recording
  as a file. **"No words were heard in your voice message"**: the service
  answered with nothing, and the agent has not been told.
- **"The agent asked to send you the file …, which holds … It was not
  sent."** The file held a token or key you granted that agent. Ask the
  agent to take the secret out.

**The judge**

- **"The judge has used up its tokens for this month, and rests until the
  next."** The agent has a judge, which records what it would have decided
  about each request and decides none. It has used the tokens that
  `judge.budget_tokens` gives it for a month, so it asks its model nothing
  more until the next. Nothing changes for you. The notice comes once a
  month at most.

**Rooms shared between agents**

- **Nobody answers a message in a shared room**: an agent there is given only
  what you address to it. Mention the agent, or begin the message with its
  name and a colon, as in `helper: are you there?`. `!status` by itself is
  answered by every agent in the room.
- **"A message from … to … was not sent: …"**: one agent tried to write to
  another beyond what one message of yours allows. The reason says which limit
  was reached: "which is all that one message of yours allows", for all the
  agents together, or "which is all that two agents may between them". Write
  to one of the agents again to let them go on. Each agent's bridge says this
  once for an exchange.
- **"That names a request of …'s, and this room is shared between agents"**:
  you answered a request without saying whose it is, and two agents may have
  requests with the same code. Begin the answer with the agent's name, as the
  message shows, or use the request's poll.
- **"The agents' exchange here is ended: …"**: your `!stop` ended what the
  agents were saying to each other. They begin again only when you write to
  one of them.
- **"A message from … is held, and not passed on to this agent: …"**: what
  another agent wrote could not be shown to be that agent's own, or cannot be
  passed on now. "the device of the agent … is not cross-signed", or "the
  device that sent it is not one that the identity recorded on this machine
  for the agent … has signed": someone or something other than smith has
  logged in to that agent's Matrix account, or the agent was made again since
  the room was shared. If you made it again, run `smith share` with the
  agents' names once more. If you did not, change the account's password and
  sign out its other sessions. "the owner is not a member of the room, and
  agents say nothing to each other without the owner there": you left the
  room, or were removed from it.
- **An agent says that its message was not sent because "the identity of the
  agent … is not the one recorded on this machine"**: as above for a held
  message, but for what this agent sends: nothing is sent to a shared room
  while an account in it is not the agent that smith recorded.
  `smith logs helper` shows the same line.
- **An agent in a shared room stops answering after another agent, or anyone
  else, is invited**: the room changed, as in section 5 of
  [GUIDE.md](GUIDE.md). An agent that you have not yet granted the room, and
  an agent on another machine, are strangers to the agents there. Run
  `smith share` with all the agents' names, or `smith accept helper` to accept
  someone who is to read along.

**The agent says nothing at all**

1. Write `!status` in the room. smith answers this itself, so an answer
   means the agent's bridge is running and shows whether the agent is
   working or idle.
2. If there is no answer, run `smith doctor` at the terminal, then
   `smith status`: the agent may be stopped.
3. If the agent is running and idle, `smith logs helper` shows what its key
   holder and bridge last did. A message from a session you have not
   verified is held, and the room is told so.
4. If the agent is working but never finishes, the model endpoint may be
   failing: `smith doctor` checks that it answers, and `smith attach helper`
   shows OpenCode's own screen.

## 7. An agent that runs Claude Code, or a program of your own

Such an agent has no key holder, no bridge and no room, so little of sections
4 to 6 applies to it. `smith status` shows what it runs, `smith logs helper`
shows its box's log, and `smith attach helper` shows the program itself.
Section 8 of the guide describes these agents; here `helper` stands for one of
them.

- **`smith start helper` answers "helper stopped as soon as it started: …",
  and the words after the colon begin "the program cannot be started"**: the
  box has no program at the path the agent was given, or may not run it. The
  message goes on "if it lies in a folder, is the folder granted to the
  agent?", because the box has only the machine's `/usr`, the agent's own
  folder and the folders you granted. Grant the folder, or name another
  program by running `smith new` again.
- **The words after the colon say that Claude Code "cannot run its plugins"**:
  an enabled plugin of Claude Code's starts a server, and the server's program
  is not in the box, which would leave the plugin silent. The message names
  the plugin, the program and where it was looked for. Install the program on
  this machine, or grant the agent the folder it is in and name it by its
  whole path in the plugin's own settings; or turn the plugin off, as section
  8 of the guide says.
- **The words after the colon begin "refusing to start the program"**: the box
  could not prove that the program and its commands would be restricted, as
  with "refusing to start OpenCode" in section 5. `smith doctor` names the
  cause under "The machine".
- **"this machine has not got Claude Code …"**: the release of Claude Code
  that this smith uses is not on the machine, as after an upgrade whose set-up
  did not run. Run `sudo smith setup --keep`, which fetches it, then start the
  agent.
- **`smith new` answers "fetching … failed"**: the download of Claude Code did
  not finish, and the reason follows. Check the machine's network and run the
  same command again. If the reason is "the download's checksum does not match
  the pinned one", do not go round it; report it, as section 9 says.
- **"… is not a program on this machine"**: `--program` takes the whole path
  of a file that may be run, such as `/usr/bin/bash`.
- **In the attached terminal, "The program stopped: …. It starts again in …,
  or at once if you press a key."**: the program ended, and smith starts it
  again by itself, after a wait that doubles each time up to a minute. The
  words after the colon say how it ended. For the times when nobody was
  attached, `smith logs helper` shows the same as "the program stopped (…);
  starting it again in …".
- **The program ends again and again**: it ends by itself each time it starts.
  Attach, and read what it prints before it ends. Claude Code ends at once
  when its options tell it to continue a conversation and the folder has none,
  which it reports as `No conversation found to continue`; when you answer no
  to its question about trusting the folder; and, with its option `-p`, after
  each answer. Change the options by running `smith new` again, as section 8
  of the guide describes.
- **`smith attach helper` ends with "the box closed the terminal of …"**: the
  agent was stopped or its box ended while you were attached; or your terminal
  showed nothing for five seconds while the program had much to write, as when
  its output is paused with Ctrl-S or its network is gone, and was let go so
  that the program could go on. `smith status` says whether the agent runs. If
  it does, attach again.
- **Claude Code says `Unable to connect to Anthropic services`**: when it
  first starts in a box, Claude Code asks two of its maker's hosts,
  `api.anthropic.com` and `platform.claude.com`, whether it can reach them,
  whatever address you have given it for its model. The box shares the
  machine's network. If the machine reaches the internet only through a proxy,
  grant the proxy's address as the variable `HTTPS_PROXY`, and the folder of
  any certificate it needs, named in the variable `NODE_EXTRA_CA_CERTS`.
  Claude Code brings its own list of certificate authorities, so the box needs
  none of the machine's.
- **Claude Code asks you to log in again**: its login is kept only while the
  agent holds the grant `claude-login true`, which `smith grants helper`
  lists. A login also ends by itself after a time, and Claude Code then asks
  for a new one. `smith creds helper` says whether a login is there.
- **The doctor says `claude-login=true is missing`, then "no login yet: attach
  a terminal to the agent and log in to Claude Code there, …"**: nobody has
  logged in to Claude Code in this agent's box, or the login has been deleted.
  Attach and log in. If the agent uses a key that you granted as a variable,
  revoke the grant instead: `smith revoke helper claude-login true`.
- **`smith revoke helper claude-login true` warns "the login kept for … is
  deleted, but the Claude Code that is running may still hold it until you
  restart the agent"**: the login is gone from the agent's record, but the
  running program may have it in memory. `smith restart helper` ends that.
- **A grant or a revoke of a variable warns "the program that is running keeps
  the variables it was started with, and so does what it runs, until you
  restart the agent"**: a program of your own gets the variables you grant
  when it starts, and hands them on to whatever it runs. `smith restart
  helper` gives it the new ones, and takes away those you revoked. If you
  revoked a key because it is known to somebody, change the key itself as
  well.
- **"in the box, … has a folder of its own for Claude Code in the place of
  …"**: the whole of your `~/.claude` cannot be granted to an agent that runs
  Claude Code. Grant the folders in it that the agent needs, such as
  `~/.claude/skills`.
- **A command answers "… runs a program of its own, which … gives no OpenCode
  and no Matrix account, so …"**: `smith model`, `smith pin` and the `room`
  and `allow` grants are for agents that run OpenCode. **"… runs OpenCode, and
  an agent keeps the kind it was made with"**: an agent made to run OpenCode
  cannot be given a program, nor the other way about. Make another agent.
- **The agent's ssh filter logs a signature for GitHub whenever Claude Code
  starts**: on its main screen Claude Code runs `ssh -T git@github.com`, to
  learn whether the agent has a key that GitHub knows. In a box that asks the
  agent's ssh filter, which signs only with a key you granted, and logs it.
- **A plugin of Claude Code's does not work in the box**, though the agent
  starts: its program was found, and fails. See at the terminal what Claude
  Code says of it. What a plugin needs, such as a folder or a token, must be
  granted; section 8 of the guide says how.

## 8. After an upgrade

- Run `sudo smith setup --keep` if the package did not: it keeps every
  setting and installs the services for the new programs.
- If a command says the root service is of another version, restart it:
  `sudo systemctl restart smithd.service`.
- A running agent keeps its old programs until `smith restart helper`. Until
  then the doctor names it, and features of the new release may be missing
  for it.
- Where `needrestart` is installed, as on Ubuntu, it restarts services after
  an upgrade. smith's package tells it to leave agents alone; restart them
  yourself when it suits you.

## 9. Reporting a fault

Open an issue on the project's page with:

- what you did, what you expected and what happened;
- `smith --version`, the distribution and `uname -r`;
- what `smith doctor` printed;
- the lines of `smith logs helper` from when it went wrong.

The logs hold no message text, but read what you paste: a path or a room's id
may be something you would rather not publish. Never paste a token or a
recovery key.

Report a security fault privately, as [SECURITY.md](../SECURITY.md) says, not
in an issue.
