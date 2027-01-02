package cli

import (
	"os"
	"strings"
	"testing"

	"smith/internal/rootd"
)

// Written by the checker of shared rooms. The troubleshooting page says that
// running the share command again with the same agents "changes no grant and
// brings each agent's list of the others up to date", which is what puts
// right an agent that had not recorded its identity when the room was
// shared. By then every agent has joined the room, so none has an
// invitation left.
func TestCheckSharingAgainBringsTheListsUpToDate(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	e, _, out, errb := served(t, "y\n")
	for _, a := range []string{"alice", "bob"} {
		if _, err := call(e, rootd.Request{Op: "new", Agent: a, Folder: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		if _, err := call(e, rootd.Request{Op: "grant", Agent: a, Kind: "shared-room", Value: "!both:example.org"}); err != nil {
			t.Fatal(err)
		}
	}
	if code := run(e, "share", "alice", "bob"); code != 0 || !strings.Contains(out.String(), "!both:example.org") {
		t.Fatalf("two agents that share a room already: exit %d, %s%s", code, out.String(), errb.String())
	}
}
