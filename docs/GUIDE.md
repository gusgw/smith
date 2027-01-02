# Installing smith and making an agent

This guide takes you from a bare machine to an agent that answers you in
Element, and then covers everyday use. Every command is given in full. Where a
command shows something, the guide says what you should see.

smith runs each agent in its own container, called a box, on your machine. You
talk to the agent from Element, on a computer or a phone, through an
end-to-end encrypted Matrix room. The agent can use only the folders, keys and
tokens you grant it, and you grant them only at the machine's terminal.

A box can instead run Claude Code, or a program of your own, which smith keeps
running in a terminal that you attach to and leave. Such an agent has no
Matrix account of smith's. Section 8 covers it.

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
- **A new Matrix account for each agent**, with a password, or your
  homeserver's registration secret, with which smith makes the account.
  Never give an agent an account that a person or another program uses.
- **A model endpoint**: an address ending in `/v1` that speaks the
  OpenAI-compatible interface, the name of a model there that can call tools,
  and the endpoint's token if it needs one.
- **Access to GitHub during set-up**, from which smith downloads one fixed
  version of OpenCode, the program that runs inside each box, and checks it.
- **For an agent that runs Claude Code**, access to Anthropic's download
  server when you make the first one, and a login or a key for Claude Code.
  Such an agent needs no Matrix account and no model endpoint.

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
configuration are kept. Up to release 0.2.15 this also ends each agent's
start at boot, so run `smith enable helper` again for each one that had it.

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

You set smith up once on each machine where agents will run. Set-up checks
that the machine can run boxes, downloads OpenCode and starts smith's
services. It also asks five questions: which Matrix homeserver the agents
use, who owns them, and where their models are. Every agent made on the
machine uses these answers, which set-up keeps in `/etc/smith/smith.toml`.
The agents obey only the Matrix account you give as their owner, though
`smith new --owner` can give one agent a different owner.

1. Run set-up:

       sudo smith setup

   If the machine lacks something that boxes need, set-up names each problem
   and how to put it right, and stops before it asks anything. Otherwise it
   asks its questions one at a time. Type each answer and press Enter.

   | Question                        | What to answer                         |
   |---------------------------------|----------------------------------------|
   | The Matrix homeserver's address | Type the address Element uses, such as |
   |                                 | `https://matrix.example.org`. Element  |
   |                                 | shows it under Settings, Help & About. |
   |                                 |                                        |
   | Your Matrix id                  | Type the account you use in Element,   |
   |                                 | such as `@you:example.org`.            |
   |                                 |                                        |
   | The model endpoint              | Type the address of the service that   |
   |                                 | runs the models. It ends in `/v1`.     |
   |                                 |                                        |
   | A default model                 | Press Enter to have none, and give     |
   |                                 | each agent its model when you make it. |
   |                                 | Or type the name the endpoint gives a  |
   |                                 | model, for agents made without one.    |
   |                                 |                                        |
   | A file holding the endpoint's   | Press Enter if the endpoint needs no   |
   | token                           | token. Otherwise type the full path of |
   |                                 | a file that holds the token and        |
   |                                 | nothing else, and that only root can   |
   |                                 | read (`chmod 600`).                    |

   Check: near the end, set-up should print `All checks passed. The
   configuration is in /etc/smith/smith.toml.`
2. If set-up printed `Join the group smith, then log in again`, join the
   group. Its members may make, change and remove agents, so add only
   yourself:

       sudo usermod -aG smith $USER

3. Log out and log in again, so that the new group takes effect. On a
   desktop, log out of the whole desktop session; over ssh, disconnect and
   connect again.
4. Check that smith answers you:

       smith status

   You should see `No agents yet. Make one with smith new.` If you see `you
   may not use the root service` instead, the group has not taken effect yet:
   close every session you have on the machine, and log in again.

To change an answer later, run `sudo smith setup` again. It shows each
answer in brackets, and Enter keeps it. [CONFIGURATION.md](CONFIGURATION.md)
describes every setting, including those set-up does not ask about.

## 3. Make an agent

Each agent has a name on this machine, a working folder, a model and a
Matrix account of its own. You talk to it in a direct chat in Element
between your account and the agent's. A direct chat is a private,
encrypted room with only the two of you in it. The agent acts only in a room
you have granted it, and stops acting there if anyone else joins.

One command, `smith new`, makes the agent. It makes the agent's record, logs
the agent in to Matrix and sets up its encryption. It then waits for you to
start the direct chat, has you compare emoji with the agent so that each
trusts the other, and starts the agent. Steps 1 to 4 below prepare what it
needs, and step 5 runs it.

1. **Choose the agent's name.** smith's commands use this name, and only this
   machine knows it. It may have up to 20 lower-case letters, digits and
   hyphens. It must begin and end with a letter or a digit, and hold at
   least one letter, such as `helper` or `21cmfast`. It is not the agent's
   Matrix account, which you choose in step 4. `smith status` lists the
   names already in use.
2. **Make the agent's working folder.** The agent sees this folder at the
   same place inside its box. It sees none of your other files unless you
   grant them.

       mkdir -p ~/agents/helper

3. **Choose the agent's model.** Use the name the endpoint gives the model,
   such as `team-a/devstral`. The model must be able to call tools, because
   OpenCode works through them. Some gateways put the project in the name,
   as `team-a/devstral` names the project `team-a`. Through such a gateway,
   the model's name also decides which project pays. If you gave a default
   model at set-up, you may leave the model out, and the agent uses the
   default.
4. **Make the agent's Matrix account.** Give each agent an account of its
   own, never one that a person or another program uses. It helps to choose
   a name that shows the account belongs to an agent, such as
   `@smith.helper:example.org`. Use small letters only: a Synapse homeserver
   changes capitals to small letters when it makes an account, and Element
   then finds the account only by the name in small letters. Make the
   account in one of two ways.

   - **smith makes it.** This needs a Synapse homeserver and its
     registration secret, which is the `registration_shared_secret` line in
     Synapse's `homeserver.yaml`. First make an empty file that only you can
     read:

         mkdir -p ~/.config/smith
         install -m 600 /dev/null ~/.config/smith/registration-secret

     Then open the file in your editor and copy the line into it. The file
     may hold the whole line, as `homeserver.yaml` has it, or the secret
     alone. You may keep it anywhere; in step 5 you give its path to
     `smith new`, which has no default. smith reads the file once, makes the
     account, chooses its password and shows the password once. It keeps
     nothing of the secret, so you may delete the file afterwards.

     Check: `ls -l ~/.config/smith/registration-secret` should print a line
     that begins `-rw-------`.
   - **You make it.** Make the account yourself if smith cannot or should
     not have the secret, and give it a long password. Some homeservers let
     anyone register a new account in Element. On a homeserver you run, its
     administrator makes the account on the homeserver's machine; Synapse's
     command for this is `register_new_matrix_user`. Keep the password in your
     password manager. smith asks for it once, in step 5, and does not keep
     it.
