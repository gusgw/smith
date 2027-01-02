package bridge

import (
	"context"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"smith/internal/khproto"
	"smith/internal/khproto/khfake"
	"smith/internal/opencode"
	"smith/test/standin"
)

// call is a reply of the stand-in model's that uses one tool.
func call(tool string, args map[string]any) standin.Reply {
	return standin.Reply{ToolCalls: []standin.ToolCall{{Name: tool, Arguments: args}}}
}

func shell(command string) standin.Reply {
	return call("shell", map[string]any{"command": command, "description": "x"})
}

func reply(text string) standin.Reply { return call("matrix_reply", map[string]any{"text": text}) }

func when(words string, r standin.Reply) standin.Reply { r.When = words; return r }

// until waits for something to become true, and fails with what the room was
// sent.
func (e *e2e) until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(40 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen; the room was sent %q", what, e.said())
		}
	}
}

// said is what the room was sent, in order, each message once.
func (e *e2e) said() []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range e.kh.Sends() {
		if !seen[s.Request] {
			seen[s.Request] = true
			out = append(out, s.Body)
		}
	}
	return out
}

func (e *e2e) running(t *testing.T, tool string) {
	t.Helper()
	e.until(t, "a call of "+tool, func() bool {
		s, _ := e.agent.Status(context.Background())
		return s.Running == tool
	})
}

func (e *e2e) idle(t *testing.T) {
	t.Helper()
	e.until(t, "the end of the run", func() bool {
		s, err := e.agent.Status(context.Background())
		return err == nil && !s.Busy && s.LastOutcome != ""
	})
	time.Sleep(300 * time.Millisecond) // the bridge deals with it
}

// Two messages, the second sent while the agent works on the first, are
// answered in one run. Each answer reaches the owner once, whichever way
// the agent gives it, and in the same words too.
func TestEndToEndEachMessageIsAnswered(t *testing.T) {
	for _, c := range []struct {
		name          string
		first, second []standin.Reply
		want          []string
	}{
		{"a", []standin.Reply{{Text: "The first answer."}}, []standin.Reply{{Text: "The second answer."}},
			[]string{"The first answer.", "The second answer."}},
		{"b", []standin.Reply{reply("The first answer."), {Text: "Done."}}, []standin.Reply{{Text: "The second answer."}},
			[]string{"The first answer.", "The second answer."}},
		{"c", []standin.Reply{reply("Yes."), {Text: "Done."}}, []standin.Reply{reply("Yes."), {Text: "Done."}},
			[]string{"Yes.", "Yes."}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := startE2E(t)
			rs := []standin.Reply{when("first question", shell("sleep 1"))}
			for _, r := range c.first {
				rs = append(rs, when("first question", r))
			}
			for _, r := range c.second {
				rs = append(rs, when("second question", r))
			}
			e.model.SetScript(standin.Script{Replies: rs})
			e.owner("first question")
			e.running(t, "shell")
			e.owner("second question")
			e.until(t, "both answers", func() bool { return len(e.said()) >= 2 })
			e.idle(t)
			if got := e.said(); !slices.Equal(got, c.want) {
				t.Errorf("the room was sent %q, want %q", got, c.want)
			}
		})
	}
}

// Words before more work, which a message put in between cuts short, are
// not passed on as an answer.
func TestEndToEndASteeredTurnPassesOnOnlyTheAnswer(t *testing.T) {
	e := startE2E(t)
	working := when("first question", shell("sleep 2"))
	working.Text = "Let me look."
	e.model.SetScript(standin.Script{Replies: []standin.Reply{working, when("look at the other", standin.Reply{Text: "The other one is fine."})}})
	e.owner("first question")
	e.running(t, "shell")
	e.owner("!now look at the other")
	e.until(t, "the answer", func() bool { return len(e.said()) > 0 })
	e.idle(t)
	if got := e.said(); !slices.Equal(got, []string{"The other one is fine."}) {
		t.Errorf("the room was sent %q", got)
	}
}

// What the agent finds when a command it left in the background ends goes
// to the owner, although it had answered the message before.
func TestEndToEndTheResultOfABackgroundCommandIsPassedOn(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Replies: []standin.Reply{
		call("shell", map[string]any{"command": "sleep 2; echo broken", "description": "build", "background": true}),
		reply("The build is running."), {Text: "Done."},
		{Text: "The build has failed."},
	}})
	e.owner("build it and tell me how it went")
	e.until(t, "both messages", func() bool { return len(e.said()) >= 2 })
	e.idle(t)
	if got := e.said(); !slices.Equal(got, []string{"The build is running.", "The build has failed."}) {
		t.Errorf("the room was sent %q", got)
	}
}

