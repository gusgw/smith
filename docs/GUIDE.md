# Installing smith and making an agent

This guide takes you from a bare machine to an agent that answers you in
Element, and then covers everyday use. Every command is given in full. Where a
command shows something, the guide says what you should see.

smith runs each agent in its own container, called a box, on your machine. You
talk to the agent from Element, on a computer or a phone, through an
end-to-end encrypted Matrix room. The agent can use only the folders, keys and
tokens you grant it, and you grant them only at the machine's terminal.

## What you need

- **A Linux machine on 64-bit Intel or AMD** (x86-64), running systemd 254 or
  later, with `systemd-nspawn`. On Debian, Ubuntu and Fedora, `systemd-nspawn`
  comes in the package `systemd-container`; on Arch Linux it comes with
  systemd. `systemctl --version` shows systemd's version on its first line.
- **Linux 6.7 or later**, for the kernel's Landlock feature, with which smith
  keeps each agent's commands away from what they do not need. `uname -r`
  shows the kernel's version; Debian 13, Ubuntu 24.04, Fedora and Arch all
  have a new enough one. Set-up checks this, and says so if it is missing.
- **sudo** on that machine, because smith runs a service as root to build the
  boxes.
- **Your own Matrix account**, which you use in Element. Your Element sessions
  must be verified, which Element asks you to do when you first log in on each
  device. The agent refuses messages from a session you have not verified.
- **A new Matrix account for each agent**, with a password. Never give an
  agent an account that a person or another program uses.
- **A model endpoint**: an address ending in `/v1` that speaks the
  OpenAI-compatible interface, the name of a model there that can call tools,
  and the endpoint's token if it needs one.
- **Access to GitHub during set-up**, from which smith downloads one fixed
  version of OpenCode, the program that runs inside each box, and checks it.

## 1. Install smith

Do these steps on the machine where the agents will run, in a terminal, as
yourself.

1. From the releases page of smith's repository, download the package
   `smith-VERSION-linux-x86_64.tar.gz` and the file beside it,
   `smith-VERSION-linux-x86_64.tar.gz.sha256`, into one folder, and change to
   that folder. VERSION is the release you chose.
2. Check the package:

       sha256sum -c smith-*-linux-x86_64.tar.gz.sha256

   You should see the package's name followed by `OK`.
3. Unpack it and change to its folder:

       tar -xzf smith-*-linux-x86_64.tar.gz
       cd smith-*-linux-x86_64

4. Install the programs:

       sudo ./install.sh

   You should see six lines beginning `installed /usr/local/lib/smith/`, then
   `Now run: sudo smith setup`.

To build smith from its source instead, you need Go, Rust, Zig and
`cargo-zigbuild`; `make build` builds it, and `sudo make install` installs
it. Then carry on from section 2.

### On Debian, Ubuntu and Fedora

From the releases page, download the package for your system and the
`.sha256` file beside it: `smith_VERSION-1_amd64.deb` for Debian 13 or Ubuntu
24.04 and later, or `smith-VERSION-1.x86_64.rpm` for Fedora. Check it with
`sha256sum -c` as in step 2 above, then install it with the system's own tool,
which also installs systemd-nspawn:

    sudo apt install ./smith_VERSION-1_amd64.deb
    sudo dnf install ./smith-VERSION-1.x86_64.rpm

The first is for Debian and Ubuntu, the second for Fedora. It should say
`Now run: sudo smith setup`; carry on from section 2. To upgrade, install the
newer package in the same way, which runs set-up again with your answers.
`sudo apt remove smith` or `sudo dnf remove smith` stops every agent and
removes the programs and services, keeping the agents' records and the
configuration. To remove those as well, first run `sudo
/usr/lib/smith/uninstall.sh --purge --keep-programs`; on Fedora the programs
are in `/usr/libexec/smith` instead, where SELinux treats them as programs.

### On Arch Linux

On Arch Linux you can instead build smith as a package, so that pacman knows
about it. You need `git` and the `base-devel` group; makepkg installs the
other tools it builds with, which are Go, Rust and CMake.

1. Clone smith's repository, and change to the package's folder in it:

       git clone REPOSITORY smith
       cd smith/packaging/arch

   REPOSITORY is the address of smith's repository.