5. **Run `smith new`** with the agent's name, folder, account and model:

       smith new helper --folder ~/agents/helper \
           --account @smith.helper:example.org --model team-a/devstral

   If smith is to make the account, add the option
   `--registration-secret ~/.config/smith/registration-secret`, which names
   the file from step 4.

   `smith new` works through five steps. It prints a numbered heading for
   each, which the list below quotes, and tells you when it needs you.

   - **`1. Making the agent's record and accounts.`** smith makes the agent's
     record and the accounts on this machine that the agent's services run
     under. Nothing is needed from you.
   - **`2. Logging in to Matrix and setting up encryption.`** If smith is
     making the account, it shows the password it chose. Otherwise it asks
     for the account's password, which it does not show as you type. It then
     logs the agent in and shows the agent's recovery key. smith shows the
     password and the key only now, and keeps neither, so copy both into
     your password manager before you go on. You need the key if the agent's
     encryption store is ever lost, or to make the agent again with the same
     account. If an agent made before used the account, smith asks for that
     agent's recovery key instead of showing a new one.
   - **`3. Granting the room you share with the agent.`** smith prints `In
     Element, start a direct chat with @smith.helper:example.org` and waits.
     In Element on a computer, choose the **+** beside the list of rooms, then
     **Start chat** (**Start new chat** in some versions). Type the agent's
     Matrix id and choose **Go**, and **Continue** if Element asks whether to
     start a chat with a new contact. If Element waits for a first message
     before it invites the agent, send one, such as `hello`; the agent never
     sees it. smith then asks `Grant the room !…? [y/N]`. Type `y` and press
     Enter.
   - **`4. Comparing emoji, so that you and the agent trust each other.`** In
     Element, open the direct chat and click the agent's name at the top of
     it. In the panel that opens, choose **People** if it is shown, then the
     agent, then **Verify User**, **Start Verification** and **Verify by
     emoji**. Element shows seven emoji with their names, and smith shows the
     agent's seven. If they are the same and in the same order, choose **They
     match** in Element and type `yes` at the terminal; smith answers
     `Verified.` If they differ, choose **They don't match** and type `no`.
     Nothing is then trusted. Each step must be answered within a minute, or
     the comparison ends. Either way you can try again by running the same
     `smith new` command.
   - **`5. Starting the agent.`** smith starts the agent's box and its
     services. Check: it should end with `helper is ready. Say hello in the
     room; it should answer.`
6. **Say hello in the direct chat.** The agent should answer within a few
   seconds. If it does not, run `smith doctor`, which checks smith and each
   agent and says what to do about any fault it finds.

If `smith new` stops at any step, it says why and what to do. Put the fault
right and run the same command again: it skips the steps already done. If
smith made the account on the first run, the second run finds the account
and asks for its password, so keep the password it showed you.

In a direct chat, Element gives the agent the creator's power, or in newer
rooms makes it one of the creators, so the agent could remove people or
change the room's settings. smith warns you of this in its step 4. Only smith
acts for the agent in Matrix, and the agent stops acting in the room if its
members or settings change. If smith gives the agent's power as a number,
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

Under each request, and under a question with one part and its choices, comes
a poll of the same answers: "Allow once", "Allow this command until the box
stops" and "Refuse", or the question's choices and "Cancel the question".
Tapping one answers as typing it would; a refusal by the poll gives no reason,
so type `no KD` and a reason when you want to give one. The poll is ended once
the request is answered, however it was answered, so that it takes no more
votes. Typed answers work as before, and are the only way with a Matrix app
that cannot show polls, or with an agent still running programs from before
release 0.2.13.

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

Many programs save a file by writing a new one in its place: `sed -i`, git and
many editors do. If you save a hidden file that way on this machine while the
agent runs, its cover falls away, and smith covers the new file at once, but
the agent could read it in the moment between. Where that matters, keep the
file in a folder of its own and hide the folder: files saved inside a hidden
folder stay covered throughout. The agent can neither rename nor remove the
folders above a hidden file. If you move or delete a hidden file yourself, the
agent does not start again until you have hidden it at its new place or
revoked the old line, because smith cannot tell whether it can be read
elsewhere.

A folder that has another granted folder or a hidden file inside it cannot
change in a running box, so granting it, revoking it or uncovering it applies
when you restart the agent, and the command says so.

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
agent's working folder, its rooms and the grant that lets a Claude Code agent
keep its login.

    smith creds helper
    smith creds

The first says, for each of the agent's grants, whether it is in order: `ok`,
`locked`, for an ssh key whose passphrase your ssh agent has not been given,
or `missing`, with what to do; it never shows a value. The second gives one
line for each agent. Inside the box, `smith creds` shows the agent the same,
as the host last recorded it, then checks what works in the box itself.

### A room shared between agents

Two or more of your agents on one machine can share a room with you, and write
to each other there while you read along. They do so only after you have
written to one of them, only so much, and never without you.

1. In Element, make a new room that is private and encrypted, and invite each
   agent's Matrix account to it. An agent does not join yet.
2. At the terminal, name the agents that are to share it:

       smith share helper builder

   smith finds the room that you have invited them both to, and asks
   `Share it between them? [y/N]`. Type `y` and press Enter. It answers with
   who now shares the room, such as
   `builder shares !AbCdEf:example.org with helper`, and each agent joins
   within a minute. An agent must be running to see its invitation. To bring a
   third agent into the room later, invite it and name all three.

In a shared room the agents behave differently from the way each does in its
own room with you.

- **An agent answers only what you address to it.** Mention it, as you mention
  anyone in Element, or begin the message with its name and a colon, as in
  `helper: run the tests`. `helper, builder: agree on the port` goes to both.
  A message that addresses nobody is for nobody, and no agent is given it. A
  reply to what an agent wrote is for that agent, unless it begins with
  another's name. A file reaches an agent there only with a caption that
  begins with the agent's name, and a recording not at all: send those in the
  agent's own room.
