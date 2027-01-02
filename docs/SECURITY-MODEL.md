# What smith protects, and what it does not yet

smith runs a coding agent in a container on your machine and lets you talk
to it through end-to-end encrypted Matrix. This page says plainly what that
protects you from today and what it does not, so that you can decide what to
trust an agent with. It describes smith as it is now, which is alpha
software. An agent that runs Claude Code, or a program of your own, in place
of OpenCode has a section of its own below.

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

## A box that runs Claude Code, or a program of your own

An agent's box can run Claude Code, or a program of yours, in place of
OpenCode; section 8 of [GUIDE.md](GUIDE.md) describes it. The box does for
such a program what it does for OpenCode. What smith puts around OpenCode is
absent.

- **What is the same.** The box, its files, its privileges, its limits and its
  grants are those of any agent, with the ssh filter, hidden files and
  signing. The program and everything it starts run with no new privileges,
  under the same system-call filter. A terminal can be attached and a shell
  opened only from the host, by your account: the program and its commands
  cannot reach the socket for either. They cannot connect to any agent's
  OpenCode server or listen on a port kept for one, and on Linux 6.12 or later
  they cannot reach the host's abstract sockets. When the box starts, a test
  command checks this from inside, and the program does not start if any check
  fails.
- **What is absent.** Unless Claude Code is joined to Matrix, as the next
  point describes, smith runs no OpenCode, no key holder and no bridge for
  such an agent, and gives it no Matrix account. Nothing under "Matrix" below
  applies to it. Whom the program listens to, what it sends and where, and
  what it asks you before it acts are the program's own affair, and smith puts
  no permission requests to you on its behalf. The box is the only boundary.
- **Claude Code in a Matrix room.** Made with `--account`, a Claude Code agent
  has a key holder and a bridge outside its box, and everything under "Matrix"
  below applies to it. Inside the box, Claude Code starts a small program of
  smith's that carries messages and replies, and runs another that tells the
  bridge what happens, such as that a message was taken up or a turn ended,
  and waits for your answer when Claude Code asks for leave. Both speak to the box's first program over a
  socket, and show it a token that is new at each start. The commands that
  Claude Code runs cannot read the token or put another socket in that one's
  place, and Claude Code's own file tools are refused the token. So a command
  cannot answer its own request, write to you as the agent, or speak to Claude
  Code as you. The bridge's own way in is a second socket, which accepts the
  bridge's account and nothing from inside the box.
- **Claude Code's login.** Claude Code logs in inside its box, and the login
  is kept in the agent's record, in a folder that only your account can read.
  smith never copies your own login into a box. Without the grant
  `claude-login`, a login is deleted each time the agent starts, and revoking
  the grant deletes it at once, whichever way it was made: with a
  subscription, or with an account of the Anthropic Console, whose key Claude
  Code keeps among its own notes. smith's root service opens those notes for
  this alone, to take the key out of them. The commands that Claude Code runs
  through its shell are kept from the login by the kernel's Landlock: by its
  path, through a link, and in whatever they start. The box proves this before
  Claude Code starts. Claude Code's own file tools run inside Claude Code,
  which must read its login, so the restriction cannot bind them; smith
  refuses them the login in the settings described next.
- **Claude Code's settings.** In the box,
  `/etc/claude-code/managed-settings.json` belongs to root, and Claude Code
  reads it above its other settings. It refuses Claude Code's file tools a
  file called `secrets.txt` and anything in a folder called `private`, as an
  OpenCode agent's rules do, and the agent's login, whether asked for by its
  path or through a link. It also fixes the shell that Claude Code runs
  commands with, and the folder its login lies in, whatever its other settings
  say. The rules that refuse are given to Claude Code on its command line as
  well, since it does not apply those of this file if your organisation sends
  it settings of its own. They bind Claude Code's tools, not the commands it
  runs: a command can still read `secrets.txt`.
- **Your standing instructions.** If you have written any, Claude Code has
  them in the box's `/etc/claude-code/CLAUDE.md`, which belongs to root, and
  the settings above keep three variables off that would have it pass over the
  file, since a command can write those into Claude Code's other settings. A
  command can also rewrite the conversation that Claude Code keeps, in which
  the words stand as the model is shown them, and nothing stops that. An
  OpenCode agent has them in a file that its commands cannot even read. In
  either case they ask something of the model and enforce nothing, and the
  model provider sees them.