2. Build and install the package:

       makepkg -si

   You are asked for your password to install the build tools, and again to
   install smith. The build takes a few minutes; on a machine with only 4
   GB of memory, it needs some swap as well. Afterwards, `smith --version`
   should name the version. On a first installation, pacman shows `Now run:
   sudo smith setup` among its last lines; if smith was set up before, the
   package runs set-up again with its old answers instead.

Use makepkg here, not `yay -B`: yay treats the folder as its own copy of a
package's recipe, so it resets the clone and merges into it, which throws
away changes you have not committed. The package is built from the commit
checked out in the clone, so changes you have not committed are left out. It
puts the programs in `/usr/lib/smith` and the command at `/usr/bin/smith`. If
you installed smith from a release package before, first remove those
programs with `sudo ./uninstall.sh` in that package's folder; your agents and
configuration are kept.

### With GNU Guix

On a distribution that runs systemd and also has GNU Guix, you can instead
install smith into your Guix profile. Guix System does not run systemd, so
smith cannot run there. This is tested on Ubuntu 24.04 with the Guix that
Ubuntu packages, version 1.4.0.

1. Download, check and unpack the release package, as in steps 1 to 3 above.
2. In the package's folder, install it into your profile:

       guix package -f guix.scm

   This installs the release's own programs, unchanged. If it is the first
   thing in your Guix profile, the terminal you are in does not find `smith`
   yet. Log in again, or run the two lines Guix prints after installing,
   which put the profile on that terminal's search path. `command -v smith`
   then prints where it is.
3. `sudo` does not look in your Guix profile, so in section 2 give set-up's
   full path, in place of `sudo smith setup`:

       sudo "$(command -v smith)" setup

   Every other command in this guide runs as yourself, and works as written.

Set-up makes the programs a root for Guix's garbage collector, so that
`guix gc` never removes the programs smith's services run, even after you
delete old generations of your profile.

## 2. Set it up

1. Run the set-up:

       sudo smith setup

   It asks five questions. Type each answer and press Enter.

   | Question                       | What to answer                         |
   |--------------------------------|----------------------------------------|
   | The Matrix homeserver's        | The address Element uses, such as      |
   | address                        | `https://matrix.example.org`. Element  |
   |                                | shows it under Settings, Help & About. |
   |                                |                                        |
   | Your Matrix id                 | Your own account, such as              |
   |                                | `@you:example.org`. You are the owner  |
   |                                | of every agent made here.              |
   |                                |                                        |
   | The model endpoint             | The address ending in `/v1`.           |
   |                                |                                        |
   | A default model                | Press Enter for none: each agent then  |
   |                                | names its own. Otherwise,  |
   |                                | the name the endpoint gives a model,   |
   |                                | for agents made without one.           |
   |                                |                                        |
   | A file holding the endpoint's  | Press Enter if the endpoint needs no   |
   | token                          | token. Otherwise give the full path of |
   |                                | a file holding only the token, which   |
   |                                | only root can read (`chmod 600`).      |

   smith then downloads OpenCode and starts its service. You should see
   `All checks passed.` and the place of its configuration file,
   `/etc/smith/smith.toml`. To change an answer later, run `sudo smith setup`
   again; it shows each existing answer in brackets, and Enter keeps it.
   [CONFIGURATION.md](CONFIGURATION.md) describes every setting.
2. If set-up tells you to join the group `smith`, do so:

       sudo usermod -aG smith $USER

   Members of this group may use smith's commands, so add only yourself.
3. Log out and log in again, so that the new group takes effect. On a desktop,
   log out of the whole desktop session; over ssh, disconnect and connect
   again. Then check:

       smith status

   You should see no error, and no agents yet.

## 3. Make an agent

1. **Make the agent's Matrix account**, or let smith make it. If your
   homeserver is Synapse and you can read its registration secret, the
   `registration_shared_secret` line in its `homeserver.yaml`, copy that line
   into a file only you can read, such as
   `~/.config/smith/registration-secret`, and add `--registration-secret` with
   that file to `smith new` in step 4. smith then makes the account, chooses
   its password and shows it once, and keeps nothing of the secret. Otherwise,
   make the account yourself, with a password: on many homeservers you can
   register a new account in Element; on one you run yourself, its
   administrator makes it. Keep the password to hand for a minute; smith uses
   it once and does not keep it.