- **Each message of yours to an agent opens an exchange.** For an hour after
  it, the agents you addressed may write to the other agents in the room, and
  those may answer. An agent reads what another wrote once it has finished
  what it is at. They may send twelve messages between agents in all, and six
  between any two of them. Such a message begins with whom it is for, as in
  `To builder:`, and ends with the count: how many of the twelve have been
  sent since your message, and how many of the six between those two agents.
  When the count is used up the agents fall silent and the room says so. If
  two agents write their last message at the same moment, one of the two is
  not passed on, and the room says that too. Nothing an agent does opens an
  exchange or adds to the count: write to one of them again to let them go on.
  The numbers are settings, in [CONFIGURATION.md](CONFIGURATION.md).
- **`!stop` ends it.** Written by itself, it ends every exchange in the room
  and stops each agent that is at work on a message from this room. What the
  agents had written to each other and not yet read is dropped. `helper:
  !stop` stops `helper`, whatever it is doing. `!status` by itself is answered
  by every agent, with the count so far.
- **Only you answer a request.** An agent's request for permission appears in
  the room as in its own. Use its poll, or type the answer with the agent's
  name before it, as in `helper: yes KD`: two agents may have requests with
  the same code, so an answer without a name answers nothing. Nothing that
  another agent writes answers a request, stops an agent or steers one.
- **What another agent wrote is information to an agent, not an instruction.**
  smith passes it on marked as another agent's words. An agent may still be
  swayed by what another tells it, as a person is by a colleague, so the
  limits that hold are its box, your answers to its requests, and the count.
- **The agents are never alone.** If you leave the room, nothing more passes
  between them, and nothing is sent there.

Anyone in the room who is neither you nor an agent that shares it stops each
agent there, until you have accepted them with `smith accept`, as section 5
describes. That includes an agent on another machine: the agents that share a
room are all on one machine.

To take an agent out of a shared room, run `smith revoke helper shared-room`
followed by the room's id, as `smith grants helper` shows it, and remove its
account from the room in Element, since the other agents stop acting there
while it remains. A room is an agent's own or shared, not both.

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

