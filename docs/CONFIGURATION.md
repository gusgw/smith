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

Four more sections may be added by hand; set-up does not ask about them,
and keeps them as they are:

    [backlog]
    messages = 5
    minutes = 60

    [shared]
    messages = 12
    pair = 6
    minutes = 60

    [files]
    max_mb = 25
    keep_days = 7

    [speech]
    endpoint = "https://speech.example.org/v1"
    model = "whisper-1"
    token_file = ""

    [judge]
    endpoint = "https://models.example.org/v1"
    api = "openai"
    model = "small-model"
    token_file = "/etc/smith/judge-token"
    budget_tokens = 1000000
    deadline_seconds = 20

- **backlog.messages** and **backlog.minutes:** when messages have waited
  while an agent was away, smith asks in the room before passing them on if
  more than this many have piled up, or any has waited longer than this
  many minutes. Left out, they are five messages and an hour. They apply
  from each agent's next start.
- **shared.messages**, **shared.pair** and **shared.minutes:** in a room that
  agents share, what the agents may say to each other after one message of
  yours to an agent there: how many messages in all, how many between any two
  agents, and for how many minutes. Left out, they are twelve messages, six,
  and an hour. They apply from each agent's next start. See "A room shared
  between agents" in [GUIDE.md](GUIDE.md).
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
- **judge.model**, with the other settings of `[judge]`: the model that an
  agent's judge asks. A judge records what it would have decided about each of
  the agent's permission requests, and decides none; section 4 of the guide
  describes it. An agent has a judge only once you set it one with
  `smith judge NAME record`, and that command is refused until `judge.model`
  is set. The settings apply from each agent's next start.
  - **judge.endpoint:** the endpoint's address, ending in `/v1`. Left out, it
    is `model.endpoint`. The judge may connect to this endpoint's addresses
    and to nothing else. If you give a name, its addresses are looked up each
    time an agent starts; an address needs no looking up.
  - **judge.api:** `openai`, for the common OpenAI-compatible form, which it
    is if left out, or `anthropic`, for Anthropic's own: smith then posts to
    the endpoint's `/messages` with the key as `x-api-key`.
  - **judge.token_file:** the full path of a file holding the judge's own key,
    readable only by root (`chmod 600`). Empty if the endpoint needs none. It
    may not be `model.token_file` or a file in `/etc/smith/tokens`, which are
    the agents': give the judge a key of its own, with a spending limit where
    your provider offers one. Each agent's judge gets a copy that only it can
    read.
  - **judge.budget_tokens:** how many tokens each agent's judge may use in a
    month, as the endpoint counts them. Left out, a million. When they are
    used up the judge rests until the next month, by the calendar of
    Coordinated Universal Time, and says so once in the agent's room. The
    number is for each agent, so five agents with judges may use five times as
    many.
  - **judge.deadline_seconds:** how long the model has to answer, from 1 to
    300. Left out, 20. A request that is not judged in time is recorded as one
    that the judge would have asked you about.

## Your standing instructions

`/etc/smith/standing.md`, if you make it, is given to every agent that runs
OpenCode or Claude Code at each of its starts; the guide says more. It is
plain text in UTF-8, of at most 64 KiB, and a file itself and not a link. An
OpenCode agent has it at the end of the instructions that smith writes for it.
A Claude Code agent has it in its box as `/etc/claude-code/CLAUDE.md`, which
is where Claude Code reads an organisation's instructions. Claude Code takes a
whole path after an `@` there, as in `@/home/you/agents/coder/notes.md`, for
the name of another file to read. If the file is in the agent's working
folder, it does so without asking, and then the agent can write what is read.
To name a path and have no file read, put it in backquotes.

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
- **Its judge:** `smith judge NAME record` gives the agent a judge, which
  records what it would have decided about each permission request while you
  answer them all as before, and `smith judge NAME off` ends that, each from
  the agent's next start. There is no other setting: a judge decides nothing.
  `smith judge NAME` shows how its verdicts compare with your answers, and
  `smith status` marks an agent that has one.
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
- **`CLAUDE_CODE_DISABLE_CLAUDE_MDS`**, **`CLAUDE_CODE_SIMPLE`** and
  **`CLAUDE_CODE_SAFE_MODE`** are `0`, and only if you have standing
  instructions: with any of them on, Claude Code would not read those. The
  options `--bare` and `--safe-mode`, if you give them, still turn them off.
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
- **An agent's judge:** its record and its count of the month's tokens are in
  the folder `judge` of the agent's record,
  `/var/lib/smith/agents/NAME/judge`, which only the judge's own account and
  root can read; its copy of its key is the file `judge-token` beside that. No
  service file is written for a judge: the root service starts one with its
  agent, as a temporary service named `smith-judge@NAME`, and only for an
  agent that is set to have one.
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
