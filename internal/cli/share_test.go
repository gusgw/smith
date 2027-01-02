package cli

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"smith/internal/config"
	"smith/internal/rootd"
)

// served is env with the root service's folder of records, so that a test
// can leave there what an agent's key holder would.
func served(t *testing.T, input string) (*Env, string, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	dir, state := t.TempDir(), t.TempDir()
	sock := filepath.Join(dir, "root.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	s := &rootd.Server{Engine: &fakeEngine{running: map[string]bool{}}, StateDir: state, RunDir: t.TempDir(),
		GroupID: os.Getgid(), Command: func(rootd.Agent) []string { return []string{"/bin/true"} },
		InBox:  func(int32) bool { return false },
		Config: &config.Config{Model: config.Model{Name: "default-model"}},
		Users:  func(uid uint32) (*user.User, error) { return user.LookupId(strconv.FormatUint(uint64(uid), 10)) }}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Serve(ctx, l)
	var out, errb bytes.Buffer
	return &Env{In: bufio.NewReader(strings.NewReader(input)), Out: &out, Err: &errb, Socket: sock,
		Config: filepath.Join(dir, "missing.toml"), Root: func() bool { return false }}, state, &out, &errb
}

// The owner shares a room between agents without ever typing its id: the
// command finds the room that every named agent was invited to, as each
// one's key holder wrote it down, shows it with the name the homeserver
// gives it, made safe to print, and grants it to each only after a yes. A
// room that only some were invited to is not offered; an agent that shares
// the room already needs no invitation; and a room's id or name that is
// not what it should be is passed over.
func TestARoomIsSharedWithoutTypingItsID(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, state, out, errb := served(t, "n\ny\ny\n")
	for _, a := range []string{"alice", "bob", "carol"} {
		if _, err := call(e, rootd.Request{Op: "new", Agent: a, Folder: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
	}
	invite := func(agent, text string) {
		t.Helper()
		dir := filepath.Join(state, "agents", agent, "keyholder")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "invited.json"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const both, one = "!both:example.org", "!one:example.org"
	// The rooms that an agent shares, by its grants.
	shares := func(agent string) string {
		t.Helper()
		resp, err := call(e, rootd.Request{Op: "grants", Agent: agent})
		if err != nil {
			t.Fatal(err)
		}
		var rooms []string
		for _, g := range resp.Grants {
			if room, ok := strings.CutPrefix(g, "shared-room="); ok {
				rooms = append(rooms, room)
			}
		}
		return strings.Join(rooms, " ")
	}
	invite("alice", `[{"room":"`+both+`","name":"Plans\u001b[2J for two"},{"room":"`+one+`","name":"Only alice"},{"room":"not a room","name":"x"}]`)
	invite("bob", `[{"room":"`+both+`","name":"Plans"}]`)

	// Nothing to share: a room that one agent alone was invited to.
	if code := run(e, "share", "alice", "carol"); code == 0 || !strings.Contains(errb.String(), "no room has an invitation of yours waiting for every one of alice, carol") ||
		!strings.Contains(errb.String(), "To fix it: in Element, make an encrypted room and invite each agent's account to it") {
		t.Fatalf("with no room for both: %d %s", code, errb.String())
	}
	if code := run(e, "share", "alice"); code == 0 {
		t.Fatal("one agent shared a room with nobody")
	}
	errb.Reset()

	// Asked, and answered no: nothing is granted.
	if code := run(e, "share", "alice", "bob"); code != 0 {
		t.Fatalf("share: %s", errb.String())
	}
	text := out.String()
	if !strings.Contains(text, `You have invited alice, bob to the room "Plans\x1b[2J for two" (`+both+`).`) || strings.Contains(text, "\x1b") ||
		strings.Contains(text, one) || !strings.Contains(text, "Not shared.") {
		t.Fatalf("the offer: %q", text)
	}
	if got := shares("alice") + shares("bob"); got != "" {
		t.Fatalf("granted after a no: %q", got)
	}
	out.Reset()

	// Answered yes: each is granted the room, and the command says who
	// shares it.
	if code := run(e, "share", "alice", "bob"); code != 0 {
		t.Fatalf("share: %s", errb.String())
	}
	for _, a := range []string{"alice", "bob"} {
		if got := shares(a); got != both {
			t.Fatalf("%s shares %q", a, got)
		}
	}
	if !strings.Contains(out.String(), "Done; each agent joins the room within a minute.") {
		t.Fatalf("it says %q", out.String())
	}
	out.Reset()

	// A third agent is brought in: the two that share the room have no
	// invitation any more, and need none.
	invite("alice", `[]`)
	invite("bob", `[]`)
	invite("carol", `[{"room":"`+both+`","name":"Plans"}]`)
	if code := run(e, "share", "carol", "alice", "bob"); code != 0 {
		t.Fatalf("share: %s", errb.String())
	}
	if got := shares("carol"); got != both {
		t.Fatalf("carol shares %q", got)
	}
}