2. **Choose the agent's name.** It is used only on this machine: up to 20
   lower-case letters, digits and hyphens, beginning with a letter, such as
   `helper`.
3. **Make the agent's working folder.** The agent sees this folder at the
   same place inside its box, and none of your other files unless you grant
   them:

       mkdir -p ~/agents/helper

4. **Run `smith new`**, with the agent's name, folder and account:

       smith new helper --folder ~/agents/helper --account @helper:example.org \
           --model team-a/devstral

   The model is the agent's own, by the name the endpoint gives it. Through a
   gateway that names models by project, such as `team-a/devstral` for project
   `team-a`, it also decides which project pays. `smith model helper` shows
   it, and `smith model helper NAME` changes it from the agent's next start,
   such as after `smith restart helper`.

   It works through five numbered steps, and tells you what it is doing at
   each.

   - **Step 1** makes the agent's record and the system accounts its services
     run under.
   - **Step 2** asks for the agent's Matrix password, which is not shown as
     you type; with `--registration-secret`, it makes the account instead and
     shows the password it chose. It logs the agent in and sets up its
     encryption, then shows the agent's **recovery key** once. Copy the key,
     and any password it showed, into your password manager. smith keeps no
     copy; the key is needed only if the agent's encryption store is ever
     lost.
   - **Step 3** waits for you to start a direct chat with the agent. It must
     be a direct chat, because Element sends its request to verify the agent
     there in step 4. In Element on a computer, choose the **+** beside the
     list of rooms, then **Start new chat**, type the agent's Matrix id, such
     as `@helper:example.org`, and choose **Go**. If Element waits for a first
     message before it invites the agent, send one, such as `hello`; the
     agent does not see it. At the terminal, smith asks
     `Grant the room !…? [y/N]`. Type `y` and press Enter.
   - **Step 4** has you and the agent compare emoji, so that each trusts the
     other. In Element, open your direct chat with the agent from step 3 and
     click the agent's name at the top of the chat. In the panel that opens,
     choose **People** if it is shown, then the agent; then choose **Verify**,
     then **Verify by emoji**. Element shows seven emoji with their names, and
     the terminal shows the agent's seven. If they are the same, in the same
     order, choose **They match** in Element and type `yes` at the terminal.
     If they differ, choose **They don't match** and type `no`; nothing is
     trusted, and you can try again by running the same `smith new` command.
   - **Step 5** starts the agent. You should see
     `helper is ready. Say hello in the room; it should answer.`

5. **Say hello in the room.** The agent should answer within a few seconds.

If `smith new` stops at any step, it says why and what to do. When you run it
again, with the same words, it skips the steps already done.

In a direct chat, Element gives the agent the creator's power, or in newer
rooms makes it one of the creators, so it could remove people or change the
room's settings. smith warns you of this at step 4. Only smith acts for the
agent in Matrix, and the agent stops acting in the room if its members or
settings change. If smith gives the agent's power as a number,
you can lower it: open the room's settings in Element, choose **Roles &
Permissions**, and set the agent's level to 0. A creator's power cannot be
lowered.

## 4. Everyday use

### In the room

Write to the agent as you would to a colleague; it answers in the room. You
can write from any of your verified Element sessions, including your phone.
A reply too long for one Matrix message arrives in numbered parts, marked
(1/3), (2/3) and so on.

The agent reads, edits and runs commands in its box without asking, since
the box is what limits it. A few commands that could do great harm, such as
a force push, ask in the room first. The request shows the real command and
the folder it runs in, or the file and what an edit would change in it. It
says whether each file or folder is inside a folder you have granted,
read-only or not, or outside them all; it goes by the path as the agent
wrote it, so a link inside a granted folder counts as inside. Each request
has a two-letter code, such as `KD`. Answer with the code:

| Answer           | What it does                                           |
|------------------|--------------------------------------------------------|
| `yes KD`         | Allows this request once.                              |
|                  |                                                        |
| `run KD`         | Allows this command until the agent next stops, for 12 |
|                  | hours at most.                                         |
|                  |                                                        |
| `no KD` and a    | Refuses it, and tells the agent why.                   |
| reason           |                                                        |

