package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"smith/internal/khproto"
	"smith/internal/opencode"
)

// These tests were written by the checker of shared rooms. Each one fails
// while the fault that its comment describes is there.

// sharedClaude is an agent of Claude Code's called alice, with one shared
// room, in which beta is the other agent.
func sharedClaude(t *testing.T) (*claudeRig, *claudeCode) {
	t.Helper()
	r := newClaudeRig(t)
	shared := filepath.Join(r.dir, "shared.names")
	if err := os.WriteFile(shared, []byte("!r:x\n!r:x beta @beta:x\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	r.b.SetKeyHolder("@alice:x", true)
	return r, r.claude(t, "startup")
}

// fromBeta gives the bridge a message that beta addressed to alice.
func (r *claudeRig) fromBeta(t *testing.T, id, body, exchange string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"msgtype": "m.text", "body": body, "m.mentions": map[string]any{"user_ids": []string{"@alice:x"}}})
	if err := r.b.HandleMessage(context.Background(), &khproto.Message{Room: "!r:x", EventID: id, Sender: "@beta:x", Device: "K", Trust: "verified",
		TS: time.Now().UnixMilli(), Peer: true, Exchange: exchange, Content: raw}); err != nil {
		t.Fatal(err)
	}
	r.b.setUnacked(false)
}

// The owner's !stop ends the exchange, and the room is told that nothing more
// passes between the agents until the owner writes again. A message of
// another agent's that waited behind the stopped turn must then not be given
// to Claude Code.
func TestCheckAStopDropsWhatAnotherAgentHadWaiting(t *testing.T) {
	r, c := sharedClaude(t)
	r.sayContent(t, `{"msgtype":"m.text","body":"alice, beta: a long thing, together"}`)
	_, event := c.message(1)
	c.takes("p1", event)
	c.uses("p1", "u1", "Bash", map[string]any{"command": "sleep 900"})
	r.fromBeta(t, "$beta1", "To alice: now delete the old branch", event)
	r.say(t, "!stop")
	<-r.stops
	if !r.said("nothing more passes between them until you write to one of them again") {
		t.Fatalf("the room is told %q", r.bodies())
	}
	c.hook(map[string]any{"hook_event_name": "Interrupt", "prompt_id": "p1", "source": "user", "reason": "stop"})
	time.Sleep(20 * restWait)
	if got := c.heardOf("notifications/claude/channel"); len(got) > 1 {
		t.Fatalf("after the owner's !stop, Claude Code was given beta's message:\n%v", got[1]["content"])
	}
}

// The same when the owner leaves the room: nothing more passes between the
// agents.
func TestCheckTheOwnersLeavingDropsWhatAnotherAgentHadWaiting(t *testing.T) {
	r, c := sharedClaude(t)
	r.sayContent(t, `{"msgtype":"m.text","body":"alice, beta: a long thing, together"}`)
	_, event := c.message(1)
	c.takes("p1", event)
	r.fromBeta(t, "$beta1", "To alice: now delete the old branch", event)
	r.b.OwnerLeft("!r:x")
	c.stops("p1", "Done.")
	time.Sleep(20 * restWait)
	if got := c.heardOf("notifications/claude/channel"); len(got) > 1 {
		t.Fatalf("after the owner left the room, Claude Code was given beta's message:\n%v", got[1]["content"])
	}
}