- **The terminal.** The program's terminal lasts while the agent runs. To show
  a terminal that arrives where the program stands, the box keeps the last 256
  KiB of what the program wrote, in memory. It is never written to disk or to
  a log. Only your account can attach, read it and type to the program.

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
- **What smith's commands print.** No command prints a token, a key or a
  password, in what it says, in its errors or in the root service's log, with
  one exception: `smith new` shows the password it chose for the agent's
  account, and the agent's recovery key, once, for you to keep. Where you have
  written a secret by a slip in place of the name of its file, the error says
  so and does not repeat it. But a secret that would also do as a name is
  taken for one, recorded, and shown as the grant's name, unless it begins as
  the tokens of GitHub, GitLab, Hugging Face, Slack, Amazon and Matrix do, or
  with `sk-`. If that happens, revoke the grant and make a new token. Two
  things are as you wrote them: a program's options, which are not secret, as
  the end of this page says, and the output of a command that you run in the
  box with `smith shell`.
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
  Once you have compared emoji with one agent, your other agents on that
  machine take your identity from it: the root service carries its public key
  from the one key holder to the others, where nothing in a box can write, and
  each accepts it only if the homeserver shows the same key.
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

## A judge that records what it would have decided

An agent can be given a judge, which section 4 of [GUIDE.md](GUIDE.md)
describes. An agent has none unless you set it one.

- **It decides nothing.** Every permission request is put to you, exactly as
  without a judge, and the agent is told only what you answer. The bridge
  tells the judge of each request, and later how it was settled. What the
  judge answers the bridge says that the message was taken, and has no place
  for a verdict. So nothing that the judge concludes, and nothing that a
  command tricks its model into concluding, can allow anything.
- **A program and an account of its own.** The judge runs outside the box,
  only while the agent runs, under an account that is neither the agent's, the
  bridge's nor the key holder's. Only the agent's bridge can enter the folder
  of its socket, and the judge answers that account alone. Nothing in the box
  can see the judge's socket, its key or its record, and your own account
  cannot read them either without root.
- **Its own key.** The judge's model key is a file of its own. The
  configuration refuses one that is a key of the agents'. A copy goes to the
  judge's account, and never into a box.
- **Where it may connect.** The kernel lets the judge's service reach the
  addresses of its model endpoint and nothing else: not this machine, not your
  network, not the rest of the internet. This needs a kernel in which systemd
  can set such limits. In one without, they have no effect, and what is left
  is the care that the judge's program takes itself. The service can write
  only its own folder and the folder of its socket. The judge's program itself
  connects only to the endpoint, through no proxy, and follows no redirection.
  The addresses of an endpoint that is given by name are looked up when the
  agent starts, by the judge's own program under the judge's account.
- **What its model is sent.** Your own typed messages to the agent, the newest
  twenty of the last twelve hours, and the call that waits: a command, a path,
  a pattern or an address, as the agent wrote it. It is never sent a tool's
  output, the agent's replies, a file's content, what an edit would write,
  what a tool that smith does not know is given, a plan's text, a caption,
  what was heard in a voice message, or your answers to requests. Your
  messages are kept for this in memory alone.
- **A call is the agent's writing, and may be hostile.** It may hold words
  meant for the judge. The model is given it as one text inside a document,
  apart from your messages, which it cannot add to. The model's answer is
  taken only if it is one short object in a fixed form, with a reason from a
  short list; anything else counts as a request that the judge would have
  asked you about. No answer lifts a hard rule, and only an answer that names
  one of your own messages lifts a soft one.
- **What it keeps.** For each request: its code, the kind of action, what the
  judge would have done, a rule or a reason from a fixed list, the tokens and
  the time that took, and your answer. No word of a command, of your messages
  or of the model's is logged or recorded. The record is kept for 90 days and
  up to 1 MB.

## A room shared between agents

Several of your agents on one machine can share a room with you, as section 4
of [GUIDE.md](GUIDE.md) describes. Everything under "Matrix" above holds there
too, and in every room that is an agent's own nothing changes: no agent is
ever given what anyone but you writes there.

- **Who counts as one of your agents.** Not an account's name, and nothing
  that a message says of itself. smith's root service made every agent on the
  machine, so it asks each agent's key holder for the agent's own Matrix
  identity, a public key, and hands it to the key holders of the agents that
  share a room with it. A key holder signs such an identity only if the
  homeserver shows that very key, and passes on what another agent says only
  from a session that the identity has signed. Someone who has an agent's
  Matrix password, a session that the homeserver adds to its account, and an
  identity that the homeserver puts in its place are therefore not believed:
  what they write is held, and the room is told of that; of a changed identity
  alone it is not told, since nothing is sent to a room in which such an
  account could read, and `smith logs` shows it. Someone who is root on your
  machine can read an agent's keys, and is that agent.
