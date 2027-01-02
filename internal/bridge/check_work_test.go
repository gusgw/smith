package bridge

import (
	"context"
	"slices"
	"testing"
	"time"
)

// An agent made by this release has all that it asked counted: also what it
// asked in its first piece of work, when it is restarted before that has
// ended, as when its owner gives it a grant that applies from the next
// start. Only a record that an older release kept begins anew.
func TestCheckWhatANewAgentAskedBeforeARestartIsCounted(t *testing.T) {
	r := newRig(t)
	r.say(t, "the first thing to do")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push"}})
	r.say(t, "yes "+code)
	r.ask(t, Request{ID: "per2", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	if _, n := countOf(t, r.dir); n.Asked != 2 || n.Allowed != 1 || n.Waiting != 1 {
		t.Fatalf("before the restart: %+v", n)
	}
	r.build(t)
	r.agent.answered = []Answer{{Turn: "msg_1", FromRoom: true, Replied: true, TextID: "t1", Text: "x"}}
	r.b.TurnEnded(context.Background())
	if text, n := countOf(t, r.dir); n.Work != 1 || n.Asked != 2 || n.Allowed != 1 {
		t.Errorf("after the restart: %+v\n%s", n, text)
	}
}

// The builder's TestClaudeCodesWorkIsCounted fails now and then on a slow
// machine, and this is why. Until the bridge has once looked at what has
// ended, it goes back no further than the newest end: if a second turn ends
// before it looks at the first, as when a command in the background ends at
// once, the first is neither counted nor, if it was answered in plain text,
// passed on to the room.
func TestCheckTwoTurnsThatEndBeforeTheFirstLookAreBothSeen(t *testing.T) {
	r := newRig(t)
	c := &Claude{Now: time.Now}
	if err := c.Load(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	c.r.Turns = []claudeTurn{
		{ID: "msg_1", FromRoom: true, Room: "!a:example.org", Text: "The first answer.", End: "end-1", Outcome: claudeDone},
		{ID: "msg_2", FromRoom: true, Room: "!a:example.org", Text: "The second answer.", End: "end-2", Outcome: claudeDone},
	}
	r.build(t)
	r.b.agent = c
	r.b.TurnEnded(context.Background())
	if text, n := countOf(t, r.dir); n.Work != 2 {
		t.Errorf("%d pieces of work are counted, want 2:\n%s", n.Work, text)
	}
	var said []string
	for _, s := range r.room.sends {
		said = append(said, s.Body)
	}
	if !slices.Contains(said, "The first answer.") || !slices.Contains(said, "The second answer.") {
		t.Errorf("the room was told %q", said)
	}
}
