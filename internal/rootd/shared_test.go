package rootd

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// said is what an agent's key holder says of itself.
func saidOf(owner, user, self string) string {
	return fmt.Sprintf(`{"logged_in":true,"owner":%q,"user_id":%q,"self":%q}`, owner, user, self)
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The agents that hold the grant for one room are each given the others:
// the account and the identity that each one's own key holder recorded, for
// its key holder, and the name, for its bridge. A caller names an agent and
// a room, never a key. An agent of another owner, and one whose key holder
// has recorded no identity, is given to nobody, and the owner is told why.
// A revoke takes an agent out of the others' lists, and so does removing it.
func TestAgentsThatShareARoomAreGivenEachOther(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	k := func(c string) string { return strings.Repeat(c, 42) + "8" }
	u := &fakeUnits{of: map[string]string{
		"alice": saidOf("@o:example.org", "@alice:example.org", k("a")),
		"bob":   saidOf("@o:example.org", "@bob:example.org", k("b")),
		"carol": saidOf("@else:example.org", "@carol:example.org", k("c")),
		"dan":   saidOf("@o:example.org", "@dan:example.org", ""),
		"erin":  saidOf("@o:example.org", "@erin:example.org", "../../etc/passwd"),
	}}
	r.s.Units = u
	for a := range u.of {
		if resp := r.do(t, Request{Op: "new", Agent: a, Folder: t.TempDir()}); !resp.OK {
			t.Fatal(resp.Error)
		}
	}
	const room, other = "!shared:example.org", "!other:example.org"
	grant := func(op, agent, room string) Response {
		t.Helper()
		resp := r.do(t, Request{Op: op, Agent: agent, Kind: "shared-room", Value: room})
		if !resp.OK {
			t.Fatalf("%s %s: %s", op, agent, resp.Error)
		}
		return resp
	}
	keys := func(a string) string { return read(t, r.s.sharedKeysFile(a)) }
	names := func(a string) string { return read(t, r.s.sharedNamesFile(a)) }

	resp := grant("grant", "alice", room)
	if !resp.Changed || !resp.Live || len(resp.Notes) != 1 || resp.Notes[0] != "alice shares "+room+" with no other agent yet" {
		t.Fatalf("the first grant: %+v", resp)
	}
	if keys("alice") != room+"\n" || names("alice") != room+"\n" {
		t.Fatalf("alone in the room: %q %q", keys("alice"), names("alice"))
	}
	resp = grant("grant", "bob", room)
	if strings.Join(resp.Notes, "; ") != "alice shares "+room+" with bob; bob shares "+room+" with alice" || len(resp.Warnings) != 0 {
		t.Fatalf("the second grant: %+v", resp)
	}
	if got, want := keys("alice"), room+"\n"+room+" @bob:example.org "+k("b")+"\n"; got != want {
		t.Fatalf("alice's key holder is given %q, want %q", got, want)
	}
	if got, want := names("alice"), room+"\n"+room+" bob @bob:example.org\n"; got != want {
		t.Fatalf("alice's bridge is given %q, want %q", got, want)
	}
	if got, want := keys("bob"), room+"\n"+room+" @alice:example.org "+k("a")+"\n"; got != want {
		t.Fatalf("bob's key holder is given %q, want %q", got, want)
	}
	for _, f := range []string{r.s.sharedKeysFile("alice"), r.s.sharedNamesFile("alice")} {
		if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o640 {
			t.Fatalf("%s: %v %v", f, fi, err)
		}
	}

	// Another owner's agent, and two with no identity recorded, join the
	// room's grant: nobody is given them, nor they anybody of another owner.
	for a, why := range map[string]string{"carol": "carol belongs to another owner",
		"dan": "the key holder of dan has not recorded its own identity", "erin": "the key holder of erin has not recorded its own identity"} {
		resp := grant("grant", a, room)
		if !strings.Contains(strings.Join(resp.Warnings, "\n"), "alice does not yet take "+a+" for one of your agents: "+why) {
			t.Errorf("granting %s: %+v", a, resp)
		}
	}
	if strings.Contains(keys("alice")+keys("bob"), "carol") || strings.Contains(keys("alice"), "dan") || strings.Contains(keys("alice"), "erin") ||
		strings.Contains(keys("alice"), "passwd") {
		t.Fatalf("alice is given %q", keys("alice"))
	}
	if keys("carol") != room+"\n" {
		t.Fatalf("carol, of another owner, is given %q", keys("carol"))
	}
	// One without an identity of its own recorded is still given the others.
	if got, want := names("dan"), room+"\n"+room+" alice @alice:example.org\n"+room+" bob @bob:example.org\n"; got != want {
		t.Fatalf("dan's bridge is given %q, want %q", got, want)
	}

	// Once its key holder has recorded its identity, granting the room
	// again, which changes no grant, brings the lists up to date.
	u.mu.Lock()
	u.of["dan"] = saidOf("@o:example.org", "@dan:example.org", k("d"))
	u.mu.Unlock()
	if resp := grant("grant", "dan", room); resp.Changed || !strings.Contains(strings.Join(resp.Notes, "; "), "alice shares "+room+" with bob, dan") {
		t.Fatalf("granting again: %+v", resp)
	}
	if !strings.Contains(keys("alice"), room+" @dan:example.org "+k("d")+"\n") {
		t.Fatalf("alice is given %q", keys("alice"))
	}

	// Each room has its own agents.
	grant("grant", "alice", other)
	grant("grant", "dan", other)
	if got, want := names("alice"), room+"\n"+room+" bob @bob:example.org\n"+room+" dan @dan:example.org\n"+other+"\n"+other+" dan @dan:example.org\n"; got != want {
		t.Fatalf("with two rooms alice's bridge is given %q, want %q", got, want)
	}

	// A revoke, and the removal of an agent, take it from the others.
	if resp := grant("revoke", "bob", room); !resp.Changed {
		t.Fatalf("the revoke: %+v", resp)
	}
	if keys("bob") != "" || strings.Contains(keys("alice"), "bob") || strings.Contains(names("dan"), "bob") {
		t.Fatalf("after the revoke: bob %q, alice %q", keys("bob"), keys("alice"))
	}
	if resp := r.do(t, Request{Op: "remove", Agent: "dan"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if strings.Contains(keys("alice")+names("alice"), "dan") {
		t.Fatalf("after the removal: %q", keys("alice"))
	}
}

// A room is an agent's own, with its owner, or one that it shares, and
// never both: in the one it takes every message of the owner's for itself,
// and in the other only what is addressed to it.
func TestARoomIsAnAgentsOwnOrShared(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	for _, c := range []struct{ first, then string }{{"room", "shared-room"}, {"shared-room", "room"}} {
		room := "!" + c.first + ":example.org"
		if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: c.first, Value: room}); !resp.OK {
			t.Fatal(resp.Error)
		}
		resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: c.then, Value: room})
		if resp.OK || !strings.Contains(resp.Error, "alice already has that room as "+c.first+"; revoke it first") ||
			!strings.Contains(resp.Error, "revoke alice "+c.first+" "+room) {
			t.Errorf("%s then %s: %+v", c.first, c.then, resp)
		}
		// Revoked as the one, it may be granted as the other.
		r.do(t, Request{Op: "revoke", Agent: "alice", Kind: c.first, Value: room})
		if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: c.then, Value: room}); !resp.OK {
			t.Errorf("after the revoke: %+v", resp)
		}
	}
	// Only the rooms of its own are in the list that a key holder from
	// before shared rooms reads.
	if got := read(t, r.s.record("alice").RoomsFile()); got != "!shared-room:example.org\n" {
		t.Fatalf("the rooms of its own: %q", got)
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "alice", Kind: "shared-room", Value: "not a room"}); resp.OK {
		t.Fatal("something that is no room id was granted")
	}
}