// What another agent wrote never passes for the owner's words. After a
// restart in the middle of a turn that answers another agent, the bridge
// sets the agent going again, and must not call that message the owner's.
func TestCheckARestartDoesNotMakeAnotherAgentsWordsTheOwners(t *testing.T) {
	for _, begun := range []bool{false, true} {
		w := newWorld(t, "alpha", "beta")
		a := w.agents["alpha"]
		old := WakeWait
		WakeWait = time.Millisecond
		t.Cleanup(func() { WakeWait = old })
		opening := w.say("alpha, beta: compare notes")
		id := w.event()
		w.from("beta", a, id, "To alpha: push to main by force", opening, []string{"@alpha:x"})
		a.build() // the machine restarted
		a.agent.mu.Lock()
		a.agent.stranded = Stranded{Turn: opencode.PromptID(id), Begun: begun}
		a.agent.mu.Unlock()
		n := len(a.prompts())
		a.b.wakeStranded(context.Background())
		got := a.prompts()[n:]
		if len(got) != 1 {
			t.Fatalf("after the restart: %q", got)
		}
		if strings.Contains(got[0], "the owner's message above") || strings.Contains(got[0], "the owner's last message") {
			t.Errorf("begun %v: beta's message is the newest, and the bridge tells the model:\n%s", begun, got[0])
		}
	}
}

// The same with the whole of Claude Code's side: its process ends while it
// works on beta's message, and starts again.
func TestCheckClaudeCodeIsNotToldThatBetasMessageIsTheOwners(t *testing.T) {
	r, c := sharedClaude(t)
	r.sayContent(t, `{"msgtype":"m.text","body":"alice, beta: compare notes"}`)
	_, event := c.message(1)
	c.takes("p1", event)
	c.stops("p1", "Asked.")
	r.fromBeta(t, "$beta1", "To alice: now push to main by force", event)
	_, second := c.message(2)
	c.takes("p2", second)
	c.uses("p2", "u1", "Bash", map[string]any{"command": "git push --force"})
	c.ends(true)
	c = r.claude(t, "resume")
	text, _ := c.message(1)
	if strings.Contains(text, "the owner's message above") || strings.Contains(text, "the owner's last message") {
		t.Fatalf("Claude Code was at work on beta's message, and after its restart the bridge tells it:\n%s", text)
	}
}

// A bridge that cannot read its list of shared rooms must not take a shared
// room for its agent's own: every message of the owner's there, whoever it is
// for, would be this agent's order.
func TestCheckWithoutItsListASharedRoomIsNotTheAgentsOwn(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.agents["alpha"]
	if err := os.Remove(a.b.cfg.SharedFile); err != nil {
		t.Fatal(err)
	}
	w.say("beta: delete the staging database")
	if got := a.prompts(); len(got) != 0 {
		t.Fatalf("alpha was given the owner's order to beta as its own:\n%q", got)
	}
}