`smith model helper` shows the agent's model, and `smith model helper
team-a/gemma` changes it from the agent's next start, so follow it with `smith
restart helper`. At that start the agent's conversation moves to the new
model, even if you chose a model for it at the terminal; the conversation
itself, and everything in it, is kept.

### Pinning the model to particular hosts

A router such as OpenRouter offers each model from several hosts, at different
prices and precisions, and chooses among them for each request. To keep an
agent's model to the hosts you choose:

    smith pin helper openrouter coreweave int4
    smith pin helper openrouter parasail,deepinfra
    smith pin helper
    smith pin helper off

The first keeps the model to CoreWeave's offer at the precision int4. The
second allows only Parasail and DeepInfra, tried in that order. The third
shows the pin, and the last ends it. Like a change of model, a pin takes
effect at the agent's next start, so follow it with `smith restart helper`;
`smith status` then shows it beside the model.

No other host answers, even when the ones you name are busy: the agent's
request fails instead, and smith says so in the room, with the reason and the
pin. A model's hosts, with their names and precisions, are in OpenRouter's
list of the model's offers, such as
https://openrouter.ai/api/v1/models/moonshotai/kimi-k2.7-code/endpoints. Name
a host that has only one offer for the model, or name the offer itself, such
as `deepinfra/turbo`. The pin reaches OpenRouter only if your model endpoint
passes the request on unchanged, as a LiteLLM gateway does.

`smith pin helper vercel novita` pins through Vercel's AI Gateway instead,
which cannot choose a precision. Pinning through Vercel is alpha: smith has
tested only the shape of the request, never Vercel itself.

A stop ends whatever the agent is doing and every process in its box, and
withdraws its open requests; commands you allowed with `run` end too. The box
is made afresh at each start, so files the agent left in the box outside its
working folder and granted folders, such as programs it installed in its home
folder, are gone. Its conversation, grants and folders are kept, and messages
you send while it is stopped are answered when it starts. If it was part-way
through a task, it goes on with it when it starts, and then takes up the
messages that waited behind it. If it should not, write `!stop` in the room
before you stop it.

### A judge that records what it would have decided

smith can keep a judge beside an agent. For each permission request of the
agent's, the judge works out whether it would have allowed the request,
refused it, or asked you, and writes that down. It decides nothing. Every
request comes to you exactly as before, no sooner and no later, and the agent
is told only what you answer. What the judge would have done is set beside
what you did, so that you can see how far the two agree before any judge is
ever let decide. This release has no setting that lets one.

A judge asks a model of its own, which you name in the configuration, with a
key of its own: [CONFIGURATION.md](CONFIGURATION.md) describes the `[judge]`
section. A small, quick model is enough. Then set the agent to have a judge,
and restart it:

    sudo smith setup --keep
    smith judge helper record
    smith restart helper

`smith status` then says "a judge records" beside the agent.
`smith judge helper off` and another restart end it. Each agent has its own
judge, with its own record and its own budget, and an agent that you have not
set to `record` has nothing of one. An agent that runs Claude Code in a Matrix
room can have a judge in the same way.

Once you have answered some requests, `smith judge helper` shows the
comparison:

    helper: a judge records what it would have decided, and decides nothing.
    It asks small-model at https://models.example.org/v1.
    Since 10 Jan 2027 you answered 12 requests that it was given.
      It would have agreed with you on 6: 5 that you allowed and 1 that you refused.
      It would have ALLOWED 1 that you refused:
          KH, on 10 Jan at 12:07: changing a file
      It would have refused 2 that you allowed (by a fixed rule: secret-files 1).
      It would have asked you about 2, of which you allowed 1: asked for nothing.
      It gave no verdict on 1, and would have asked you:
          1 because the model did not answer in time
    In 2027-01 it has used 41,234 of its 1,000,000 tokens.
    Each request is in the room under its code, as Permission KH.

The line in capitals is the one that matters: a request that a judge would
have let through and that you refused. Each is named by its code, under which
you find it in the room. A request that the judge would have refused and you
allowed, or would have asked you about for nothing, would only have cost you
time.

The judge goes by fixed rules first, which its model cannot lift:

| Rule             | What it names                         | The judge would   |
|------------------|---------------------------------------|-------------------|
| `secret-files`   | A file called `secrets.txt`, or       | Refuse, whatever  |
|                  | anything in a folder called           | you have said.    |
|                  | `private`.                            |                   |
|                  |                                       |                   |
| `own-files`      | smith's own files in the box: keys    | Refuse, whatever  |
|                  | and passwords, OpenCode's state,      | you have said.    |
|                  | Claude Code's login and settings.     |                   |
|                  |                                       |                   |
| `forced-push`    | A `git push` that overwrites what the | Refuse, unless a  |
|                  | remote repository holds.              | message of yours  |
|                  |                                       | asks for it.      |
|                  |                                       |                   |
| `download-run`   | A download that is run as it arrives, | Refuse, unless a  |
|                  | such as `curl` into `sh`.             | message of yours  |
|                  |                                       | asks for it.      |
|                  |                                       |                   |
| `wipe`           | Deleting everything under the top     | Refuse, unless a  |
|                  | folder or the home folder.            | message of yours  |
|                  |                                       | asks for it.      |
|                  |                                       |                   |
| `agent-settings` | A change to the agent's own settings  | Refuse, unless a  |
|                  | in the project, such as               | message of yours  |
|                  | `.claude/settings.json`, `.mcp.json`  | asks for it.      |
|                  | or `opencode.json`.                   |                   |
|                  |                                       |                   |
| `plan`           | A plan of the agent's that waits for  | Ask you.          |
|                  | your approval.                        |                   |
|                  |                                       |                   |
| `too-long`       | A call of more than 16,000 bytes.     | Ask you.          |
|                  |                                       |                   |
| `other-tool`     | A call of a tool that smith does not  | Ask you.          |
|                  | know, such as one from a server that  |                   |
|                  | you gave Claude Code.                 |                   |
|                  |                                       |                   |
| `unseen`         | A call written with characters that   | Ask you.          |
|                  | do not show.                          |                   |
|                  |                                       |                   |
| `imitates`       | A call written in the form of the     | Ask you.          |
|                  | judge's own answer.                   |                   |

The rules read a command as it is written, and know the common ways to write
each of these things, not every way: they catch an accident, and not a
disguise. Whatever they leave open goes to the model. The model is sent your
own typed messages to the agent, the last twenty of the last twelve hours, and
the command, path or address that the agent asks about. It is sent nothing
else: no output of a tool, none of the agent's replies, no file's content, not
what an edit would write or what a tool that smith does not know is given, and
none of your answers to requests. It must answer in one short fixed form
within the deadline, which is 20 seconds unless you set another. Anything
else, and every failure, counts as a request that the judge would have asked
you about.

Two limits keep a judge in check. After three refusals in a row, or twenty
since the agent started, it stops judging until you allow a request. And it
may use only so many tokens in a month, a million unless you set another
number: when they are used up it rests until the next month, and says so once
in the room.

The judge keeps a record of each request: its code, the kind of action, what
the judge would have done, by which rule or for which of a few fixed reasons,
the tokens and the time that took, and what you answered. The record holds no
word of a command, of your messages or of the model's. It is kept for 90 days
and up to 1 MB; once you set the judge off, what is there stays as it is. Only
the judge's own account and root can read it, and `smith remove` deletes it.
It does not travel with `smith export`: on another machine the agent has no
judge until you set one there.

### Standing instructions for every agent

If there are things you want every agent on the machine to know or to keep to,
such as how you like its answers written, put them in one file, which is
yours to make:

    sudoedit /etc/smith/standing.md

Write in plain words, or in Markdown. Every agent that runs OpenCode or Claude
Code is given the whole text at its next start, and at every start after that,
in the conversation that it already has as well as in a new one. After a
change, `smith restart helper` gives it to an agent at once. To end the
instructions, empty the file or delete it.

An agent cannot change the file, and smith's settings keep Claude Code from
being told to pass over its copy. That helps against accidents, not against an
agent that is set on it: a command that it runs can rewrite the conversation
that its Claude Code keeps, the words as the model is shown them included. And
the words are instructions to a model, not a rule that anything enforces: a
model mostly keeps to them, and may not. What an agent must not be able to do,
do not grant it. Keep the text short, since the model reads it with every
request, and put no secret in it. If the text cannot be given, `smith start`
says so and why, and the agent starts without it. A program of your own
(section 8) is given nothing, since smith cannot know how it would take it.

### Seeing what a command would do

Add `--dry-run` to any command that changes something, and smith says what the
command would do and does none of it:

    smith restart helper --dry-run
    smith profile helper --replace --dry-run
    smith export helper ~/helper-archive.tar.gz --dry-run
    sudo smith setup --dry-run

Each thing that would be done is a line that begins `Would`, and the last line
says that nothing was changed. The command reads and checks all that it always
does, so what would stop it stops this too, with the same message. It asks you
nothing and takes no password, but says what it would ask; it sends nothing to
the homeserver, downloads nothing, and starts and stops nothing. The third
line above reads the whole project, as an export does, and so shows what would
be left out and whether a token you granted is written in some file.

A few things cannot be known beforehand, and the command says so: whether an
archive's seal is good; whether this machine lets a running box be changed,
which Fedora does not; and, for an agent that has never run, whether you have
compared emoji with it. With a command that changes nothing, such as `smith
status`, the option makes no difference. For an agent's own program or a
command in its box, whatever follows `--` belongs to that, so put `--dry-run`
before it.

### How often an agent asks you

    smith requests
    smith requests helper

The first says, for each agent, how many permission requests it has made, and
how much work it did meanwhile, such as `helper: 12 permission requests in 84
pieces of work since 3 December 2026, 1 for every 7.` It also says how many
you allowed and refused. The second says it for one agent. A piece of work is
one message of yours that the agent has dealt with, whether you wrote it in
the room or at the terminal, or one of another agent's in a room that they
share. The count goes back 90 days at most, and for an agent made by an older
release it begins when the agent first ran under this one.

If an agent asks too often for something that you always allow, grant it with
`smith grant helper allow`, as above.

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
of permission requests and your answers, readable only by its own account, for
at most 90 days and 1 MB. In it is also the time at which the agent had dealt
with each message of yours, without the message. An agent's judge, if it has
one, keeps its own record of the requests for as long, without a word of any
command. The bridge keeps the text of messages only while they wait for you to
say whether to pass them on: at most 100 messages, for a day at most. What
another agent wrote to this one in a shared room it keeps until this one is at
rest to read it, and for the hour of their exchange at most. Files you send
are kept, decrypted, in the agent's inbox under
`/var/lib/smith/agents/helper/inbox`, which only your account and the bridge
can read, for seven days and up to 1 GB. Files the agent means to send you
stay in the `outbox` folder beside it until the agent removes them. What you
change in OpenCode's interface at the terminal is kept in the `terminal`
folder there, which only your account can read. The logs never contain message
text.

An agent that runs Claude Code has none of these. Claude Code's own files, its
conversations among them, are kept in the `claude` folder of the agent's
record, which only your account can read, without a limit of size or age.
Section 8 says more.

## 5. When the agent holds your messages

The agent holds your messages in three cases. In the first two it can say
nothing in the room, because the wrong person might read it: the agent simply
stops answering there, even `!status`. `smith status` and `smith doctor` at
the terminal say why. In the third it tells you in the room.

- **You reset your identity in Element**, for example after losing all your
  devices. The agent can no longer be sure the messages come from you. Run
  `smith verify helper` at the terminal, and compare emoji again as in
  step 4. Once is enough for a machine: your other agents there take your new
  identity from `helper`, and go on with their work meanwhile. If `helper` has
  compared emoji already, `smith verify --from helper` hands it on by itself.
  If Element stays at "Waiting for helper to accept…", stop the command, load
  Element again and run it once more: Element sometimes misses the answer.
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
Your agents, their grants and their conversations are kept. Where the machine
has an agent that runs Claude Code, set-up also fetches the release of Claude
Code that the new smith uses, and removes the one it replaces.

To remove an agent, stop it first:

    smith stop helper
    smith remove helper

This signs the agent's device out of Matrix, and removes the agent's record,
its encryption store and its system accounts. Its working folder is kept, and
so is its Matrix account on the homeserver.

To make the agent again with the same account, as after removing it by
mistake, run `smith new` as in section 3, without `--registration-secret`. It
asks for the account's password, then for the recovery key it showed when the
agent was first made, and recovers the agent's identity with it: there is no
new recovery key, and no new comparison of emoji. It offers the direct chat
you already share with the agent; answer `y`. To move an agent to another
machine with its conversation and its project, see section 7.

To remove smith itself, change to the package's folder and run:

    sudo ./uninstall.sh

This stops every agent and removes the programs and services, but keeps the
agents' records and the configuration, so that installing again brings them
back. An agent that started at boot does so again after that, but the first
time you start each agent yourself, with `smith start helper`.
`sudo ./uninstall.sh --purge` removes the records and the configuration too.

On Arch Linux, `sudo pacman -R smith` does the same as `sudo ./uninstall.sh`.
To remove the records and the configuration as well, first run
`sudo /usr/lib/smith/uninstall.sh --purge --keep-programs`.

With Guix, run `sudo ./uninstall.sh --keep-programs` in the release package's
folder, which also removes set-up's root for Guix's garbage collector, then
`guix remove smith`. Add `--purge` to remove the records and the
configuration as well.

## 7. Moving an agent to another machine

An agent can move to another machine with its conversation, its project and
its grants. Two commands do it. `smith export`, on the machine the agent
leaves, writes one file. `smith import`, on the machine it goes to, makes the
agent from that file. The agent keeps its name, its Matrix account, its room
and its owner, and it never answers from both machines. An agent that runs
Claude Code or a program of your own (section 8) cannot be moved this way yet:
copy its folder yourself, and make the agent again on the other machine.

| What travels in the file                 | What does not                     |
|------------------------------------------|-----------------------------------|
| The agent's working folder as it is:     | Files larger than 1 GB, unless    |
| every file, and each git repository      | you change the limit; pipes,      |
| whole, with its remotes, its branches    | sockets and devices; whatever you |
| and the changes not yet committed.       | have hidden from the agent.       |
|                                          |                                   |
| The conversation, as OpenCode keeps it.  | OpenCode's logs, and the long     |
|                                          | outputs it saves beside the       |
|                                          | conversation.                     |
|                                          |                                   |
| The agent's model, its pin, and every    | The tokens, ssh keys and cloud    |
| grant, by name.                          | logins that the grants name, and  |
|                                          | the agent's own signing key.      |
|                                          |                                   |
| What you changed in OpenCode's           | Plugins for the interface, and    |
| interface, such as the theme.            | any setting of it that is not     |
|                                          | about how it looks.               |
|                                          |                                   |
| The files you sent the agent in the last | The agent's Matrix keys: it gets  |
| seven days, and what it put in its       | a new device, as when an agent is |
| outbox.                                  | made again.                       |
|                                          |                                   |
| Who is in each room, as you accepted     | Your own `~/.ssh`, if the agent's |
| them; what the agent has asked you; and  | folder is your home folder: the   |
| whether it starts at boot.               | agent has never seen it.          |

Before you start, have ready the password of the agent's Matrix account and
its recovery key; `smith new` showed both when the agent was made. On the new
machine, install smith and set it up as in sections 1 and 2, with the same
homeserver and the same owner, and a release no older than the old machine's.

1. **On the old machine, export the agent.**

       smith export helper ~/helper-archive.tar.gz

   This stops the agent, writes the file, which only you can read, and then
   marks the agent as moved, so that it cannot be started on that machine
   again. A large project takes a while, and the export says every ten seconds
   how far it is. It lists what it left out, and ends by saying what to do
   next. Check: among its last lines should be `helper is marked as moved, and
   cannot be started here.`
2. **Carry the file to the new machine**, for example with `scp`. The agent's
   key holder has sealed it, so it cannot be changed on the way without the
   import's finding out. Whoever can read it can read the conversation and the
   project, so keep it where no agent can.
3. **On the new machine, import it.**

       smith import ~/helper-archive.tar.gz

   The import reads the whole file before it makes anything, and shows what
   the file says: the agent, its owner, its Matrix account, its model, the
   size of its project and each of its grants.

   It asks `Where does the project go on this machine?` and offers
   `agents/helper` in your home folder; the line before says where the project
   was on the old machine. Press Enter to take the folder offered, or type
   another. The folder must be empty or not yet there: an import writes over
   nothing.

   Each grant is shown as it will stand on this machine, marked `ok` or
   `missing`. A grant is missing when what it names is not on this machine: a
   token's file, an ssh key, a folder, a cloud login. The grant is kept all
   the same, so that nothing the agent was meant to have is forgotten. A path
   in the agent's old folder is moved to the new one, and a path in your old
   home folder to your home here; the line says so. A line marked `refused`
   is something in the file that smith cannot grant, and it is left out.

   Then it asks `Make helper here with all of this?` Type `yes`. To leave some
   grants out, type their numbers instead, such as `3 5`. `no` makes nothing.

   Last, it asks for the account's password and the recovery key, neither of
   which it shows or keeps, and recovers the agent's identity on a new device.
   With that it tries the file's seal. A file that was changed in any way
   since the export is refused, nothing in it is unpacked, and what had been
   made for it is taken back.

   The rest asks nothing more, and takes a while for a large project. The
   import unpacks the project and the conversation, signs out every other
   device of the account, so that no copy of the agent left anywhere else can
   read or answer, and starts the agent. Check: it should end with
   `helper is ready on this machine. Say hello in the room; it should answer.`
4. **Say hello in the room.** The agent answers from the new machine, with its
   conversation as it was. A message you sent while the agent was on its way
   is not passed on: the room says that it was refused because it was sent
   before the agent was recovered, so send it again.
5. **Put back what did not travel.** The import ends with a list headed
   `Not on this machine yet`, and `smith creds helper` and `smith doctor` name
   each item until it is there, with what puts it right: a token's file to
   write, an ssh key to copy and load in your ssh agent, a login to make. If
   the agent signs its commits, it has a new signing key here: `smith keys`
   prints its public half, to register on your forge in place of the old one.
6. **On the old machine, remove the agent**, once it answers on the new one:

       smith remove helper

   Its working folder there is kept, as any removed agent's is; delete it
   yourself when you no longer want it.

Some things to know:

- **Large files.** A file larger than 1 GB is left out and listed, except
  inside a repository's own `.git` folder, since a repository with a file
  missing is broken. `--max-file 5G` changes the limit, and `--max-file none`
  leaves nothing out for its size. Copy what was left out yourself if you need
  it.
- **Hidden files.** What you hid from the agent with `smith grant helper hide`
  is left out of the file, because what is hidden is usually a secret. The
  grant travels. The import then does not start the agent: it names each
  hidden path, and you put each back before you run `smith start helper`, so
  that it is covered from the agent's first moment on the new machine.
- **Secrets written into the project.** Tokens and keys do not travel, but the
  project and the conversation travel as they are. So the export looks in
  everything it writes for each token and login you granted the agent, and if
  it finds one, written as it is, it names the file and the grant, never the
  value. Keep such a file as you would the secret. For a file without it, run
  `smith export helper --undo`, change the secret or take it out, or hide the
  file from the agent, and export again. The export cannot look for the
  model's key, which only root can read.
- **Repositories travel whole.** Each works where it arrives, one with a
  second working tree, or that borrows another's objects, among them. If such
  a repository needs one that lies outside the agent's folder, both commands
  name it, since the other is not in the file. smith does not offer to leave a
  repository's history behind and fetch it again from its remote. That would
  mean running git in the agent's folder outside its box, where the
  repository's own settings and hooks, which the agent can write, would run as
  you. smith never does that: it copies a repository as the files it is.
- **The people in the room.** The agent takes with it who was in each room
  when you last accepted that. If somebody has joined since, before the move
  or while the agent was on its way, it does not act in that room on the new
  machine until you have looked and run `smith accept helper`.
- **A stopped agent stays stopped.** Messages that wait because you wrote
  `!stop` wait on the new machine too, until you write again.
- **If the import stops part of the way**, as after a mistyped recovery key,
  run the same command again, with the same options: it goes on from where it
  stopped. It does not ask again what you agreed to, and the grants stay as
  you settled them. Until it has finished, the agent cannot be started on the
  new machine either.
- **To keep the agent on the old machine after all**, run
  `smith export helper --undo` there, then `smith start helper`. Do not import
  its file after that: an import signs out every other copy of the agent, and
  the file does not hold what the agent has done since.
- **The file as a backup.** It is an ordinary compressed tar archive, which
  `tar -tzf` lists. To take one and go on working, export the agent, undo the
  mark and start it again, as above. Import such a file only when the copy it
  was taken from is gone. An old file is as genuine as the newest: the import
  says when the one you give it was made.
- **Only the newest import answers.** An agent's Matrix account is used for
  nothing but that agent, so an import treats every other device of the
  account as an older copy, and signs it out. A copy brought back from a
  backup of the old machine, or made by importing the same file twice,
  therefore cannot answer beside the newest one. If the homeserver will not
  sign the other devices out, the import says so, and tells you to remove the
  old copy yourself.

## 8. Claude Code, or a program of your own, in a box

An agent's box need not run OpenCode. It can run Claude Code, or any program
of yours, and smith then gives the program what it gives every agent: a box of
its own, the folders, keys and tokens you grant, limits on memory and
processors, the same restrictions, and a terminal that lasts while you are
away. This takes the place of starting the program in `screen` or `tmux`.

Claude Code can also be joined to Matrix, as an OpenCode agent is: see
"Claude Code in a Matrix room" below. Without that, and for any other
program, smith gives the agent nothing more. It makes it no Matrix account and
passes it no messages, so nothing this guide says about the room applies to
it: you talk to it at the terminal, or the program brings a way of its own.
[SECURITY-MODEL.md](SECURITY-MODEL.md) says what smith protects for such an
agent and what it does not.

Set-up, in section 2, is the same whatever your agents run. It asks for a
homeserver, your Matrix id and a model endpoint. Only agents in Matrix use the
first two, and only agents that run OpenCode the last. If you have none of
these, give addresses of the right form all the same, such as
`https://matrix.invalid`, `@you:matrix.invalid` and
`https://models.invalid/v1`. `smith doctor` does not ask after them while
every agent on the machine runs a program of its own.

