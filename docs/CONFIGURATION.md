# Configuration

smith keeps its settings in a few places: one file for the whole machine,
each agent's own settings, which commands change, and files of yours that
grants read. This page describes each. The guide, [GUIDE.md](GUIDE.md), says
how to install smith and make an agent. An agent that runs Claude Code, or a
program of your own, uses none of the machine's settings for Matrix and the
model.

## The machine's settings: /etc/smith/smith.toml

`sudo smith setup` writes this file from its questions, and checks it every
time it runs; run it again after editing the file by hand. The commands and
the root service read it, and give the other parts what they need. Every
problem in it is reported at once, by set-up and by `smith doctor`.

    owner = "@you:example.org"
    homeserver = "https://matrix.example.org"

    [model]
    endpoint = "https://models.example.org/v1"
    name = ""
    token_file = ""

    [opencode]
    version = "2.2.6"
    binary = "/var/lib/smith/opencode/2.2.6/opencode"

- **owner:** your Matrix id. You are the owner of every agent made on this
  machine, unless `smith new --owner` names another. It must look like
  `@name:server`.
- **homeserver:** the address of your Matrix homeserver, as Element uses it,
  starting `https://` (or `http://` for one on your own network).
- **model.endpoint:** the address of the language model's
  OpenAI-compatible interface, ending in `/v1`. It cannot be on a port from
  41000 to 41999: those are kept for the agents' own servers, and nothing in
  a box can connect to them, on this machine or any other.
- **model.name:** the default model's name at that endpoint, for agents made
  without `--model`. Leave it empty to have each agent name its own; then
  `smith new` refuses an agent without `--model`.
- **model.token_file:** the full path of a file holding the endpoint's key,
  if it needs one, readable only by root (`chmod 600`). Empty if the
  endpoint needs no key. Each agent's box gets a copy it can read: see
  [SECURITY-MODEL.md](SECURITY-MODEL.md).
- **opencode.version** and **opencode.binary:** the release of OpenCode,
  the program that runs the agent inside its box, and where set-up
  downloaded it. Set-up writes both; leave them alone.

Three more sections may be added by hand; set-up does not ask about them,
and keeps them as they are:

    [backlog]
    messages = 5
    minutes = 60

    [files]
    max_mb = 25
    keep_days = 7

    [speech]
    endpoint = "https://speech.example.org/v1"
    model = "whisper-1"
    token_file = ""

- **backlog.messages** and **backlog.minutes:** when messages have waited
  while an agent was away, smith asks in the room before passing them on if
  more than this many have piled up, or any has waited longer than this
  many minutes. Left out, they are five messages and an hour. They apply
  from each agent's next start.
- **files.max_mb** and **files.keep_days:** the largest file an agent takes
  from you or sends you, in megabytes, and how many days a file you sent
  stays in its inbox. Left out, they are 25 MB and seven days. They apply
  from each agent's next start.
- **speech.endpoint**, **speech.model** and **speech.token_file:** a
  speech-to-text service for your voice messages, of the common
  OpenAI-compatible kind: smith posts each recording to the endpoint's
  `/audio/transcriptions` with the model's name. The endpoint ends in `/v1`.
  The token file holds the service's key, if it needs one, readable only by
  root; each agent's bridge gets a copy. Without the section, voice messages
  are not transcribed. It applies from each agent's next start.

## Each agent's settings

These live in the agent's record under `/var/lib/smith/agents/NAME`, which
only root reads, and are changed with commands, never by hand.

- **What it runs:** OpenCode, unless the agent was made with
  `smith new … --claude`, for Claude Code, or `smith new … --program PATH`,
  for a program of yours. An agent keeps the kind it was made with. For the
  last two kinds, running `smith new` again with the agent's name and folder
  changes the program's options, and for `--program` its path, from the
  agent's next start; `smith status` shows them. Such an agent has no account,
  owner, model or model key here.
- **Its folder,** its Matrix **account** and its **owner** are given to
  `smith new` and fixed from then on; to change them, remove the agent and
  make it again. An agent that moves to another machine, with `smith export`
  and `smith import`, keeps its account and its owner, and may be given
  another folder there.
- **Its model:** `smith new … --model NAME`, or later
  `smith model NAME MODEL`, from the agent's next start. `smith status`
  shows each agent's model.
- **Its own model key:** `smith new … --model-token NAME` gives the agent
  the key in `/etc/smith/tokens/NAME` instead of `model.token_file`, so that
  each agent's use can be told apart. Keep the file readable only by root.
- **Its grants:** `smith grant`, `smith revoke`, bundles and profiles, as
  the guide describes. `smith grants NAME` lists them, `smith creds NAME`
  says whether each is in order, and the record keeps a log of every change
  in `grants.log`.
- **Start at boot:** `smith enable NAME` and `smith disable NAME`.
- **Moved:** `smith export NAME FILE` marks the agent as moved to another
  machine, after which it is not started on this one; `smith export NAME
  --undo` takes the mark away. `smith status` shows it.