When the agent asks you a question, it gives the choices with a code; answer
with the code and the number of your choice, such as `KD 2`, or with the code
and your own words. `cancel KD` withdraws the question. A code is not used
again until every other code has been used, so an old answer never answers a
new request.

Silence never allows anything. A request you have not answered is mentioned
again after 10 minutes and after an hour, and refused after four hours. If a
request goes before you answer it, because the agent's turn was stopped or
it was answered at the terminal, its message in the room changes to say why.
After a restart, smith lists the requests that still wait for you.

Three commands go to smith rather than to the agent:

| Command          | What it does                                           |
|------------------|--------------------------------------------------------|
| `!status`        | Says what the agent is doing, without asking it.       |
|                  |                                                        |
| `!stop`          | Stops the agent's current piece of work.               |
|                  |                                                        |
| `!now` and text  | Gives the agent the text at once, while it works.      |

You can send the agent a file as you would send one to anyone: attach it in
Element. smith fetches it, checks that it is the file your message vouches
for, and puts it in the agent's inbox, a folder the agent can read but not
change; the agent is told where it is, with any caption you wrote. A file
larger than 25 MB is refused, and you are told. Files stay in the inbox for
seven days. A caption is passed on as your words, but it is never taken as a
command or as an answer to a request.

A voice message is turned into words if you have set a speech-to-text
service ([CONFIGURATION.md](CONFIGURATION.md) says how). smith shows you what
was heard, and the agent gets those words, marked as a machine's hearing,
with the recording. What was heard is never taken as a command or an answer
either: you cannot approve a request by voice. Without such a service, or if
it fails, the agent gets the recording as a file and you are told.

The agent can send you a file too: ask it for one. It puts the file in its
outbox and smith sends it to the room, encrypted like any other, with a
caption if the agent wrote one. smith refuses a file larger than 25 MB, more
than 20 files in an hour, and any file that holds a token or key you have
granted that agent, in which case it tells you which one.

If the agent seems stuck, smith tells you once: when nothing has happened
for ten minutes while it works, or when it has made the same call five times
in a row. It may only be busy with something long; the three commands above
are how you find out, stop it or steer it.

Messages you send while the agent is working reach it in order when it is
ready. Messages that waited while the agent was away, for example while the
machine was off, are different: if more than five have piled up, or any has
waited more than an hour, smith keeps them back and asks first, with a code.
`yes KD` passes them all on in order, and `no KD` drops them. Until you
answer, new messages wait with them, though commands and answers to the
agent's requests still work at once. They are dropped if you do not answer
within a day. [CONFIGURATION.md](CONFIGURATION.md) says how to change what
counts as too many or too old.

### At the terminal

    smith attach helper

This opens OpenCode's own interface on the agent's conversation, the same one
you see in the room. Quitting the interface leaves the agent running. The
agent answers what you type here in the window, and what you write in the room
in the room. If you set it a long task here and are going out, tell it to
report in Matrix; it writes to the room you last wrote from.

What you change in the interface itself is kept for that agent and survives
restarts: hiding the sidebar with Ctrl+X then B, for example, or the theme.
The interface does not run in the agent's working folder, and loads no plugin
or theme from it; [SECURITY-MODEL.md](SECURITY-MODEL.md) says why.

    smith shell helper

This opens a shell in the agent's box, in its working folder, as you. The
shell has what the agent's commands have, the variables you granted among
them, and is kept from what they are kept from, such as OpenCode's password.
Use it to look at what the agent sees, or to run something in its box.
Leaving the shell with `exit` leaves the agent running.

    smith shell helper -- make test

This runs one command in the box in the same way, without a terminal, as from
a script: its output and errors come back as from any command, and `smith`
ends with its exit status.

### Granting things to the agent

Grants are made only at the terminal. Each command says whether the change
takes effect at once or when the agent next starts.

    smith grant helper bind /home/you/projects/site
    smith grant helper bind /home/you/reference:ro
    smith grant helper ssh-key code
    smith grant helper token search-api
    smith grant helper allow 'shell:make *'
    smith grants helper
    smith revoke helper bind /home/you/projects/site

