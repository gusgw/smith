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
- **A new Matrix account for each agent**, with a password, or your
  homeserver's registration secret, with which smith makes the account.
  Never give an agent an account that a person or another program uses.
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
     In Element on a computer, choose the **+** beside the list of rooms,
     then **Start new chat**. Type the agent's Matrix id and choose **Go**.
     If Element waits for a first message before it invites the agent, send
     one, such as `hello`; the agent never sees it. smith then asks
     `Grant the room !…? [y/N]`. Type `y` and press Enter.
   - **`4. Comparing emoji, so that you and the agent trust each other.`** In
     Element, open the direct chat and click the agent's name at the top of
     it. In the panel that opens, choose **People** if it is shown, then the
     agent, then **Verify**, then **Verify by emoji**. Element shows seven
     emoji with their names, and smith shows the agent's seven. If they are
     the same and in the same order, choose **They match** in Element and
     type `yes` at the terminal; smith answers `Verified.` If they differ,
     choose **They don't match** and type `no`. Nothing is then trusted, and
     you can try again by running the same `smith new` command.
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

The agent holds your messages in three cases. In the first two it can say
nothing in the room, because the wrong person might read it: the agent simply
stops answering there, even `!status`. `smith status` and `smith doctor` at
the terminal say why. In the third it tells you in the room.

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