// An answer after more steps than OpenCode lists at once still reaches the
// owner, and the bridge still knows whose message the agent works on.
func TestEndToEndTheAnswerToALongTurnIsPassedOn(t *testing.T) {
	e := startE2E(t)
	var rs []standin.Reply
	for i := range 60 {
		rs = append(rs, shell(fmt.Sprintf("echo step %d", i)))
	}
	e.model.SetScript(standin.Script{Replies: append(rs, shell("sleep 1"), standin.Reply{Text: "All sixty are done."})})
	e.owner("sixty steps")
	e.until(t, "sixty steps", func() bool { return len(e.model.Requests()) > 61 })
	if from, err := e.agent.FromRoom(context.Background()); err != nil || !from {
		t.Errorf("in the turn's last step: from the room %v %v", from, err)
	}
	if s, _ := e.agent.Status(context.Background()); s.Turn == "" {
		t.Error("in the turn's last step the status does not know the message")
	}
	e.waitSend(t, `^All sixty are done\.$`)
}

// A helper of the agent's asks for permission, and asks a question: both
// reach the owner, and the answers reach the helper.
func TestEndToEndAHelpersRequestsReachTheOwner(t *testing.T) {
	e := startE2E(t)
	e.model.SetScript(standin.Script{Replies: []standin.Reply{
		when("ask a helper", call("subagent", map[string]any{"agent": "general", "description": "a job", "prompt": "SUBJOB push it"})),
		when("SUBJOB", shell("git push --force origin main; echo pushed-$((40+2))")),
		when("SUBJOB", call("question", map[string]any{"questions": []map[string]any{{"question": "Which one?", "header": "One",
			"options": []map[string]any{{"label": "Red", "description": "red"}, {"label": "Blue", "description": "blue"}}}}})),
		when("SUBJOB", standin.Reply{Text: "The helper is done."}),
		when("ask a helper", reply("The helper has pushed.")), when("ask a helper", standin.Reply{Text: "Done."}),
	}})
	e.owner("ask a helper")
	req := e.waitSend(t, `Permission needed \(code [A-Z]{2}\)`)
	e.owner("yes " + codeRe.FindStringSubmatch(req.Body)[1])
	e.waitSend(t, `allowed once\.$`)
	q := e.waitSend(t, `(?s)Which one\?.*2\. Blue`)
	e.owner(codeRe.FindStringSubmatch(q.Body)[1] + " 2")
	e.waitSend(t, `^The helper has pushed\.$`)
	var seen string
	for _, r := range e.model.Requests() {
		seen += string(r)
	}
	if !strings.Contains(seen, "pushed-42") || !strings.Contains(seen, "Blue") {
		t.Error("the helper did not get the answers")
	}
}

// machine is OpenCode, the bridge and their records, which can be stopped
// and started again as a machine is.
type machine struct {
	e2e
	bin, root, state string
	// folder is the agent's folder under root; empty is work.
	folder   string
	settings []byte
	off      func()
}

func newMachine(t *testing.T) *machine {
	m := &machine{bin: openCodeBin(t), root: t.TempDir(), state: t.TempDir()}
	m.model = standin.New("test-model", standin.Script{})
	ms := httptest.NewServer(m.model)
	t.Cleanup(ms.Close)
	m.settings, _ = opencode.Settings{BaseURL: ms.URL + "/v1", APIKey: "none", Model: "test-model"}.JSON()
	kh, err := khfake.Start(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kh.Close)
	kh.SetStatus(khproto.Status{Synced: true, Rooms: []string{"!r:x"}})
	m.kh = kh
	return m
}

func (m *machine) on(t *testing.T) {
	t.Helper()
	if m.folder == "" {
		m.folder = "work"
	}
	url, pw, stop := runOpenCodeIn(t, m.bin, m.root, m.folder, m.settings)
	ctx, cancel := context.WithCancel(context.Background())
	work := filepath.Join(m.root, m.folder)
	oc := opencode.New(url, pw)
	m.agent = &OpenCode{C: oc, SessionID: "ses_bridgetest", Directory: work}
	if err := m.agent.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(m.state)
	if err != nil {
		t.Fatal(err)
	}
	b := New(Config{Agent: "alice", Command: "tool", Directory: work}, m.agent, state, OpenRecords(m.state, time.Now))
	m.b = b
	go oc.ServeTools(ctx, opencode.ToolServer{Name: "matrix", Directory: work, Tools: []opencode.Tool{b.ReplyTool()}, OnConnect: b.ToolsConnected})
	events := make(chan Event, 64)
	go m.agent.Watch(ctx, events)
	served := make(chan struct{})
	go func() {
		defer close(served)
		for ctx.Err() == nil {
			k, err := DialKeyHolder(ctx, m.kh.Path)
			if err != nil {
				return
			}
			b.SetRoom(k)
			b.Serve(ctx, k, events)
			b.SetRoom(nil)
			k.Close()
		}
	}()
	m.off = func() { cancel(); <-served; stop() }
	t.Cleanup(m.off)
}

