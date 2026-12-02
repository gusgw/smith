# What smith protects, and what it does not yet

smith runs a coding agent in a container on your machine and lets you talk
to it through end-to-end encrypted Matrix. This page says plainly what that
protects you from today and what it does not, so that you can decide what to
trust an agent with. It describes smith as it is now, which is alpha
software.

## The agent's box

Each agent runs in its own systemd-nspawn container, called its box, as your
own user id inside a user namespace.

- **Files.** The box sees its working folder, the folders you grant, and the
  host's `/usr` read-only. It sees none of your other files. The rest of its
  root folder is made afresh at every start.
- **Privileges.** Every process in the box, including a terminal you attach
  with `smith attach`, runs with no new privileges, under a system-call
  filter that refuses mounting, rebooting, loading kernel modules and the
  like, with a short list of socket families, and with no devices but
  terminals.
- **Limits.** You can cap the box's memory and processor time with grants.
- **What the agent's commands cannot reach.** Every command the agent runs
  is restricted by the kernel's Landlock feature, and nothing it starts can
  lift the restriction. A command cannot read OpenCode's password, its
  settings, its standing instructions, its database or the model key, and
  cannot make or change anything in OpenCode's folders. It cannot read
  another process's memory or start-up environment, and cannot connect to
  any agent's OpenCode server. On Linux 6.12 or later, it also cannot reach
  the host's abstract sockets, a kind of local socket that the box would
  otherwise share with the host; on older kernels, such as Ubuntu 24.04's
  6.8, it can.
  Folder names can still be listed. OpenCode itself cannot read the
  password file, which it is given at start. A terminal can be attached
  only from the host, never from inside the box. When the box starts, a
  test command checks all of this from inside, and the agent does not start
  if any check fails. `smith doctor` checks that the kernel's Landlock is
  version 4 or later (Linux 6.7).
- **A side effect.** Because each command is restricted on its own, a
  command cannot trace or debug a process that an earlier command started,
  for example with `strace -p` or `gdb -p`, and cannot read its environment.

## Keys and secrets

- **ssh keys.** The private half of a key never enters the box. The agent
  asks its own ssh filter, which signs only with the keys you have granted
  that agent, refuses to sign git commits, and logs every signature and
  refusal. A key your ssh agent holds locked is refused, never prompted for.
- **Tokens.** A token you grant is a file the box can read but not change.
  `smith creds` shows what an agent holds and whether each grant is in
  order, and never shows a value.
- **Grants are made only at the terminal**, by members of smith's group.
  Nothing the agent writes, and nothing sent in Matrix, can grant anything.

## Matrix

- **Encryption.** Messages between you and the agent are end-to-end
  encrypted. The agent's Matrix keys are held by its key holder, a program
  that runs outside the box under an account of its own, with its store
  encrypted. The agent never sees a key.
- **Who is listened to.** The agent acts only on messages from your own
  verified sessions. If someone joins the room, the room's settings or
  anyone's power change, or you reset your identity, the agent holds your
  messages and acts on nothing until you look at the change at the terminal.
- **What the homeserver sees.** The homeserver cannot read the messages, but
  it sees who talks to whom, when, and how much. smith is tested against a
  homeserver that drops, delays, repeats and alters messages.
- **Logs.** smith's logs never contain the text of your messages or the
  agent's replies.

## What is not protected yet

- **An approval is oversight, not enforcement.** When the agent asks
  permission in the room, your answer is passed to OpenCode, the program
  that runs the agent inside the box. The agent's commands can no longer
  reach OpenCode's password or files. But OpenCode's own file tools, which
  read and edit files for the agent, run inside OpenCode with its access, and
  they follow links: a link the agent makes in its folder could let them
  change OpenCode's database, where its rules are kept, or reach OpenCode's
  own start-up environment, which holds its password; OpenCode's tools
  refuse to show that only because it is a binary file. Nothing in the box
  could use the password, since no OpenCode server can be reached from
  inside. Treat a request in
  the room as protection against mistakes, not against an agent set on
  doing something. The box is the boundary that holds.
- **The agent acts without asking by default.** It reads, edits and runs
  commands in its box without asking you. Only a short list of commands that
  could do great harm, such as a force push, asks first. Rules that keep the
  agent's file tools away from files called `secrets.txt` and folders called
  `private/` do not stop a shell command from reading them.
- **The network is open.** The box shares the host's network, so the agent
  can reach whatever your machine can, on your local network and on the
  internet.
- **The agent's file tools can read its model key.** The key for the
  language model is a file in the box. The agent's commands cannot read it,
  and its file tools are refused the file by name, but OpenCode needs the
  key, so they could reach it through a link. Give each agent its own key,
  with a spending limit.
- **The model provider sees what the agent sees.** Everything the agent
  sends to the model, which includes your messages and the files it reads,
  goes to the model endpoint you configure.
- **The conversation is stored on disk.** OpenCode keeps the agent's
  conversation, including the text of your messages, in the agent's record
  under `/var/lib/smith`, readable only by your account, until the agent is
  removed. It is not encrypted there.
- **smith's group is powerful.** Anyone in it can make agents and grant
  them folders, keys and tokens. Add only yourself. smith's root service,
  which starts the boxes, runs as root.

## Reporting a security fault

See [SECURITY.md](../SECURITY.md).