In order, these give the agent a folder it can change, a folder it can only
read, the use of an ssh key, and a token; let it run `make` with any
arguments without asking; list what it holds; and take the first folder
away. An ssh key must be loaded in your ssh agent, and is found by its public
half, here `~/.ssh/id_ed25519-code.pub`; the agent can ask your ssh agent to
sign with it, but the private half never enters the box. A token is a file you
put at `~/.config/smith/tokens/NAME`, which the agent can read. `smith help`
lists every kind of grant.

You can also limit what the agent's box may use of the machine, at once:

    smith grant helper memory 8G
    smith grant helper cpus 2

The first caps its memory, beyond which the box is slowed and moved to swap;
the second caps its processor time at two processors' worth. A new value
replaces the old, and revoking one lifts the limit.

The agent can sign its commits, with a key of its own, never one of yours:

    smith grant helper sign yes
    smith grant helper sign always
    smith keys

With the first, the agent gets its own signing key at its next start, and git
in its box signs a commit when asked, with `git commit -S`; with the second,
git signs every commit. The key is kept in the agent's record, outside its
box, and only its ssh filter uses it, for git's signatures alone. `smith keys`
prints each agent's public key, to add to your forge account as a signing key,
so that the forge shows the agent's commits as verified. Without the grant,
git in the box does not sign at all, even if your own git settings ask it to.

Three more grants are off until you give them:

    smith grant helper gpu true
    smith grant helper wayland true
    smith grant helper perf true

The first gives the box your NVIDIA graphics card, shared with everything
else that uses it, at once; the box needs the same driver version as the
machine's, which it has when it uses the machine's own programs. The second
gives it your desktop's Wayland display and clipboard, from its next start,
which must be from a terminal in your desktop session; with it the agent can
read your clipboard. The third lets `perf` measure programs in the box, from
its next start. Only NVIDIA cards are given today.

You can hide a file or folder inside the agent's folder, or inside a folder
you granted it, while granting the rest:

    smith grant helper hide /home/you/projects/site/.env
    smith revoke helper hide /home/you/projects/site/.env

The first covers the file in the agent's box with an empty one that nothing
there can open, OpenCode's own tools included; it applies at once, and at
every start. The second uncovers it. On a machine whose SELinux keeps
systemd's container manager out of home folders, as Fedora's does, neither can
reach a running agent, nor can a folder you grant it: the command says so, and
they apply when you restart the agent. The agent still sees the name. A copy
of the file elsewhere in the folder, or a version git holds in its history, is
not hidden: hide only what git does not track.

A bundle is a named group of grants that go together, such as a forge's ssh
key and its token: a file `~/.config/smith/bundles/WORD`, one grant a line, in
which `%NAME%` stands for the agent's name, with `#` comments and, if you
like, a `make=` line saying how to create something missing.

    smith grant helper bundle forge
    smith revoke helper bundle forge
    smith bundles

The first checks every line and grants nothing unless everything the bundle
names is there, saying what is missing; the second takes away exactly its
lines; the third lists your bundles. A profile is a file of all of an agent's
grants, `~/.config/smith/profiles/helper`, with `bundle=WORD` lines if you
like. `smith profile helper` grants every line, and `smith profile helper
--replace` also takes away whatever the profile does not list, except the
agent's working folder and its rooms.

    smith creds helper
    smith creds

The first says, for each of the agent's grants, whether it is in order: `ok`,
`locked`, for an ssh key whose passphrase your ssh agent has not been given,
or `missing`, with what to do; it never shows a value. The second gives one
line for each agent. Inside the box, `smith creds` shows the agent the same,
as the host last recorded it, then checks what works in the box itself.

### Starting and stopping

    smith status
    smith stop helper
    smith start helper
    smith restart helper
    smith enable helper
    smith logs helper

These show every agent, with its model and whether it is running; stop the
agent, start it, and stop and start it in one step; start it whenever the
machine boots (`smith disable helper` undoes this); and show its services'
logs. The logs never contain your messages or the agent's replies.

A stop ends whatever the agent is doing and every process in its box, and
withdraws its open requests; commands you allowed with `run` end too. The box
is made afresh at each start, so files the agent left in the box outside its
working folder and granted folders, such as programs it installed in its home
folder, are gone. Its conversation, grants and folders are kept, and messages
you send while it is stopped are answered when it starts. If it was part-way
through a long task, tell it to carry on.

