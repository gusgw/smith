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
  with `smith attach` and a shell you open with `smith shell`, runs with no
  new privileges, under a system-call filter that refuses mounting, rebooting,
  loading kernel modules and the like, with a short list of socket families,
  and with no devices but terminals.
- **The card, the display and perf.** A box has no graphics card, no display
  and no clipboard, and cannot use `perf`, unless you grant each. With the
  display it can read your clipboard and talk to your desktop; with the card,
  use all of it alongside everything else; with perf, reach the kernel's
  performance counters, which have had their share of faults.
- **Limits.** You can cap the box's memory and processor time with grants.
- **What the agent's commands cannot reach.** Every command the agent runs
  is restricted by the kernel's Landlock feature, and nothing it starts can
  lift the restriction. A command cannot read OpenCode's password, its
  settings, its standing instructions, its database or the model key, and
  cannot make or change anything in OpenCode's folders. It cannot read
  another process's memory or start-up environment, and cannot connect to
  any agent's OpenCode server, or listen on a port kept for another agent's.
  On Linux 6.12 or later, it also cannot reach
  the host's abstract sockets, a kind of local socket that the box would
  otherwise share with the host; on older kernels, such as Ubuntu 24.04's
  6.8, it can.
  Folder names can still be listed. OpenCode itself cannot read the
  password file, which it is given at start. A shell you open with
  `smith shell` is restricted exactly as the agent's commands are. A
  terminal or a shell can be opened only from the host, never from inside
  the box. When the box starts, a
  test command checks all of this from inside, and the agent does not start
  if any check fails. `smith doctor` checks that the kernel's Landlock is
  version 4 or later (Linux 6.7).
- **Who answers for OpenCode.** OpenCode can serve only on a network port of
  the machine itself, and while it is stopped any program on the machine
  could listen there in its place. So nothing of smith's speaks to that port
  directly. The program in the box that starts OpenCode passes on the
  messages from your room, and what you type in an attached terminal, and it
  does so only while the OpenCode it started holds the port itself. The part
  of smith that carries your messages reaches it through a socket that no
  other account can use. In releases up to 0.2.15 another program on the
  machine, or a command in another agent's box, could take the port of a
  stopped agent, and would then have been given OpenCode's password and your
  messages.
- **The terminal you attach.** `smith attach` runs OpenCode's own interface
  in the box. The interface is not restricted as the agent's commands are,
  and it holds OpenCode's password, because it must reach OpenCode's server.
  OpenCode's interface loads plugins, which are code, from the folder it
  runs in, so smith does not run it in the agent's working folder: it runs
  in an empty folder of its own and keeps its preferences in another, and
  neither the agent's commands nor OpenCode's server and tools can write
  either. A plugin or theme that an agent puts in its working folder is
  therefore never loaded. Releases before 0.2.11 ran the interface in the
  working folder, where an agent could plant a plugin that ran, with
  OpenCode's password, when you attached.
- **A side effect.** Because each command is restricted on its own, a
  command cannot trace or debug a process that an earlier command started,
  for example with `strace -p` or `gdb -p`, and cannot read its environment.

## Keys and secrets

- **ssh keys.** The private half of a key never enters the box. The agent
  asks its own ssh filter, which signs only with the keys you have granted
  that agent, never signs a git commit or tag with any of them, and logs
  every signature and refusal. A key your ssh agent holds locked is refused,
  never prompted for.
- **Hidden files.** A file or folder you hide inside a granted folder is
  covered in the box by an empty one that nothing there can open, OpenCode
  included. A copy of it elsewhere, or a version in git's history, is not.
- **Signing commits.** An agent signs commits only with a sign grant, and
  only with a key of its own, made for it and kept in its record outside the
  box. Its ssh filter holds the key and signs with it git's commits and tags
  and nothing else; a revoke stops it at once.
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
  messages, acts on nothing and says nothing in the room, until you look at
  the change at the terminal.
- **Who can read.** The agent sends only to a room that is encrypted, whose
  members are the ones you accepted, and only while your identity is the one
  you confirmed by emoji. If any of these cannot be checked, it does not
  send. A hostile homeserver that adds a member in the instant between the
  check and the sending could read that one message; the next is stopped.
- **Answers by poll.** A vote in a request's poll counts only if it comes from
  one of your verified sessions, encrypted, as a message must. Matrix leaves
  outside the encryption the link from a vote to its poll, so smith never
  reads it: each choice carries a secret of that request's own, 32 random
  hexadecimal digits that nobody types and the homeserver never sees, and the
  vote's encrypted content must name it. A forged poll cannot guess it, and a
  vote can answer only the request whose poll offered it. A reaction, which
  carries its answer outside the encryption, never counts.
- **What the homeserver sees.** The homeserver cannot read the messages, but
  it sees who talks to whom, when, and how much. smith is tested against a
  homeserver that drops, delays, repeats and alters messages.
- **Files.** A file you send is fetched by the key holder, which stops at a
  limit on size, checks the bytes against the hash in your encrypted
  message, and decrypts them; a file that is too large, was not encrypted,
  or is not the one your message vouches for is refused, and you are told.
  The agent gets the file in a read-only inbox, under a plain name of
  smith's making, and never the file's key. A caption is never taken as a
  command or an answer.
- **Files from the agent.** The agent can send you a file only from its
  outbox, a folder of its box. smith reads it there as another account,
  follows no link out of it, and sends it only to a room you have granted.
  It refuses a file over the size limit, more than 20 in an hour, and one
  that holds a secret you granted that agent: a token, the secret part of a
  cloud login, a gh or glab token, or the model key. That last check
  catches a secret sent by mistake, not one hidden on purpose: it looks for
  the secret as it is written, and an agent could encode it.
- **Voice.** What a speech-to-text service hears in a voice message goes to
  the agent as words, and is shown to you, but is never taken as a command
  or an answer: a request cannot be approved by voice.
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
  goes to the model endpoint you configure. In the same way, each voice
  message goes, decrypted, to the speech-to-text service you configure, if
  you configure one.
- **The conversation is stored on disk.** OpenCode keeps the agent's
  conversation, including the text of your messages, in the agent's record
  under `/var/lib/smith`, readable only by your account, until the agent is
  removed. It is not encrypted there. Messages that waited while the agent
  was away, and that smith asks you about before passing them on, are kept
  there too, readable only by the bridge's account, for a day at most. Files
  you send are kept there decrypted, for the agent to read, for seven days.
- **smith's group is powerful.** Anyone in it can make agents and grant
  them folders, keys and tokens. Add only yourself. smith's root service,
  which starts the boxes, runs as root.

## Reporting a security fault

See [SECURITY.md](../SECURITY.md).
