package rootd

import (
	"os"
	"strings"
	"testing"
)

// Written by the checker of shared rooms. Starting one agent writes again
// the lists of every agent that it shares a room with, from what each key
// holder answers at that moment. If one cannot be asked just then, as when
// the machine is short of memory, its last known identity must not be
// dropped: the others would take it for a stranger and stop acting in the
// room, until the owner had run a command that nothing tells them of.
func TestCheckAKeyHolderThatCannotBeAskedIsNotMadeAStranger(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	k := func(c string) string { return strings.Repeat(c, 42) + "8" }
	u := &fakeUnits{of: map[string]string{
		"alice": saidOf("@o:example.org", "@alice:example.org", k("a")),
		"bob":   saidOf("@o:example.org", "@bob:example.org", k("b")),
	}}
	r.s.Units = u
	const room = "!shared:example.org"
	for _, a := range []string{"alice", "bob"} {
		if resp := r.do(t, Request{Op: "new", Agent: a, Folder: t.TempDir()}); !resp.OK {
			t.Fatal(resp.Error)
		}
		if resp := r.do(t, Request{Op: "grant", Agent: a, Kind: "shared-room", Value: room}); !resp.OK {
			t.Fatal(resp.Error)
		}
	}
	if !strings.Contains(read(t, r.s.sharedKeysFile("alice")), "@bob:example.org") {
		t.Fatal("bob is not in alice's list to begin with")
	}
	// Bob's key holder runs and is well, but cannot be asked at this moment.
	u.mu.Lock()
	u.of["bob"] = "systemd-run: Failed to start transient service unit"
	u.mu.Unlock()
	resp := r.do(t, Request{Op: "start", Agent: "alice"})
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	if got := read(t, r.s.sharedKeysFile("alice")); !strings.Contains(got, "@bob:example.org") {
		t.Fatalf("alice's key holder is given %q, so bob is a stranger to it now, and the start said %q", got, resp.Warnings)
	}
}