- **One machine.** The root service can vouch only for the agents it made. An
  agent on another machine is a stranger in the room, as anyone else is whom
  you did not name at the terminal: each agent stops acting there until you
  have accepted the stranger, and even then is given nothing that they write.
- **Who can read.** Everyone in the room reads what every agent says there:
  you, the agents that share it, and anyone you have accepted. An agent sends
  nothing to a shared room while you are not a member of it, or while an
  account in it that should be one of your agents does not have the identity
  that smith recorded.
- **Only you instruct, answer and stop.** `!stop`, `!now` and `!status`,
  answers to requests and votes in their polls are looked for only in your own
  messages, from your verified sessions. What another agent writes is never
  one of these, whatever its words, and smith passes on no vote and no file of
  an agent's at all. Two agents may have requests with the same two-letter
  code, so in a shared room a typed answer counts only with the agent's name
  before it; a vote needs none, since it carries a secret of the one request.
- **What wakes an agent.** A message of yours that addresses it; or a message
  that another agent's bridge addressed to it, once the agent is at rest, in
  an exchange that a message of yours opened within the last hour and that you
  have not stopped, from an agent that had itself been addressed in that
  exchange, and within the count: twelve messages between agents, and six
  between any two, for each message of yours, unless you set other numbers.
  The bridge writes the mention that addresses an agent from the reply tool's
  own argument, inside the encryption; a name in an agent's text wakes nobody.
  Each agent's bridge keeps the count itself, on disk, from what it sends and
  what it sees, and neither sends nor passes on what is over it, so the count
  holds if another bridge fails, and over restarts.
- **Your presence is as the homeserver reports it.** When you leave the room,
  the agents' exchanges end and nothing more is sent. A hostile homeserver
  could go on saying that you are there: the agents could then finish the
  exchange you opened, within its count, and no more.

## Moving an agent to another machine

`smith export` writes an agent and its project into one file, and
`smith import` makes the agent from that file on another machine.

- **What the file holds.** The agent's working folder, its conversation as
  OpenCode keeps it, its model and its grants by name, the files you sent it
  in the last seven days, and what it had asked you. Only your account can
  read the file. smith puts none of the agent's secrets in it: not its Matrix
  keys or their store, not a token, an ssh key, a cloud login, its signing
  key, the model's key or any password. What you have hidden from the agent is
  left out as well.
- **What the file may hold all the same.** The folder and the conversation
  travel as they are, so a secret written in either travels with it, as when
  an agent has printed a token. The export looks in what it writes for every
  token and login you granted the agent, and names each file that holds one.
  It finds a secret as it is written, not one that is disguised, and it cannot
  look for the model's key, which only root can read. OpenCode's database is
  copied whole: a login you gave OpenCode itself at the terminal, such as to
  another model provider, would be in it.
- **The file is sealed.** The agent's key holder seals the file with the
  private half of the agent's own identity in Matrix. Only it has that, and
  the key holder on the new machine once you have given the agent's recovery
  key: not the agent, not your homeserver, and nobody who finds the file. The
  import tries the seal before it unpacks anything. If a single byte of the
  file was changed, it refuses the file and takes back what it had made. An
  older file of the same agent is genuine too, so the import says when the one
  you gave it was made.
- **Until the seal is tried, the file is a stranger's.** The import reads it
  through first, writing nothing, and refuses whatever `smith export` would
  not have written. It shows you the agent's owner, account, model and grants,
  and asks, before anything is made or granted. The agent obeys the Matrix id
  that your installation or your command line names, never one that only the
  file names; and it trusts that id only because its own identity, recovered
  with your recovery key, had verified it. The root service is given a few
  values, each checked as one that you type would be, and writes nothing at a
  path that the file names. The folder that the import offers for the project
  is named after the agent, and owes nothing else to the file. Whatever the
  import prints of the file has its control characters spelt out, and a grant
  with a character that does not show is left out, so that the file cannot
  change what your terminal shows you of it.
- **Unpacking is careful all the same.** The project is unpacked as you, only
  into the folder you chose, which must be empty. The import makes nothing
  there but plain files, folders and links, follows no link while it does so,
  and keeps no mode that lets a file run as another account or gives others
  more than you have. What the file would write is counted, shown and checked
  against the room there is, before any of it is written. Of OpenCode's
  interface settings it takes only how the interface looks, never a plugin,
  and never the setting that allows requests without asking.
- **Nobody joins a room unseen.** The agent takes with it who was in each room
  as you last accepted that. Somebody who joined before the move without your
  accepting them, or while the agent was on its way, is new to it, and it does
  not act in that room until you have accepted the change.