## What smith sets for Claude Code

For an agent that runs Claude Code, smith sets these variables in the box.
They win over a variable of the same name that you grant.

- **`CLAUDE_CONFIG_DIR`** is `/var/lib/smith/claude`: Claude Code keeps
  everything in the agent's own folder.
- **`ANTHROPIC_CONFIG_DIR`** is `/var/lib/smith/claude/anthropic`: a sign-in
  that Claude Code would keep elsewhere in the home folder is kept there too.
- **`CLAUDE_CODE_SHELL`** and **`SHELL`** are the box's bash: Claude Code runs
  commands with the shell that the box's restriction covers.
- **`DISABLE_AUTOUPDATER`** and **`DISABLE_UPDATES`** are `1`: the release is
  the one smith installed, which the box cannot change.
- **`CLAUDE_CODE_NO_FLICKER`** is `1`: Claude Code draws its whole screen, and
  so draws it again for a terminal that attaches.

All but the last are also fixed in the box's
`/etc/claude-code/managed-settings.json`, which Claude Code reads above its
other settings, beside the rules that refuse Claude Code's file tools
`secrets.txt`, a folder called `private`, and the agent's login. smith writes
that file at each start, and nothing in it is yours to set. To have the
machine's own `/etc/claude-code` in the box in its place, grant it:
`smith grant NAME bind /etc/claude-code:ro`.

For an agent that is joined to Matrix (`--account`), the same settings install
smith's channel, `plugin:smith@smith`, and the hooks by which the bridge learns
what happens in Claude Code; they allow the channel's two tools, reading the
inbox and writing the outbox without asking. smith adds
`--channels=plugin:smith@smith` to Claude Code's options, and `--continue` once
there is a conversation to go on with.

The options you give after `--` with `smith new … --claude` are Claude Code's
own, and so are the settings it keeps in the agent's `claude` folder,
described below.

A program of your own, made with `smith new … --program PATH`, is given
`SHELL` in the same way, `TERM` as `xterm-256color`, and the variables you
grant.

## Your files that grants read

Grants name files of yours. smith reads them when the agent starts, or at
once if it is running, and keeps no copy in the agent's record.

- **Tokens:** `~/.config/smith/tokens/NAME`, for `token NAME` and
  `env VAR=token:NAME`. The box can read a granted token but not change it.
- **Bundles:** `~/.config/smith/bundles/WORD`, one grant a line, for
  `grant AGENT bundle WORD`.
- **Profiles:** `~/.config/smith/profiles/AGENT`, all of an agent's grants,
  for `smith profile AGENT`.
- **ssh keys:** found by their public half, `~/.ssh/id_ed25519-NAME.pub`,
  `id_rsa-NAME.pub`, `id_NAME.pub` or `NAME.pub`, and used through your own
  ssh agent; the private half never leaves it.
- **Cloud and forge logins:** `~/.aws` for `aws PROFILE`,
  `~/.config/smith/gcp/NAME.json` for `gcp NAME`, `~/.config/gh` for
  `gh true` and `~/.config/glab-cli` for `glab true`.
- **The homeserver's registration secret,** for
  `smith new --registration-secret FILE`: any file you name, holding the
  secret alone or Synapse's `registration_shared_secret` line, readable only
  by you. smith reads it once and keeps no copy.

## Where smith keeps things

- **The programs:** `/usr/lib/smith` from the Debian and Arch packages,
  `/usr/libexec/smith` from the Fedora package, and `/usr/local/lib/smith`
  from the tarball; the `smith` command beside them in the matching `bin`.
- **The services:** set-up writes them to `/etc/systemd/system`, and the ssh
  filter, which runs as you, to `/etc/systemd/user`.
- **The agents' records:** `/var/lib/smith/agents`, with each agent's grants,
  its key holder's encrypted store and its conversation, readable only by
  root and by the agent's own service accounts. `smith remove` deletes an
  agent's record.
- **Claude Code:** `/var/lib/smith/claude-code/VERSION/claude`, downloaded
  when the first agent that runs Claude Code is made, and checked against the
  checksum built into smith. Set-up keeps it at the release that smith uses,
  on a machine that has such an agent.
- **An agent's Claude Code:** the folder `claude` in the agent's record,
  `/var/lib/smith/agents/NAME/claude`, which is yours and which only your
  account can read. Claude Code keeps its settings, plugins, conversations and
  login there.
- **While running:** `/run/smith`, with the root service's socket and each
  box's root folder, made afresh at every start.
- **The group:** `smith`. Its members may use smith's commands; add only
  yourself.

Removing smith with its uninstall script, or with the package manager,
keeps `/etc/smith` and `/var/lib/smith`, so that installing again brings
the agents back; `uninstall.sh --purge` removes them too.