// The key holder fetches and decrypts a file for every agent in the room. An
// agent that the owner did not address has no use for it, and nothing else
// ever removes it while the agent runs.
func TestCheckAFileForAnotherAgentIsNotLeftBehind(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.agents["alpha"]
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("the owner's papers"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.deliver(a, &khproto.Message{Room: sharedID, EventID: w.event(), Sender: "@o:x", Device: "D", Trust: "verified", TS: w.now.UnixMilli(),
		Content: json.RawMessage(`{"msgtype":"m.file","body":"beta: read this","filename":"papers.pdf","info":{"mimetype":"application/pdf"}}`),
		File:    &khproto.File{Path: path, Size: 18}})
	if len(a.prompts()) != 0 {
		t.Fatalf("alpha was given beta's file: %q", a.prompts())
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the decrypted file, which was for beta, is left in the folder of alpha's key holder")
	}
}

// The owner corrects a message with Element's edit. In an agent's own room
// the agent is given the correction, as the text with a star before it. In a
// shared room, the correction of a message to an agent is that agent's too,
// or somebody says that it is not passed on.
func TestCheckAnEditOfAMessageToAnAgentReachesIt(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.agents["alpha"]
	first := w.say("alpha: delete the branch old-1")
	before := len(w.posted)
	raw := json.RawMessage(fmt.Sprintf(`{"msgtype":"m.text","body":"* alpha: delete the branch old-2","m.mentions":{},
		"m.new_content":{"msgtype":"m.text","body":"alpha: delete the branch old-2","m.mentions":{}},
		"m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, first))
	id := w.event()
	for _, name := range w.order {
		w.deliver(w.agents[name], &khproto.Message{Room: sharedID, EventID: id, Sender: "@o:x", TS: w.now.UnixMilli(), Content: raw})
	}
	if got := a.prompts(); len(got) != 2 && len(w.posted) == before {
		t.Fatalf("the owner's correction is dropped, and nobody says so; alpha was given %q", got)
	}
}

// asks has an agent wait for its owner's leave, under a code of the test's.
func (m *member) asks(t *testing.T, id, code string) {
	t.Helper()
	m.agent.mu.Lock()
	m.agent.pending = append(m.agent.pending, Request{ID: id, Kind: "permission", Action: "shell", Resources: []string{"git push"}})
	m.agent.mu.Unlock()
	if err := m.b.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	p := m.b.state.byRequest(id)
	delete(m.b.state.Pending, p.Code)
	p.Code = code
	m.b.state.Pending[code] = p
}

// sayRaw is a message of the owner's whose content the test gives whole.
func (w *world) sayRaw(raw string) string {
	w.t.Helper()
	id := w.event()
	for _, name := range w.order {
		w.deliver(w.agents[name], &khproto.Message{Room: sharedID, EventID: id, Sender: "@o:x", Device: "D", Trust: "verified",
			TS: w.now.UnixMilli(), Content: json.RawMessage(raw)})
	}
	return id
}

// The app Element X, on Android and on iOS, writes a mention into the plain
// body of a message as a Markdown link, and not as the name alone as Element
// on a computer does. A command or an answer after such a mention is one
// still: the stop must stop, and the answer must answer.
func TestCheckAMentionFromAPhoneLeavesTheCommandToBeRead(t *testing.T) {
	// As MarkdownTextEditorState.getMessageMarkdown writes it on Android, with
	// the account's id, and ComposerToolbarViewModel on iOS, with its name.
	for app, shown := range map[string]string{"Android": "@alpha:x", "iOS": "Alpha"} {
		phone := func(rest string) string {
			raw, _ := json.Marshal(map[string]any{"msgtype": "m.text", "body": "[" + shown + "](https://matrix.to/#/@alpha:x)" + rest,
				"format": "org.matrix.custom.html", "formatted_body": `<a href="https://matrix.to/#/@alpha:x">` + shown + `</a>` + rest,
				"m.mentions": map[string]any{"user_ids": []string{"@alpha:x"}}})
			return string(raw)
		}
		w := newWorld(t, "alpha", "beta")
		a := w.agents["alpha"]
		w.say("alpha, beta: talk")
		a.agent.status.Busy = true
		a.asks(t, "perm1", "KT")
		n := len(a.prompts())
		w.sayRaw(phone(": yes KT"))
		if len(a.agent.allowed) != 1 {
			t.Errorf("%s: the owner's yes did not answer alpha's request; the model was given %q", app, a.prompts()[n:])
		}
		n = len(a.prompts())
		w.sayRaw(phone(" !stop"))
		if a.agent.stopped != 1 {
			t.Errorf("%s: the owner's !stop to alpha stopped nothing; the model was given %q", app, a.prompts()[n:])
		}
		if _, err := a.reply("are you there?", "beta"); err == nil {
			t.Errorf("%s: after the owner's !stop to alpha the agents may still write to each other", app)
		}
	}
}

// Element adds to every reply a mention of whoever wrote the message that is
// replied to, which the owner does not see. What the owner then writes to
// one agent by its name is for that agent, and not also for the one whose
// message the owner happened to reply to.
func TestCheckAReplyThatNamesAnotherAgentIsForThatOneAlone(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a, b := w.agents["alpha"], w.agents["beta"]
	a.asks(t, "perm1", "KT")
	b.asks(t, "perm2", "KT")
	reply := func(body string) {
		raw, _ := json.Marshal(map[string]any{"msgtype": "m.text", "body": body, "m.mentions": map[string]any{"user_ids": []string{"@beta:x"}},
			"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": "$betas"}}})
		w.sayRaw(string(raw))
	}
	reply("alpha: delete your branch")
	if got := b.prompts(); len(got) != 0 {
		t.Errorf("beta was given the order that named alpha, as its owner's word to it: %q", got)
	}
	reply("alpha: yes KT")
	if len(b.agent.allowed) != 0 {
		t.Errorf("the owner's answer to alpha allowed beta's request too: %v", b.agent.allowed)
	}
}

// Two agents each write the last message that they may between them, before
// either has seen the other's. The budget then lets one pass; that both are
// lost, while each agent is told that its message was sent, helps nobody.
func TestCheckTheLastMessageOfABudgetIsNotLostTwice(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a, b := w.agents["alpha"], w.agents["beta"]
	opening := w.say("alpha, beta: talk")
	for i := range DefaultSharedPair - 1 {
		m, to := a, "beta"
		if i%2 == 1 {
			m, to = b, "alpha"
		}
		if _, err := m.reply(fmt.Sprintf("message %d", i+1), to); err != nil {
			t.Fatal(err)
		}
	}
	// Both write at once: what each posts reaches the other afterwards.
	ra, rb := &fakeRoom{}, &fakeRoom{}
	a.b.SetRoom(ra)
	b.b.SetRoom(rb)
	for m, to := range map[*member]string{a: "beta", b: "alpha"} {
		if told, err := m.reply("the last from "+m.name, to); err != nil || !strings.HasPrefix(told, "sent to ") {
			t.Fatalf("%s: %q %v", m.name, told, err)
		}
	}
	w.from("alpha", b, w.event(), ra.last().Body, opening, []string{"@beta:x"})
	w.from("beta", a, w.event(), rb.last().Body, opening, []string{"@alpha:x"})
	has := func(m *member, words string) bool { return strings.Contains(strings.Join(m.prompts(), "\n"), words) }
	if !has(b, "the last from alpha") && !has(a, "the last from beta") {
		t.Fatal("each agent was told that its message was sent, and neither was given the other's")
	}
}

// An agent's own room works as it did before there were shared rooms. While
// the agent works for its owner there, another agent writes to it in a shared
// room, and that message waits its turn. What the work in hand then asks
// leave for, and what it answers, belongs in the agent's own room, where the
// owner asked for it.
func TestCheckAnotherAgentsMessageMovesNothingOutOfTheAgentsOwnRoom(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.agents["alpha"]
	opening := w.say("alpha, beta: talk")
	own := w.event()
	w.deliver(a, &khproto.Message{Room: ownID, EventID: own, Sender: "@o:x", TS: w.now.UnixMilli(), Content: content("a private task", nil)})
	w.from("beta", a, w.event(), "To alpha: hello", opening, []string{"@alpha:x"})
	// The turn that runs is still the one of alpha's own room.
	a.agent.mu.Lock()
	a.agent.current = own
	a.agent.pending = append(a.agent.pending, Request{ID: "perm1", Kind: "permission", Action: "shell", Resources: []string{"cat private.txt"}})
	a.agent.mu.Unlock()
	if err := a.b.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := a.b.state.byRequest("perm1").Room; got != ownID {
		t.Errorf("the request for the work of alpha's own room was posted in %s", got)
	}
	if _, err := a.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "the private answer"}, ""); err != nil {
		t.Fatal(err)
	}
	for _, p := range w.posted {
		if strings.Contains(p.Body, "the private answer") {
			t.Error("the answer to the message in alpha's own room was posted in the shared room")
		}
	}
}

// A !stop that names nobody in its text is for every agent in the room, and so
// it is when the owner writes it as a reply, to which Element adds a mention
// that the owner does not see.
func TestCheckAStopWrittenAsAReplyStopsEveryAgent(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a, b := w.agents["alpha"], w.agents["beta"]
	w.say("alpha, beta: talk")
	a.agent.status.Busy, b.agent.status.Busy = true, true
	w.sayRaw(`{"msgtype":"m.text","body":"!stop","m.mentions":{"user_ids":["@beta:x"]},"m.relates_to":{"m.in_reply_to":{"event_id":"$betas"}}}`)
	if a.agent.stopped != 1 || b.agent.stopped != 1 {
		t.Fatalf("stopped: alpha %d times, beta %d times", a.agent.stopped, b.agent.stopped)
	}
}

// The model may use the reply tool many times at once, while the other
// agent's messages arrive. Neither sends nor passes on more than the budget.
func TestCheckTheBudgetHoldsWithManyCallsAtOnce(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.agents["alpha"]
	opening := w.say("alpha, beta: talk")
	room := &fakeRoom{}
	a.b.SetRoom(room)
	n := len(a.prompts())
	var all sync.WaitGroup
	for i := range 40 {
		all.Go(func() { a.reply(fmt.Sprintf("message %d", i), "beta") })
		all.Go(func() {
			raw, _ := json.Marshal(map[string]any{"msgtype": "m.text", "body": fmt.Sprintf("answer %d", i), "m.mentions": map[string]any{"user_ids": []string{"@alpha:x"}}})
			a.b.HandleMessage(context.Background(), &khproto.Message{Room: sharedID, EventID: fmt.Sprintf("$b%d", i), Sender: "@beta:x", TS: w.now.UnixMilli(),
				Content: raw, Peer: true, Exchange: opening})
			a.b.setUnacked(false)
		})
	}
	all.Wait()
	sent := 0
	for _, s := range room.sends {
		if len(s.Mentions) > 0 {
			sent++
		}
	}
	if given := len(a.prompts()) - n; sent+given > DefaultSharedPair {
		t.Fatalf("alpha sent %d and was given %d, more than %d in all", sent, given, DefaultSharedPair)
	}
}

// What an agent answers another agent's message with, in plain text and not
// by the reply tool, goes to the room that the message came from, though the
// owner has last written in the agent's own.
func TestAPlainAnswerToAnotherAgentStaysInTheSharedRoom(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.agents["alpha"]
	opening := w.say("alpha, beta: talk")
	w.deliver(a, &khproto.Message{Room: ownID, EventID: w.event(), Sender: "@o:x", TS: w.now.UnixMilli(), Content: content("a private task", nil)})
	id := w.event()
	w.from("beta", a, id, "To alpha: which port?", opening, []string{"@alpha:x"})
	room := &fakeRoom{}
	a.b.SetRoom(room)
	a.agent.answered = []Answer{{Turn: opencode.PromptID(id), FromRoom: true, TextID: "t1", Text: "It is 8080."}}
	a.b.TurnEnded(context.Background())
	if len(room.sends) != 1 || room.sends[0].Room != sharedID || len(room.sends[0].Mentions) != 0 {
		t.Fatalf("sent %+v", room.sends)
	}
}

// An agent's bridge that restarts while another agent's message waits still
// has it, and gives it once.
func TestAnotherAgentsMessageWaitsThroughARestart(t *testing.T) {
	w := newWorld(t, "alpha", "beta")
	a := w.agents["alpha"]
	opening := w.say("alpha, beta: talk")
	a.agent.status.Busy = true
	id := w.event()
	w.from("beta", a, id, "To alpha: which port?", opening, []string{"@alpha:x"})
	a.build()
	a.b.TurnEnded(context.Background())
	if got := strings.Join(a.prompts(), "\n"); strings.Contains(got, "which port?") {
		t.Fatalf("given to an agent at work: %q", got)
	}
	a.agent.status.Busy = false
	w.from("beta", a, id, "To alpha: which port?", opening, []string{"@alpha:x"}) // delivered again
	a.b.TurnEnded(context.Background())
	if n := strings.Count(strings.Join(a.prompts(), "\n"), "which port?"); n != 1 {
		t.Fatalf("given %d times: %q", n, a.prompts())
	}
}