### Checking everything

`smith doctor` checks the machine, the installation and every agent, and names
every problem at once, each with what fixes it: systemd and the kernel
features the boxes need, the configuration, the root service, whether the
homeserver and the model endpoint answer, and, for each agent, its services,
its rooms, its ssh filter, its model and its grants. Run it first when
something is wrong; it says "No problems." when there are none.
[TROUBLESHOOTING.md](TROUBLESHOOTING.md) says more about each thing it can
report, about commands that fail, and about what an agent says in its room
when it cannot pass a message on.

### What smith keeps on disk

OpenCode keeps the agent's conversation in the agent's record, under
`/var/lib/smith/agents/helper/opencode`, where only your account can read it.
It is the agent's working memory, so it is kept without a limit, much as
Claude Code keeps its transcripts; `smith remove` deletes it with the rest of
the agent's record. Everything else is limited. The key holder's store is
encrypted, and its own records hold no message text. The bridge keeps a record
of permission requests and your answers, readable only by its own account,
for at most 90 days and 1 MB. It keeps the text of messages only while they
wait for you to say whether to pass them on: at most 100 messages, for a day
at most. Files you send are kept, decrypted, in the agent's inbox under
`/var/lib/smith/agents/helper/inbox`, which only your account and the bridge
can read, for seven days and up to 1 GB. Files the agent means to send you
stay in the `outbox` folder beside it until the agent removes them. What you
change in OpenCode's interface at the terminal is kept in the `terminal`
folder there, which only your account can read. The logs never contain
message text.

## 5. When the agent holds your messages

The agent holds your messages, and tells you so in the room, in three cases.

- **You reset your identity in Element**, for example after losing all your
  devices. The agent can no longer be sure the messages come from you. Run
  `smith verify helper` at the terminal, and compare emoji again as in
  step 4.
- **The room changed**: someone joined, or its settings or anyone's power
  changed. The agent stops acting there until you look. Run
  `smith accept helper`, which shows what changed and asks whether to accept
  it.
- **You wrote from a session you have not verified.** Verify that session from
  one of your others in Element.

## 6. Upgrading and removing

To upgrade from a release package, install the new one as in section 1, then
run `sudo smith setup --keep`, which keeps every answer and sets up the
services for the new programs. On Arch Linux, run `git pull` in the clone and
`makepkg -si` again in `packaging/arch`; the package runs `smith setup --keep`
itself. With Guix, unpack the new release, run `guix package -f guix.scm` in
its folder, then `sudo "$(command -v smith)" setup --keep`, which also moves
Guix's root to the new programs. In every case, a running agent goes on with
the old programs until you restart it with `smith restart`; `smith status` and
`smith doctor` name an agent still running older programs. If a command says
the root service is of another version, run the `systemctl restart` it gives.
Your agents, their grants and their conversations are kept.

To remove an agent, stop it first:

    smith stop helper
    smith remove helper

This signs the agent's device out of Matrix, and removes the agent's record,
its encryption store and its system accounts. Its working folder is kept, and
so is its Matrix account on the homeserver.

To make the agent again with the same account, as after removing it by mistake
or to move it to another machine, run `smith new` as in section 3, without
`--registration-secret`. It asks for the account's password, then for the
recovery key it showed when the agent was first made, and recovers the agent's
identity with it: there is no new recovery key, and no new comparison of
emoji. It offers the direct chat you already share with the agent; answer `y`.

To remove smith itself, change to the package's folder and run:

    sudo ./uninstall.sh

This stops every agent and removes the programs and services, but keeps the
agents' records and the configuration, so that installing again brings them
back. `sudo ./uninstall.sh --purge` removes those too.

On Arch Linux, `sudo pacman -R smith` does the same as `sudo ./uninstall.sh`.
To remove the records and the configuration as well, first run
`sudo /usr/lib/smith/uninstall.sh --purge --keep-programs`.

With Guix, run `sudo ./uninstall.sh --keep-programs` in the release package's
folder, which also removes set-up's root for Guix's garbage collector, then
`guix remove smith`. Add `--purge` to remove the records and the
configuration as well.
