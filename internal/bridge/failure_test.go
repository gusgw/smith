package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A failed turn is reported in the room once, even through a restart of
// the bridge, and its answer is not asked for again. A turn begun at the
// terminal fails there.
func TestAFailedTurnIsReportedOnce(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.say(t, "hello")
	r.agent.lastID, r.agent.lastText = "msg_half", "Half an ans"
	r.agent.failure = Failure{ID: "msg_f1", Reason: "No endpoints found\n  for example/model.", FromRoom: true}
	prompts := len(r.agent.prompts)
	r.b.TurnEnded(ctx)
	r.b.TurnFailed(ctx)
	if got := r.room.last(); got.Request != "failed-msg_f1" || !strings.Contains(got.Body, "\n\n    No endpoints found for example/model.\n\n") ||
		strings.Contains(got.Body, "pinned") {
		t.Fatalf("told %+v", got)
	}
	n := r.sent()
	r.b.TurnFailed(ctx)
	r.build(t)
	r.b.ToolsConnected()
	r.b.CatchUp(ctx)
	if r.sent() != n || len(r.agent.prompts) != prompts {
		t.Fatalf("after telling once: %d more sends, prompts %v", r.sent()-n, r.agent.prompts[prompts:])
	}
	r.agent.failure = Failure{ID: "msg_f2", Reason: "Busy."}
	r.b.TurnFailed(ctx)
	if r.sent() != n {
		t.Fatalf("a turn begun at the terminal was reported: %q", r.room.last().Body)
	}
}

// A turn that failed while the bridge was away is reported when it is back,
// and an agent whose model is pinned is told of the pin.
func TestAFailureUnseenIsReportedAtTheNextStart(t *testing.T) {
	r := newRig(t)
	r.say(t, "hello")
	r.build(t)
	r.b.cfg.Pin = "coreweave at int4, through OpenRouter"
	r.agent.failure = Failure{ID: "msg_f1", FromRoom: true}
	r.b.ToolsConnected()
	r.b.CatchUp(context.Background())
	got := r.room.last().Body
	for _, want := range []string{"OpenCode gave no reason.", "pinned to coreweave at int4, through OpenRouter,", "tool pin alice off", "tool restart alice"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
}

// What a model endpoint answers can quote a key: none reaches the room, in
// the notice or in the answer to !status.
func TestAFailuresReasonShowsNoSecret(t *testing.T) {
	r := newRig(t)
	os.WriteFile(filepath.Join(r.dir, "leak-check"), []byte(`[{"name":"model key","value":"hunter2-hunter2\n"}]`), 0o640)
	for _, c := range []struct{ in, want string }{
		{"Authentication Error. Received API Key = sk-...AbCd, Key Hash (Token) =88dc28d0f030c55ed4ab77ed8faf098196cb1c05df778539800c9f1243fe6b4b. Unable to find token",
			"Authentication Error. Received API Key = [hidden], Key Hash (Token) [hidden]. Unable to find token"},
		{"bad key hunter2-hunter2 given", "bad key [hidden] given"},
		{"Authorization: Bearer abc.def refused", "Authorization: [hidden] refused"},
		{"ContextWindowExceededError: anthropic/claude-sonnet-5-6 takes 200000 tokens", "ContextWindowExceededError: anthropic/claude-sonnet-5-6 takes 200000 tokens"},
		{" \n ", ""},
	} {
		if got := r.b.failureReason(c.in); got != c.want {
			t.Errorf("%q\n shown as %q\n not %q", c.in, got, c.want)
		}
	}
	if got := r.b.failureReason(strings.Repeat("word ", 1000)); len(got) > maxReason+len("…") {
		t.Errorf("%d bytes shown", len(got))
	}
	r.agent.status = Status{LastOutcome: "failed", LastReason: "bad key hunter2-hunter2"}
	r.say(t, "!status")
	if got := r.room.last().Body; !strings.Contains(got, "The last turn failed. The reason given: bad key [hidden]") {
		t.Errorf("status %q", got)
	}
	// Without the list of granted secrets nothing can be checked, so
	// nothing is shown.
	os.Remove(filepath.Join(r.dir, "leak-check"))
	if got := r.b.failureReason("bad key hunter2-hunter2"); strings.Contains(got, "hunter2") || !strings.Contains(got, "could not be checked") {
		t.Errorf("unchecked, shown as %q", got)
	}
}
