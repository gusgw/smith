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
|                      | model, and the state of its key holder and bridge. |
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
  that is down look the same. Change an address with `sudo smith setup`.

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
  verify helper` and compare emoji. If it was not, change your account's
  password first.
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
  runs. The agent still runs the programs from before the upgrade.
  `smith restart helper`.
- **"has no model, and there is no default"**: give it one with
  `smith model helper NAME`.
- **A grant, then `is missing` or `is locked`**: what the grant names is not
  there, or is an ssh key behind a passphrase you have not entered. The
  reason follows, such as a token's file that does not exist or a key that
  is not in your ssh agent. `smith creds helper` shows every grant.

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
- **`smith new` answers "logging in failed"**: the account's password is
  wrong, or the homeserver's address is. **"no room was granted"**: invite
  the agent to a direct chat from Element, then run `smith new` again.
  **"the emoji comparison did not finish"**: run `smith verify helper`.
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
  not go round this; report it, as section 8 says.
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
  recovery key. Section 6 of the guide describes this.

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
  again if it has not been. For a file:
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

## 7. After an upgrade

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

## 8. Reporting a fault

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
