package cli

import (
	"os"
	"strings"
	"testing"

	"smith/internal/name"
	"smith/internal/rootd"
)

// requests says of each agent in Matrix how often it asked for leave,
// against the work that it did and since when, in numbers alone: what was
// asked, and the owner's answers, stay in the bridge's record. An agent
// that asks nothing here is passed over, and refused by name; a record that
// is a link is not read.
func TestRequestsAreCountedForTheOwner(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	w := newWatched(t, "")
	line := func(rest string) string { return `{"time":"2026-12-03T12:00:00Z",` + rest + "}\n" }
	asked := func(code, outcome string) string {
		return line(`"code":"`+code+`","kind":"permission","summary":"Permission `+code+`: shell a-private-command","outcome":"asked"`) +
			line(`"code":"`+code+`","kind":"permission","summary":"Permission","outcome":"`+outcome+`"`)
	}
	write(t, w.record("alice", "bridge", "requests.jsonl"), strings.Repeat(line(`"kind":"work"`), 7)+asked("KD", "allowed once")+asked("KE", "refused")+
		line(`"code":"QA","kind":"question","outcome":"asked"`)+line(`"code":"QA","kind":"question","outcome":"answered: private words"`))
	code, out := w.run("", "requests")
	if code != 0 {
		t.Fatal(out)
	}
	has(t, "requests", out, "alice: 2 permission requests in 7 pieces of work since 3 December 2026, 1 for every 3.5.\n  Of the requests, 1 allowed, 1 refused.\n  It also asked you 1 question.\n",
		"bob: nothing is recorded yet.\n", "A piece of work is one message of yours, in the room or at the terminal, that the agent has dealt with.\n")
	if strings.Contains(out, "private") || strings.Contains(out, "job: ") || strings.Contains(out, "cc: ") {
		t.Errorf("requests:\n%s", out)
	}
	if code, out := w.run("", "requests", "bob"); code != 0 || strings.Contains(out, "alice") {
		t.Errorf("one agent: %d\n%s", code, out)
	}
	for agent, want := range map[string]string{"job": "asks you nothing that could be counted here", "nobody": "there is no agent called nobody"} {
		if code, out := w.run("", "requests", agent); code == 0 || !strings.Contains(out, want) {
			t.Errorf("%s: %d\n%s", agent, code, out)
		}
	}
	secret := w.record("alice", "passphrase")
	record := w.record("bob", "bridge", "requests.jsonl")
	if err := os.Symlink(secret, record); err != nil {
		t.Fatal(err)
	}
	if code, out := w.run("", "requests", "bob"); code == 0 || !strings.Contains(out, "reading what bob has asked") {
		t.Errorf("a link in the record's place: %d\n%s", code, out)
	}
	for _, a := range []string{"alice", "bob", "half-made"} {
		w.root(rootd.Request{Op: "remove", Agent: a})
	}
	if code, out := w.run("", "requests"); code != 0 || !strings.Contains(out, "No agent here asks you anything in Matrix. Make one that does with "+name.Command()+" new.") {
		t.Errorf("no agent that asks: %d\n%s", code, out)
	}
}

// The count in words, where there is more of the one than of the other, or
// nothing of either.
func TestTheCountInWords(t *testing.T) {
	w := newWatched(t, "")
	work, ask := `{"time":"2026-12-03T12:00:00Z","kind":"work"}`+"\n", `{"time":"2026-12-03T12:00:00Z","code":"KD","kind":"permission","outcome":"asked"}`+"\n"
	for record, want := range map[string]string{
		work:                              "alice: 0 permission requests in 1 piece of work since 3 December 2026.\n",
		ask:                               "alice: 1 permission request in 0 pieces of work since 3 December 2026.\n  Of the requests, 1 waiting now.\n",
		work + ask:                        "alice: 1 permission request in 1 piece of work since 3 December 2026, 1 for each.\n",
		work + strings.Repeat(ask, 3):     "3 permission requests in 1 piece of work since 3 December 2026, 3 for each.\n",
		strings.Repeat(work, 1000) + ask:  "1 permission request in 1000 pieces of work since 3 December 2026, 1 for every 1000.\n",
		strings.Repeat(work, 3000) + ask:  "1 for every 3000.\n",
		strings.Repeat(work+ask, 2) + ask: "3 permission requests in 2 pieces of work since 3 December 2026, 1.5 for each.\n",
	} {
		write(t, w.record("alice", "bridge", "requests.jsonl"), record)
		if _, out := w.run("", "requests", "alice"); !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}
