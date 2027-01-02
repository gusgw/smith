# Contributing

Thank you for helping. smith is alpha software with one maintainer, so
please start with an issue before writing much code: it saves you work if
the change is already planned or does not fit.

## Building and testing

You need Go, Rust, Zig and `cargo-zigbuild`; the key holder is built
statically with Zig as its C compiler, so that one release runs on any
Linux. `make build` builds every program into `bin/`, and `make check`
builds, lints and runs the tests. `make lint` needs `staticcheck` and
`cargo-audit`; the Makefile says how to install them. `make packages
VERSION=X.Y.Z` builds the release tarball and the Debian and Fedora
packages, with nfpm.

Some tests need more:

- **The Matrix tests** run against a disposable Synapse homeserver, which
  `test/homeserver/start.sh` installs with `uv` and starts on a local port.
- **The installation tests** (`test/install`, `test/packages`) make fresh
  virtual machines with QEMU and KVM.
- **The Element tests** (`make test-element`) drive a real Element in a
  headless browser; [test/element/README.md](test/element/README.md) says how.

Tests that change the system, such as starting boxes, run as root on a test
machine, never on one you rely on.

## Changes

- **Every change comes with tests,** and `make check` passes.
- **One change per pull request,** with a description that says what it
  does and why, and anything it touches outside the repository.
- **Commit messages** have a short summary line, then what changed and why,
  and name the issue, for example `Closes #12.`
- **The program's name** is defined once, in `internal/name`, and a test
  fails if it is written anywhere else in the code.
- **Writing,** in code comments and documentation, is plain British
  English, in full sentences.

## Conduct and security

Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md).
Report a security fault privately, as [SECURITY.md](SECURITY.md) describes,
not in an issue.
