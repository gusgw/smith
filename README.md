# smith

smith runs coding agents in containers and lets their owner talk to them from
Element, through end-to-end encrypted Matrix rooms. Each agent lives in its
own systemd-nspawn container and can use only what its owner has granted at
the terminal. The owner gives the agent work in Matrix and answers its
permission requests there, and the two can send each other files.

A box can also run Claude Code, or a program of your own, in place of the
agent that smith brings. smith then provides the box, the grants and a
terminal that lasts while you are away, and the program brings its own way of
talking to you.

It needs a Linux machine with systemd 254 or later, Linux 6.7 or later and
root, a Matrix homeserver, and a model endpoint that speaks the
OpenAI-compatible interface.
Packages are built for Debian, Ubuntu and Fedora, with a package recipe for
Arch Linux and a tarball for any other distribution.

**Status:** alpha. It works and is in daily use, and is tested on fresh Arch,
Debian, Ubuntu and Fedora machines, but it is young: read [what it protects,
and what it does not yet](docs/SECURITY-MODEL.md) before trusting an agent
with anything that matters.

- To install it and make an agent, follow [docs/GUIDE.md](docs/GUIDE.md),
  which is also in every release package as `GUIDE.md`. Every setting is
  described in [docs/CONFIGURATION.md](docs/CONFIGURATION.md), and what to
  do when something goes wrong in
  [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md).
- To contribute, see [CONTRIBUTING.md](CONTRIBUTING.md); to report a security
  fault, see [SECURITY.md](SECURITY.md).

## Use of AI

Most of smith's code, tests and documentation were written by an AI model,
Claude, made by Anthropic, under the direction of smith's maintainer, who is
responsible for them.

Licence: MIT.