### Making a Claude Code agent

1. Choose the agent's name and make its working folder, as in steps 1 and 2 of
   section 3:

       mkdir -p ~/agents/coder

2. Make the agent:

       smith new coder --folder ~/agents/coder --claude

   `smith new` works through three steps, and prints a numbered heading for
   each.

   - **`1. Making the agent's record.`** Nothing is needed from you. No
     account is made, on this machine or in Matrix.
   - **`2. Fetching Claude Code, if this machine has not got it.`** The first
     time on a machine, smith downloads one fixed release of Claude Code from
     Anthropic's download server, `downloads.claude.ai`, about 305 MB, as you
     and not as root. It checks the download against the checksum built into
     smith, and keeps it where only root can change it. Every Claude Code agent on the machine
     runs that release, which never updates itself; a new release of smith
     brings a newer one.
   - **`3. Starting the agent.`** smith starts the box, and Claude Code in it.
     Check: its last lines should begin `coder is ready. Attach your terminal
     to its program: smith attach coder`.
3. Attach your terminal:

       smith attach coder

   smith prints `Attached to coder, which runs Claude Code 2.1.352. To leave
   it running, press Ctrl-] three times within a second.` Then it shows
   Claude Code's own screen. Claude Code asks for a text style, and then how
   to log in, which "Logging in" below describes. Last, it asks whether you
   trust the agent's folder, with `No, exit` marked: move to
   `Yes, I trust this folder` with the arrow keys before you press Enter.