// The agent is restarted while it runs a command, with another message
// waiting. Both are answered, the interrupted one first, without a word
// from the owner; and only the bridge that knows OpenCode to have stopped
// sets it going.
func TestEndToEndARestartLosesNoMessage(t *testing.T) {
	wait := WakeWait
	WakeWait = 300 * time.Millisecond
	t.Cleanup(func() { WakeWait = wait })
	m := newMachine(t)
	m.model.SetScript(standin.Script{Replies: []standin.Reply{
		when("first question", shell("sleep 30")),
		when("restarted while you worked", reply("The first answer.")), when("restarted while you worked", standin.Reply{Text: "Done."}),
		when("second question", reply("The second answer.")), when("second question", standin.Reply{Text: "Done."}),
	}, Fallback: "(nothing scripted)"})
	m.on(t)
	m.owner("first question")
	m.running(t, "shell")
	second := m.owner("second question")
	m.until(t, "the second acknowledgement", func() bool { return slices.Contains(m.kh.Acks(), second) })
	// The bridge alone looks again: the agent works, and is left to it.
	m.b.CatchUp(context.Background())
	if n := len(m.model.Requests()); n > 2 {
		t.Errorf("a catch-up while the agent works made %d requests of the model", n)
	}
	m.off()
	m.on(t)
	m.until(t, "both answers", func() bool { return len(m.said()) >= 2 })
	m.idle(t)
	if got := m.said(); !slices.Equal(got, []string{"The first answer.", "The second answer."}) {
		t.Errorf("the room was sent %q", got)
	}
}

// Only the queue is left by a restart: it is set going.
func TestEndToEndARestartSetsTheQueueGoing(t *testing.T) {
	wait := WakeWait
	WakeWait = 300 * time.Millisecond
	t.Cleanup(func() { WakeWait = wait })
	m := newMachine(t)
	m.model.SetScript(standin.Script{Replies: []standin.Reply{{Text: "One."}, {Text: "Two."}}})
	m.on(t)
	// The look that a start brings, in which an answer given before the
	// reply tool is there is asked for again, is over.
	<-m.b.toolsUp
	time.Sleep(time.Second)
	m.owner("one")
	m.until(t, "the first answer", func() bool { return len(m.said()) == 1 })
	m.idle(t)
	ctx := context.Background()
	// Another start, which records the agent's model after the turn's end,
	// does not make that turn look cut off.
	if err := m.agent.C.SwitchModel(ctx, m.agent.SessionID, opencode.ProviderID, "test-model"); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := m.agent.C.Messages(ctx, m.agent.SessionID); len(msgs) == 0 || msgs[0].Type == "idle" {
		t.Fatal("the change of model left no record, so this shows nothing")
	}
	if s, err := m.agent.Status(ctx); err != nil || s.LastOutcome != "succeeded" {
		t.Errorf("after a start the last turn %q (%v)", s.LastOutcome, err)
	}
	// Admitted, and not begun, as when the machine stops at that moment.
	id := opencode.PromptID("$waiting")
	start := false
	if err := m.agent.C.Prompt(ctx, m.agent.SessionID, opencode.Prompt{ID: id, Text: "[Matrix message from @o:x in room !r:x, event $w, at now]\ntwo",
		Delivery: "queue", Resume: &start}); err != nil {
		t.Fatal(err)
	}
	if s, err := m.agent.Stranded(ctx); err != nil || s != (Stranded{Queued: id}) {
		t.Fatalf("stranded %+v %v", s, err)
	}
	m.off()
	m.on(t)
	m.until(t, "the second answer", func() bool { return len(m.said()) == 2 })
	if got := m.said(); !slices.Equal(got, []string{"One.", "Two."}) {
		t.Errorf("the room was sent %q", got)
	}
}

// An agent that is cut off again and again on the same message is not set
// going for ever.
func TestAnAgentCutOffAgainAndAgainIsLeftToTheOwner(t *testing.T) {
	wait := WakeWait
	WakeWait = time.Millisecond
	t.Cleanup(func() { WakeWait = wait })
	r := newRig(t)
	r.say(t, "do it")
	r.b.ToolsConnected()
	before := len(r.agent.prompts)
	turn := r.agent.current
	for range maxWakes + 3 {
		// Each time the newest message is the bridge's own last one.
		r.agent.stranded = Stranded{Turn: turn, Begun: true}
		r.b.CatchUp(context.Background())
		turn = opencode.PromptID(strings.TrimSuffix(r.agent.prompts[len(r.agent.prompts)-1], " (steer)"))
	}
	if n := len(r.agent.prompts) - before; n != maxWakes {
		t.Errorf("set going %d times: %q", n, r.agent.prompts[before:])
	}
	if n := r.sent(); n != 1 || !strings.Contains(r.room.last().Body, "has been cut off 4 times") {
		t.Errorf("%d messages to the owner, the last %q", n, r.room.last().Body)
	}
}

// The key holder reports many held messages at once, as after a time
// offline. The bridge posts a notice for each, though it can take only one
// at a time and waits for each to be sent.
func TestManyNoticesDoNotBlockTheBridge(t *testing.T) {
	e := startE2E(t)
	const many = 100
	var held []any
	for i := range many {
		held = append(held, khproto.Held{Room: "!r:x", EventID: fmt.Sprintf("$held%d", i), Reason: "cannot decrypt yet"})
	}
	e.kh.Tell(held...)
	e.until(t, "every notice", func() bool { return len(e.said()) == many })
	e.model.SetScript(standin.Script{Replies: []standin.Reply{{Text: "Still here."}}})
	e.owner("hello?")
	e.waitSend(t, `^Still here\.$`)
}
