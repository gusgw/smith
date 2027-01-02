package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smith/internal/opencode"
	"smith/internal/tally"
	"smith/test/standin"
)

// countOf is the bridge's record of requests in a folder, and its count.
func countOf(t *testing.T, dir string) (string, tally.Tally) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "requests.jsonl"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b), tally.Count(b)
}

// Each message of the owner's that the agent has dealt with is counted once
// in the bridge's record, from the room or the terminal: not what the agent
// did of its own accord, nor what the bridge had it do again, nor the same
// end seen twice, as after a restart. The line holds a time and no word. In
// a record that an older release kept, the count begins where the counting
// did.
func TestTheWorkIsCounted(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	work := func(want int) {
		t.Helper()
		if text, n := countOf(t, r.dir); n.Work != want {
			t.Errorf("%d pieces of work are counted, want %d:\n%s", n.Work, want, text)
		}
	}
	r.say(t, "private words of the owner's")
	r.agent.answered = []Answer{{Turn: "msg_1", FromRoom: true, Replied: true, TextID: "t1", Text: "x"}}
	r.b.TurnEnded(ctx)
	work(1)
	r.b.TurnEnded(ctx)
	r.build(t)
	r.b.TurnEnded(ctx)
	work(1)
	r.b.state.StandsFor = map[string]string{"msg_again": "msg_1"}
	r.agent.answered = []Answer{{Turn: "msg_2", Replied: true}, {Turn: "msg_2", Own: true, Replied: true}, {Turn: "msg_again", FromRoom: true, Replied: true},
		{Turn: "msg_3", FromRoom: true, Replied: true, TextID: "t2"}}
	r.b.TurnEnded(ctx)
	work(3)
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	if _, n := countOf(t, r.dir); n.Asked != 1 || n.Waiting != 1 {
		t.Errorf("a request that waits: %+v", n)
	}
	r.say(t, "yes "+code)
	text, n := countOf(t, r.dir)
	if n.Work != 3 || n.Asked != 1 || n.Allowed != 1 || n.Waiting != 0 || !n.Since.Equal(r.now) {
		t.Errorf("after the answer: %+v\n%s", n, text)
	}
	if strings.Contains(text, "private words") || !strings.Contains(text, `{"time":"2026-11-08T12:00:00Z","kind":"work"}`+"\n") {
		t.Errorf("the record holds more of the work than when it ended:\n%s", text)
	}

	old := newRig(t)
	path := filepath.Join(old.dir, "requests.jsonl")
	os.WriteFile(path, []byte(`{"time":"2026-10-01T12:00:00Z","code":"KD","kind":"permission","summary":"Permission KD: shell x","outcome":"asked"}`+"\n"), 0o600)
	for range 2 {
		old.build(t)
	}
	text, n = countOf(t, old.dir)
	if strings.Count(text, `"kind":"work-counted"`) != 1 || n.Asked != 0 || !n.Since.Equal(old.now) {
		t.Errorf("an older record: %+v\n%s", n, text)
	}
}

// With the real OpenCode: two messages from the room, one of which needed
// leave, a message that the owner typed at the terminal, a command in the
// background that wakes the agent when it ends, a restart, and one message
// more are four pieces of work and one request.
func TestEndToEndTheWorkIsCounted(t *testing.T) {
	m := newMachine(t)
	m.on(t)
	m.model.SetScript(standin.Script{Replies: []standin.Reply{
		when("push it", shell("git push --force origin main")), when("push it", reply("Pushed, or tried to.")), when("push it", standin.Reply{Text: "Done."}),
		when("build it", call("shell", map[string]any{"command": "sleep 1; echo broken", "description": "build", "background": true})),
		when("build it", reply("The build is running.")), when("build it", standin.Reply{Text: "Done."}), {Text: "The build has failed."},
		when("typed here", standin.Reply{Text: "Seen at the terminal."}),
		when("after a restart", reply("Back again.")), {Text: "Done."},
	}})
	counted := func(what string, work int) {
		t.Helper()
		m.until(t, what+" in the record", func() bool { _, n := countOf(t, m.state); return n.Work >= work })
		m.idle(t)
		time.Sleep(200 * time.Millisecond)
		if text, n := countOf(t, m.state); n.Work != work {
			t.Errorf("%s: %d pieces of work are counted, want %d:\n%s", what, n.Work, work, text)
		}
	}
	m.owner("push it")
	req := m.waitSend(t, `Permission needed \(code [A-Z]{2}\)`)
	m.owner("yes " + codeRe.FindStringSubmatch(req.Body)[1])
	m.waitSend(t, `^Pushed, or tried to\.$`)
	counted("the first message", 1)
	m.owner("build it")
	m.waitSend(t, `^The build has failed\.$`)
	counted("the second, and what came of it", 2)
	m.owner("!status")
	if err := m.agent.C.Prompt(context.Background(), m.agent.SessionID, opencode.Prompt{ID: "msg_typed0000000000000000", Text: "typed here"}); err != nil {
		t.Fatal(err)
	}
	counted("what was typed at the terminal", 3)
	m.off()
	m.on(t)
	m.owner("after a restart")
	m.waitSend(t, `^Back again\.$`)
	counted("a message after a restart", 4)
	text, n := countOf(t, m.state)
	if n.Asked != 1 || n.Allowed != 1 || n.Waiting != 0 || n.Questions != 0 {
		t.Errorf("the requests: %+v\n%s", n, text)
	}
	for _, words := range []string{"push it", "build it", "typed here", "after a restart"} {
		if strings.Contains(text, words) {
			t.Errorf("the record holds the owner's words %q:\n%s", words, text)
		}
	}
}

// With Claude Code it is the same: a message from the room and what was
// typed at the terminal are a piece of work each, and what it says when a
// command that it left behind has ended is none.
func TestClaudeCodesWorkIsCounted(t *testing.T) {
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	r.say(t, "start a job")
	_, event := c.message(1)
	c.takes("p1", event)
	c.replies("It runs.")
	c.hook(map[string]any{"hook_event_name": "Stop", "prompt_id": "p1", "last_assistant_message": "It runs.", "background_tasks": []any{map[string]any{"id": "b"}}})
	c.hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt_id": "p2", "prompt": "<task-notification>\n<task-id>b</task-id>"})
	c.stops("p2", "The job has ended.")
	until(t, "word of the job", func() bool { return r.said("The job has ended.") })
	c.hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt_id": "p3", "prompt": "typed at the terminal"})
	c.stops("p3", "An answer for the terminal.")
	until(t, "two pieces of work", func() bool { _, n := countOf(t, r.dir); return n.Work >= 2 })
	time.Sleep(100 * time.Millisecond)
	if text, n := countOf(t, r.dir); n.Work != 2 || strings.Contains(text, "typed at") {
		t.Errorf("%d pieces of work are counted, want 2:\n%s", n.Work, text)
	}
}