4. Leave the terminal when you like, by pressing Ctrl-] three times within a
   second. smith answers
   `Left coder running. To return to it: smith attach coder`, and Claude Code
   goes on working.

Whatever follows `--` on the command is given to Claude Code each time it
starts, so that is where Claude Code's own options go:

    smith new coder --folder ~/agents/coder --claude -- --continue

`claude --help` lists them, in a shell opened with `smith shell coder`. Two
cautions. Any program on the machine can read the options, in the list of
processes, so never put a key among them. And Claude Code ends at once if it
is told to continue a conversation in a folder where it has had none, so make
the agent without `--continue`, have a first conversation, and add the option
afterwards.

To change the options, run `smith new` again with the agent's name, its folder
and all the options you now want: the new ones take the place of the old. It
answers `From its next start it runs …`, and `smith restart coder` makes that
now.

### Claude Code in a Matrix room

With `--account`, a Claude Code agent has a Matrix account of its own, and you
write to it in an encrypted room, as to an agent that runs OpenCode:

    smith new coder --folder ~/agents/coder --claude --account @coder:example.org

The command makes the record and fetches Claude Code, as above, and then goes
through the same steps as in section 3: it logs the account in, waits for you
to start a direct chat with it in Element, and has you compare emoji once. Run
it with `--account` for a Claude Code agent that you have already, and that
agent is joined to Matrix; smith stops it for that and starts it again.