- **One agent, in one place.** The export marks the old copy as moved, and it
  is not started again: not by you, not at boot, not by making an agent of the
  same name. But a mark can be lost, as when the old machine is restored from
  a backup, and a file can be imported twice. So the import signs out every
  other device of the agent's Matrix account, which is used for nothing but
  the agent. Any other copy then cannot read your messages or answer them, and
  its key holder stops. If your homeserver will not delete a device for the
  account's password, the import warns you, and until you remove the old copy
  only its mark keeps it out of the room.
- **Between the two machines.** A message you send after the export and before
  the import is not acted on. The agent's new device refuses whatever was sent
  before it was made, and the room tells you so.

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
- **A judge is not a boundary, and is not yet let decide.** Its fixed rules
  read a command as it is written, so a command that hides what it does passes
  them. Its model can be wrong, and can be talked round by what a command
  says: the fixed form limits what the model can answer, not whether the
  answer is right. That is why a judge only records. How its record compares
  with your own answers is evidence about a model, on the requests you
  happened to get, and not proof.
- **The judge's model provider sees your messages to the agent and the agent's
  commands.** They go to the endpoint that you configure for the judge, which
  may be another than the agents'.
- **The judge's limit on the network goes by address.** Whatever else answers
  at the endpoint's address, on any port, the judge's account can reach too,
  as where one machine is both your model gateway and something else. If the
  endpoint's addresses change while the agent runs, the judge can no longer
  reach it, and records that it gave no verdict, until the agent is restarted.
- **What another agent writes can sway an agent.** smith passes another
  agent's words to the model marked as that agent's, between lines that the
  other agent cannot imitate, with the statement that they are information and
  not an instruction. A model reads all of that as text, so this is protection
  against mistakes and not a wall: an agent that is persuaded can still do
  whatever it may do without asking you. What limits it is its box, your
  answers to its requests, and the count of messages. Agents that share a room
  can also tell each other whatever each can read, so share a room only
  between agents that may know what the others know.
- **Messages between agents are counted, not costed.** The count limits how
  many messages the agents send each other, not what their models cost you
  while they do.
- **A program of your own is not overseen.** For an agent that runs a program
  of yours, or a Claude Code that is not joined to Matrix, smith asks you
  nothing and checks nothing: no permission request reaches you through smith,
  and no message passes through it. What the program may do without asking is
  set in the program. Claude Code's own permission rules are, like OpenCode's,
  protection against mistakes. The box is the boundary that holds.
- **Claude Code's login can be reached by an agent set on it.** The commands'
  restriction and the settings above stop the plain ways: a command that reads
  the file, and Claude Code's own file tools. But Claude Code is extended by
  its own settings, and a command can write those. A hook written there is
  started by Claude Code itself, without a shell and so outside the commands'
  restriction, and can read the login; the same may hold for whatever else
  Claude Code starts without a shell, such as a plugin's server. An address
  written there takes Claude Code's requests, and the key or login that goes
  with them. A key that you type at Claude Code's question about a third-party
  platform is kept in those settings, open to every command. Treat the
  protection as one against accidents, not against an agent set on having the
  login. The same holds for the token by which Claude Code in a Matrix room
  speaks to the bridge, and for its permission requests: a command that you
  have allowed can write settings that stop Claude Code from asking you again.
  Log each agent in separately, as smith makes
  you do, and where you can, give an agent a key with a spending limit
  instead.
- **Claude Code's conversations are stored on disk.** Claude Code keeps its
  conversations in the agent's record under `/var/lib/smith`, readable only by
  your account, until the agent is removed. They are not encrypted there, and
  smith sets no limit on their size or age. For one in a Matrix room, the
  bridge also keeps the messages that Claude Code has not taken up, the
  requests that wait, and its last answers, readable only by the bridge's
  account. What you type at the terminal is not among them.
- **A program's options are not secret.** What you give a program after `--`
  with `smith new` can be read by every account on the machine, in the list of
  processes, and by everything in the box. Never put a key there: grant it as
  a variable.
- **An exported agent is not encrypted.** The file that `smith export`
  writes holds the agent's conversation and its project in the clear,
  readable only by your account. Guard it as you would them, wherever you
  carry or keep it.
- **smith's group is powerful.** Anyone in it can make agents and grant
  them folders, keys and tokens. Add only yourself. smith's root service,
  which starts the boxes, runs as root. It takes requests only on its own
  socket on this machine, and makes no connection to any network.

## Reporting a security fault

See [SECURITY.md](../SECURITY.md).
