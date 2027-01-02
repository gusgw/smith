# Build and checks. The program's name comes from internal/name.
NAME    := $(shell sed -n 's/^const Default = "\(.*\)"/\1/p' internal/name/name.go)
MODULE  := $(shell go list -m)
VERSION ?= $(shell git describe --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X $(MODULE)/internal/version.Version=$(VERSION)
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
# The key holder is built static against musl, with Zig as its C compiler
# (cargo-zigbuild), so that one release runs on any Linux; zig and
# cargo-zigbuild must be on PATH. A package built on the system it is for,
# such as the Arch package, builds it for the system's own C library
# instead, with make build KH_NATIVE=1.
KH_TARGET := x86_64-unknown-linux-musl
ifdef KH_NATIVE
KH_BUILD := KEYHOLDER_VERSION=$(VERSION) cargo build --release --locked
KH_OUT   := matrix/target/release/keyholder
KH_CHECK := true
else
KH_BUILD := KEYHOLDER_VERSION=$(VERSION) cargo zigbuild --release --target $(KH_TARGET)
KH_OUT   := matrix/target/$(KH_TARGET)/release/keyholder
KH_CHECK := file bin/$(NAME)-matrix | grep -q 'statically linked' || { echo 'key holder is not static'; exit 1; }
endif

.PHONY: build test test-homeserver test-matrix test-element lint check oldest-rust clean install uninstall release packages

# Targets of your own, if you have any.
-include dev.mk

build:
	mkdir -p bin
	$(GOBUILD) -o bin/$(NAME) ./cmd/cli
	$(GOBUILD) -o bin/$(NAME)d ./cmd/rootd
	$(GOBUILD) -o bin/$(NAME)-bridge ./cmd/bridge
	$(GOBUILD) -o bin/$(NAME)-judge ./cmd/judge
	$(GOBUILD) -o bin/$(NAME)-ssh ./cmd/sshfilter
	$(GOBUILD) -o bin/$(NAME)-supervisor ./cmd/supervisor
	$(GOBUILD) -o bin/$(NAME)-restrict ./cmd/restrict
	cd matrix && $(KH_BUILD)
	cp $(KH_OUT) bin/$(NAME)-matrix
	$(KH_CHECK)

# The OpenCode contract tests run against the pinned release, downloaded and
# checked once by scripts/fetch-opencode.sh, and the tests that run Claude
# Code against its pinned release, which scripts/fetch-claude.sh fetches.
test:
	scripts/fetch-opencode.sh >/dev/null
	scripts/fetch-claude.sh >/dev/null
	OPENCODE_BIN="$$(scripts/fetch-opencode.sh)" CLAUDE_BIN="$$(scripts/fetch-claude.sh)" go test -race ./...
	cd matrix && cargo test

test-homeserver:
	test/homeserver/selftest.sh

# The key holder's failure tests, run against the static
# program that build makes and a fresh local test homeserver. They take a few
# minutes; KEYHOLDER_SLOW_TESTS=1 adds the hour-long late-key case.
test-matrix: build
	set -e; eval "$$(test/homeserver/start.sh)"; \
	trap '$(CURDIR)/test/homeserver/stop.sh "$$TEST_HOMESERVER_DIR"' EXIT; \
	cd matrix && KEYHOLDER_BIN="$(CURDIR)/bin/$(NAME)-matrix" cargo test --test delivery --test service --test setup -- --test-threads=1 --nocapture

# The tests that drive a real Element with a script (test/element/README.md).
test-element:
	test/element/run.sh

# staticcheck: go install honnef.co/go/tools/cmd/staticcheck@latest
# cargo audit: cargo install --locked cargo-audit (it fetches the RustSec
# advisory list each run; warnings about unmaintained crates do not fail it).
STATICCHECK ?= $(or $(shell command -v staticcheck),$(shell go env GOPATH)/bin/staticcheck)

lint:
	test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet ./...
	$(STATICCHECK) ./...
	cd matrix && cargo fmt --check && cargo clippy --all-targets -- -D warnings
	cd matrix && cargo audit

check: lint test build

# The key holder built natively with the oldest Rust its Matrix library
# supports, as a distribution's package may build it: newer compilers prove
# more on their own, so a build that passes on them can fail on this one.
# rustup toolchain install $(OLDEST_RUST) --profile minimal
OLDEST_RUST ?= 1.96.0
oldest-rust:
	cd matrix && KEYHOLDER_VERSION=$(VERSION) cargo +$(OLDEST_RUST) build --release --locked

# A package to install from on any x86-64 Linux machine, with nothing to
# build there: the programs, the install and removal scripts, the guide, the
# security model, the README, the licence and the Guix package, with the
# package's SHA-256
# beside it.
RELEASE := $(NAME)-$(VERSION)-linux-x86_64

release: build
	rm -rf dist/$(RELEASE) && mkdir -p dist/$(RELEASE)/bin
	cp bin/$(NAME) bin/$(NAME)d bin/$(NAME)-bridge bin/$(NAME)-judge bin/$(NAME)-matrix bin/$(NAME)-supervisor bin/$(NAME)-restrict bin/$(NAME)-ssh dist/$(RELEASE)/bin/
	cp scripts/install.sh scripts/uninstall.sh README.md LICENSE docs/GUIDE.md docs/SECURITY-MODEL.md docs/CONFIGURATION.md docs/TROUBLESHOOTING.md dist/$(RELEASE)/
	sed 's/@VERSION@/$(VERSION)/' packaging/guix/guix.scm > dist/$(RELEASE)/guix.scm
	tar -C dist --owner=0 --group=0 -czf dist/$(RELEASE).tar.gz $(RELEASE)
	cd dist && sha256sum $(RELEASE).tar.gz > $(RELEASE).tar.gz.sha256
	@echo "made dist/$(RELEASE).tar.gz"

# Debian and Fedora packages of the release's programs, each with its
# SHA-256 beside it, made by nfpm, which needs no Debian or Fedora tools:
#   go install github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.48.0
# Their versions must be a release's, such as 0.2.4. The maintainer is the
# git author, unless MAINTAINER is given.
MAINTAINER ?= $(shell git config user.name) <$(shell git config user.email)>

packages: release
	@echo "$(VERSION)" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$' || { echo "packages need a release's version: make packages VERSION=X.Y.Z" >&2; exit 1; }
	rm -rf dist/pkg
	for p in deb:/usr/lib rpm:/usr/libexec; do \
	  mkdir -p dist/pkg/$${p%%:*}; \
	  for f in nfpm.yaml postinstall.sh preremove.sh postremove.sh needrestart.conf; do \
	    sed -e 's/@NAME@/$(NAME)/g' -e 's/@VERSION@/$(VERSION)/g' -e 's/@RELEASE@/$(RELEASE)/g' \
	        -e 's/@MAINTAINER@/$(MAINTAINER)/g' -e "s|@LIBDIR@|$${p#*:}/$(NAME)|g" \
	        -e "s|@PKG@|dist/pkg/$${p%%:*}|g" packaging/nfpm/$$f.in > dist/pkg/$${p%%:*}/$$f; done; \
	  nfpm package -f dist/pkg/$${p%%:*}/nfpm.yaml -p $${p%%:*} -t dist/; done
	cd dist && for p in $(NAME)_$(VERSION)-1_amd64.deb $(NAME)-$(VERSION)-1.x86_64.rpm; do sha256sum $$p > $$p.sha256; done
	@echo "made dist/$(NAME)_$(VERSION)-1_amd64.deb and dist/$(NAME)-$(VERSION)-1.x86_64.rpm"

# sudo make install, then sudo NAME setup.
install:
	scripts/install.sh $(NAME)

uninstall:
	scripts/uninstall.sh $(NAME)

clean:
	rm -rf bin dist matrix/target