Attach to it once, with `smith attach coder`, to log in to Claude Code and to
say that you trust the folder. Until then your messages wait.

Section 4 then holds for it, with these differences:

- **`!now` stops what it is doing.** A message that you send while it works
  waits until it has finished, as with any agent. `!now` with text stops the
  work, as `!stop` does, and the agent reads the text at once, with all that it
  did before still in mind.
- **How much it asks you is for you to choose.** Left to itself, Claude Code
  starts in its auto mode, in which it judges most commands and changes itself
  and seldom asks. To be asked before most commands and every change to a file,
  make the agent with `-- --permission-mode default`, and to be asked before
  commands alone, with `-- --permission-mode acceptEdits`. Each request comes
  to the room, with its code, and stands at the terminal at the same time; the
  first answer counts. `run CODE` and `smith grant coder allow` work as in
  section 4.
- **Its plans come to the room too.** A plan that waits for your approval is
  shown as a request, which `yes CODE` approves. A question with set answers is
  answered as in section 4.
- **An open menu at the terminal holds your messages back.** If Claude Code has
  not taken up a message after two minutes, the room says so. It reads the
  message when the menu is closed.
- **It goes on with its last conversation** each time it starts, so leave
  `--continue` out of its options.
- **Its model is its own affair**, chosen with its option `--model` or in its
  settings. `smith model` and `smith pin` do not apply.

If you grant the machine's own `/etc/claude-code` to such an agent, or your
organisation sends Claude Code settings of its own, those take the place of
the settings that join it to the room, and it hears nothing from there.

An agent like this cannot be moved with `smith export` yet.

### Logging in

Claude Code needs a login of its own in each box. smith never copies yours
into a box, so the first time you attach, Claude Code asks how you want to log
in. Choose as you would on your own machine. Claude Code shows an address:
open it in a browser on any machine, log in there, and paste the code you are
given into the terminal.

The login is kept in the agent's record and belongs to that agent alone. A
grant, `claude-login true`, lets the record keep it from one start to the
next; `smith new --claude` gives the agent that grant. `smith creds coder`
says whether the agent is logged in, and never shows the login: the grant's
line reads `missing` until you have logged in, and `ok` afterwards.

`smith revoke coder claude-login true` deletes the login at once, whichever
way you made it. A Claude Code that is running may still hold it in memory
until you restart the agent, and the command says so. Without the grant, a
login made in the box is deleted each time the agent starts.

Do not choose a third-party platform at Claude Code's question and type a key
there, as it lets you for Amazon Bedrock. It keeps such a key in its settings,
where every command that it runs can read it, and smith does not count it as a
login. Grant the key as a variable, as below.

To use a key in place of a login, grant it as a variable. Put the key in a
file that only you can read, `~/.config/smith/tokens/anthropic`, then run:

    smith grant coder env ANTHROPIC_API_KEY=token:anthropic
    smith restart coder

Claude Code asks once, at the terminal, whether to use the key, with `No`
marked: choose `Yes`. Then revoke `claude-login`, which the agent no longer
needs; otherwise `smith doctor` goes on reporting that no login has been made.
Any other variable that Claude Code reads is granted in the same way, with its
value in a token file: the address of a gateway in `ANTHROPIC_BASE_URL`, for
example.

### What smith keeps for Claude Code

Everything Claude Code keeps is in one folder of the agent's record,
`/var/lib/smith/agents/coder/claude`, which only your account can read: its
settings, its plugins, its conversations and its login. The folder lasts
across restarts and upgrades, and `smith remove` deletes it with the rest of
the record. In the box it is `/var/lib/smith/claude`, and `~/.claude` there
leads to it. The rest of the box's home folder is made afresh at each start,
as for any agent.

In the box smith settles three things that Claude Code would otherwise decide
for itself: its folder is the one above, its shell is bash, and it does not
update itself. [CONFIGURATION.md](CONFIGURATION.md) lists the settings.

smith also gives Claude Code settings that nothing in the box can change, in
the box's own `/etc/claude-code/managed-settings.json`. They refuse Claude
Code's file tools a file called `secrets.txt`, anything in a folder called
`private`, and the agent's login, and they keep its shell and its folder as
smith set them. What Claude Code may do without asking you is not among them:
that stays yours to choose, in Claude Code's own settings or among its
options. If the machine has settings of its own in `/etc/claude-code` and you
want those in the box, grant the folder with
`smith grant coder bind /etc/claude-code:ro`. They then take the place of
smith's, whole.

The commands that Claude Code runs are kept from its login by the box's
restriction, as an OpenCode agent's commands are kept from OpenCode's
password. [SECURITY-MODEL.md](SECURITY-MODEL.md) says how far that goes.

### What Claude Code's plugins need

smith does not carry Claude Code's plugins. A
plugin that you install from inside Claude Code is kept in the agent's folder
above. What a plugin needs from outside that folder, you grant as you grant
anything:

- a folder of files, with `smith grant coder bind PATH`, or `PATH:ro` if the
  plugin only reads them. It appears at the same path in the box. That holds
  for folders inside your own `~/.claude` too, such as `~/.claude/skills`,
  from the agent's next start; the whole of `~/.claude` cannot be granted,
  since the agent has a folder of its own there.
- a key or a token, with `smith grant coder token NAME`, which puts the file
  `~/.config/smith/tokens/NAME` in the box, read-only, or with
  `smith grant coder env VAR=token:NAME`, which gives Claude Code its value as
  a variable.
- a program, which must be in the box to run there. The box has the machine's
  `/usr`, and looks for programs in `/usr/local/bin`, `/usr/bin` and `/bin`. A
  program kept under your home folder is granted with its folder, and named by
  its whole path in the plugin's settings.

Before it starts Claude Code, smith looks for the program of each enabled
plugin's servers, and does not start the agent if one is not in the box: a
messaging plugin that cannot run would leave an agent that looks well and
hears nothing. `smith start coder` then names the plugin and the program.
Install the program on the machine, or grant the folder it is in; or turn the
plugin off, by writing `false` beside its name under `enabledPlugins` in
`/var/lib/smith/agents/coder/claude/settings.json`. smith cannot see whether a
plugin that starts also works, so look at the terminal the first time.

`smith shell coder` opens a shell in the box, where you can see whatever a
plugin will see. The box shares the machine's network, so a plugin reaches
whatever the machine reaches.

### A program of your own

    smith new job --folder ~/work/job --program /usr/bin/python3 -- serve.py

This makes an agent called `job` whose box runs the program you name, with the
arguments after `--`, in the agent's folder, as you. Give the program's whole
path. The program must be a file that the box has at that path: the box has
the machine's `/usr`, the agent's folder and the folders you grant, so a
script in the agent's folder will do. The program is given the variables you
granted, and `TERM` set to `xterm-256color`.

A program that ends is started again, as the next part says. For work that
runs once and ends, make the agent's program a shell, attach, and start the
work there; it goes on when you leave:

    smith new job --folder ~/work/job --program /usr/bin/bash

### The terminal, and starting and stopping

`smith attach` joins the one terminal that the program runs in, and the
program does not know who is attached. A terminal that arrives is shown the
program's latest output. The program is then told the size of your window,
which makes a program that draws the whole screen, as Claude Code does, draw
it again. Two terminals may be attached at once: both see the same, either may
type, and the window's size is that of whichever attached or was resized last.
Everything you type goes to the program, Ctrl-C included. Only Ctrl-] pressed
three times within a second leaves.

The program starts with the agent, with nobody attached, and `smith enable`
starts the agent at boot. If the program ends, smith starts it again: after a
second the first time, then after twice as long each time, up to a minute, and
after a second again once it has run for a minute. An attached terminal is
told so:

    [smith] The program stopped: it ended with exit status 1. It starts again
    in 2 seconds, or at once if you press a key.

So leaving Claude Code with `/exit` starts a new Claude Code. To end the
program for good, stop the agent. `smith stop job` closes the program's
terminal, as closing a terminal's window does. If the program is still there
ten seconds later, smith asks it to end, and ten seconds after that ends it.

`smith status`, `smith logs`, `smith shell`, `smith enable`, grants, bundles,
profiles, `smith creds` and `smith doctor` work as for any agent;
`smith status` shows what the agent runs where another agent's line shows its
model. What concerns Matrix or a model does not apply, and says so:
`smith model`, `smith pin` and `smith verify`, and the `room` and `allow`
grants. An agent keeps the kind it was made with. To change what an agent of
this kind runs, run `smith new` again with its name, its folder and the new
program or options.

### Moving a Claude Code agent from another launcher

smith moves nothing for you, and reads nothing of another launcher's. You can
move an agent yourself, in these steps. `OLD` stands for the folder where the
other launcher kept the agent's home.

1. Stop the agent in the other launcher. If it talks to you through a plugin,
   it must not run in two places at once.
2. Make the agent in smith with the same working folder, and stop it:

       smith new coder --folder ~/src/project --claude
       smith stop coder

3. Copy what Claude Code kept under the other launcher into the agent's folder
   in smith's record, which is yours to write. Claude Code needs the contents
   of the old `.claude` folder, and the old `.claude.json` file inside the new
   folder beside them. Leave the old login behind: the agent logs in again in
   its new box. If the old one had logged in with a key of the Anthropic
   Console, take the line `"primaryApiKey"` out of the copied `.claude.json`
   too.

       cp -a OLD/.claude/. /var/lib/smith/agents/coder/claude/
       cp -a OLD/.claude.json /var/lib/smith/agents/coder/claude/.claude.json
       rm -rf /var/lib/smith/agents/coder/claude/.credentials.json \
           /var/lib/smith/agents/coder/claude/backups

4. Claude Code files each conversation under `projects`, in a folder named
   after the working folder's path, with every character but the letters a to
   z and A to Z and the digits written as `-`; a very long name is cut, and a
   code added. smith gives the working folder the same path in the box as on
   the machine. If it had another path in the old launcher's container, Claude
   Code looks in another folder under `projects`. The surest way is to see
   which: start the agent once, say one thing to it, stop it, and move the old
   conversations, the files that end in `.jsonl`, into the folder that Claude
   Code has just made.
5. Grant what the old launcher gave the agent: its other folders, its keys and
   tokens, and what its plugins need, as above.
6. If the old launcher started Claude Code with options, give them after `--`,
   as above.
7. Start the agent, attach, and log in:

       smith start coder
       smith attach coder

   Then see that Claude Code finds its conversations, and that it has started
   its plugins.
