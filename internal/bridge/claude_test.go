package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"smith/internal/channel"
	"smith/internal/name"
	"smith/internal/opencode"
)

// The bridge, its agent for Claude Code, the hub, the channel's program and
// the hooks' are all the real ones here, over real sockets. Only Claude Code
// stands in: claudeCode does what the pinned release was seen to do, in the
// order in which it did it.

type claudeRig struct {
	*rig
	agent *Claude
	hub   *channel.Hub
	in    string // the hub's socket inside the box
	out   string // and the bridge's
	stops chan struct{}
	stop  func()
}

const token = "the token"

func socketDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "cc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func newClaudeRig(t *testing.T) *claudeRig {
	t.Helper()
	old := []time.Duration{restWait, holdWait, WakeWait, AdmitWait}
	restWait, holdWait, WakeWait, AdmitWait = 40*time.Millisecond, 2*time.Second, 50*time.Millisecond, time.Second
	t.Cleanup(func() { restWait, holdWait, WakeWait, AdmitWait = old[0], old[1], old[2], old[3] })
	r := &claudeRig{rig: &rig{room: &fakeRoom{}, now: time.Now(), dir: t.TempDir()}}
	r.box(t)
	r.begin(t)
	t.Cleanup(func() { r.stop() })
	return r
}

// box starts a hub, as at a start of the agent's box.
func (r *claudeRig) box(t *testing.T) {
	t.Helper()
	d := socketDir(t)
	r.in, r.out, r.stops = filepath.Join(d, "in"), filepath.Join(d, "out"), make(chan struct{}, 8)
	r.hub = channel.NewHub(token, func() error { r.stops <- struct{}{}; return nil }, t.Logf)
	in, err := net.Listen("unix", r.in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := net.Listen("unix", r.out)
	if err != nil {
		t.Fatal(err)
	}
	go r.hub.ServeInside(in)
	go r.hub.ServeBridge(out, func(net.Conn) error { return nil })
	t.Cleanup(func() { in.Close(); out.Close() })
}

// begin starts the bridge from its records, as after a restart of it.
func (r *claudeRig) begin(t *testing.T) {
	t.Helper()
	r.agent = &Claude{Socket: r.out}
	if err := r.agent.Load(r.dir); err != nil {
		t.Fatal(err)
	}
	r.rig.agent = newFakeAgent()
	r.build(t)
	r.b.agent, r.b.cfg.Program, r.b.cfg.Now = r.agent, "Claude Code", time.Now
	r.agent.Tools = []opencode.Tool{r.b.ReplyTool()}
	r.b.ToolsConnected()
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan Event, 64)
	watched := make(chan struct{})
	go func() { defer close(watched); r.agent.Watch(ctx, events) }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// What Serve does with the agent's events.
		kh := &KeyHolder{Events: make(chan any), done: make(chan struct{})}
		r.b.Serve(ctx, kh, events)
	}()
	r.stop = func() { cancel(); <-done; <-watched }
}

// until waits for something to be so.
func until(t *testing.T, what string, so func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if so() {
			return
		}
	}
	t.Fatalf("it never came about: %s", what)
}

func (r *claudeRig) bodies() []string {
	r.room.mu.Lock()
	defer r.room.mu.Unlock()
	var out []string
	for _, s := range r.room.sends {
		out = append(out, s.Body)
	}
	return out
}

func (r *claudeRig) said(part string) bool {
	return slices.ContainsFunc(r.bodies(), func(b string) bool { return strings.Contains(b, part) })
}

// code waits for a request to be posted that says part, and returns its code.
func (r *claudeRig) code(t *testing.T, part string) string {
	t.Helper()
	code := ""
	until(t, "a request that says "+part, func() bool {
		for _, b := range r.bodies() {
			if m := codeRe.FindStringSubmatch(b); m != nil && strings.Contains(b, part) {
				code = m[1]
			}
		}
		return code != ""
	})
	return code
}

// claudeCode is one life of a Claude Code.
type claudeCode struct {
	t     *testing.T
	r     *claudeRig
	w     *io.PipeWriter
	mu    sync.Mutex
	heard []map[string]any
	n     int
	gone  chan struct{}
}

func (r *claudeRig) claude(t *testing.T, source string) *claudeCode {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &claudeCode{t: t, r: r, w: inW, gone: make(chan struct{})}
	c.hook(map[string]any{"hook_event_name": "SessionStart", "source": source})
	go func() { channel.Serve(r.in, token, "1", inR, outW); outW.Close(); close(c.gone) }()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var m map[string]any
			json.Unmarshal(sc.Bytes(), &m)
			c.mu.Lock()
			c.heard = append(c.heard, m)
			c.mu.Unlock()
		}
	}()
	c.write(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	c.write(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return c
}

func (c *claudeCode) write(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.w, line+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

// ends is the end of Claude Code, told or not.
func (c *claudeCode) ends(told bool) {
	if told {
		c.hook(map[string]any{"hook_event_name": "SessionEnd", "reason": "other"})
	}
	c.w.Close()
	<-c.gone
}

func (c *claudeCode) hook(fields map[string]any) {
	c.t.Helper()
	if err := channel.Tell(c.r.in, token, c.given(fields), io.Discard); err != nil {
		c.t.Fatal(err)
	}
}

// given is what Claude Code gives a hook. It writes < and > as they are, as
// Go does only when told to.
func (c *claudeCode) given(fields map[string]any) io.Reader {
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.Encode(fields)
	return strings.NewReader(b.String())
}

// heardOf lists the parameters of what came by one method.
func (c *claudeCode) heardOf(method string) []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, m := range c.heard {
		if m["method"] == method {
			p, _ := m["params"].(map[string]any)
			out = append(out, p)
		}
	}
	return out
}

// message waits for the nth message, from 1, and returns its text and event.
func (c *claudeCode) message(n int) (string, string) {
	c.t.Helper()
	until(c.t, fmt.Sprintf("message %d", n), func() bool { return len(c.heardOf("notifications/claude/channel")) >= n })
	m := c.heardOf("notifications/claude/channel")[n-1]
	meta, ok := m["meta"].(map[string]any)
	if !ok {
		c.t.Errorf("a message that Claude Code would drop: %v", m)
	}
	event, _ := meta["event"].(string)
	text, _ := m["content"].(string)
	return text, event
}

func (c *claudeCode) takes(run, event string) {
	c.t.Helper()
	tag := fmt.Sprintf("<channel source=\"plugin:%s:%s\" event=\"%s\">\nsome text\n</channel>", name.Name, name.Name, event)
	c.hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt_id": run, "prompt": tag})
}

func (c *claudeCode) stops(run, last string) {
	c.t.Helper()
	c.hook(map[string]any{"hook_event_name": "Stop", "prompt_id": run, "last_assistant_message": last})
}

func (c *claudeCode) uses(run, use, tool string, input map[string]any) {
	c.t.Helper()
	c.hook(map[string]any{"hook_event_name": "PreToolUse", "prompt_id": run, "tool_name": tool, "tool_use_id": use, "tool_input": input})
}

// replies has the model use the reply tool, and returns what it is told.
func (c *claudeCode) replies(text string) string {
	c.t.Helper()
	c.n++
	id := 100 + c.n
	args, _ := json.Marshal(map[string]string{"text": text})
	c.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"reply","arguments":%s}}`, id, args))
	told := ""
	until(c.t, "the tool's result", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, m := range c.heard {
			if m["id"] == float64(id) {
				b, _ := json.Marshal(m["result"])
				told = string(b)
			}
		}
		return told != ""
	})
	return told
}

// asking is a hook that waits for a decision, which it gets as Claude Code
// would read it: nothing if there is none.
type asking struct {
	t   *testing.T
	out chan string
}

// asks has Claude Code ask for leave to use a tool, or a question.
func (c *claudeCode) asks(run, use, tool string, input map[string]any) asking {
	c.t.Helper()
	c.uses(run, use, tool, input)
	a := asking{c.t, make(chan string, 1)}
	given := c.given(map[string]any{"hook_event_name": "PermissionRequest", "prompt_id": run, "tool_name": tool, "tool_input": input, "cwd": "/home/o/work"})
	go func() {
		var b strings.Builder
		if err := channel.Tell(c.r.in, token, given, &b); err != nil {
			b.WriteString(err.Error())
		}
		a.out <- b.String()
	}()
	return a
}

// decided waits for the decision, and returns what it says.
func (a asking) decided() (behavior, message string, input map[string]any) {
	a.t.Helper()
	select {
	case s := <-a.out:
		if s == "" {
			return "", "", nil
		}
		var d struct {
			Out struct {
				Event    string `json:"hookEventName"`
				Decision struct {
					Behavior, Message string
					UpdatedInput      map[string]any
				}
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal([]byte(s), &d); err != nil || d.Out.Event != "PermissionRequest" {
			a.t.Fatalf("the hook says %q", s)
		}
		return d.Out.Decision.Behavior, d.Out.Decision.Message, d.Out.Decision.UpdatedInput
	case <-time.After(5 * time.Second):
		a.t.Fatal("the hook still waits")
	}
	return
}

// A message reaches Claude Code, which answers with the reply tool, and the
// answer reaches the room once. An answer in plain text reaches it too.
func TestClaudeCodeIsGivenMessagesAndAnswers(t *testing.T) {
	r := newClaudeRig(t)
	r.say(t, "hello") // before there is a Claude Code to hear it
	c := r.claude(t, "startup")
	text, event := c.message(1)
	if event != "$in1" || !strings.Contains(text, "[Matrix message from @o:x in room !r:x") || !strings.HasSuffix(text, "\nhello") {
		t.Fatalf("it was given %q, event %q", text, event)
	}
	c.takes("p1", event)
	if got := c.replies("Hello to you."); !strings.Contains(got, "sent") {
		t.Errorf("the tool says %s", got)
	}
	c.stops("p1", "I have said hello.")
	until(t, "an idle agent", func() bool {
		s, _ := r.agent.Status(context.Background())
		return !s.Busy && s.LastOutcome == claudeDone
	})
	r.say(t, "and now?")
	_, event = c.message(2)
	c.takes("p2", event)
	c.stops("p2", "In plain words.")
	until(t, "the plain answer", func() bool { return r.said("In plain words.") })
	if got := r.bodies(); len(got) != 2 || got[0] != "Hello to you." || got[1] != "In plain words." {
		t.Errorf("the room has %q", got)
	}
}

// What the owner types at the terminal is answered there, and the bridge is
// told neither the words nor the answer's place in a room.
func TestTheTerminalsTurnsStayThere(t *testing.T) {
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	c.hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt_id": "p1", "prompt": "my private words"})
	c.stops("p1", "An answer for the terminal.")
	until(t, "the end of the turn", func() bool { s, _ := r.agent.Status(context.Background()); return s.LastOutcome == claudeDone })
	time.Sleep(50 * time.Millisecond)
	if got := r.bodies(); len(got) != 0 {
		t.Errorf("the room has %q", got)
	}
	b, _ := os.ReadFile(filepath.Join(r.dir, "claude.json"))
	if strings.Contains(string(b), "my private words") {
		t.Error("the bridge keeps what was typed at the terminal")
	}
}

// A request shows the room the whole command and its folder, and the
// owner's answer reaches Claude Code: yes, no with a reason, or an answer
// at the terminal, which ends the request in the room and the hook.
func TestClaudeCodesRequestsAreAnsweredFromTheRoom(t *testing.T) {
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	r.say(t, "do it")
	_, event := c.message(1)
	c.takes("p1", event)
	cmd := "echo " + strings.Repeat("a", 100) + "; rm -rf build"
	h := c.asks("p1", "u1", "Bash", map[string]any{"command": cmd})
	r.say(t, "yes "+r.code(t, cmd))
	if got, _, _ := h.decided(); got != "allow" {
		t.Errorf("allowed, Claude Code was told %q", got)
	}
	c.hook(map[string]any{"hook_event_name": "PostToolUse", "prompt_id": "p1", "tool_name": "Bash", "tool_use_id": "u1"})

	h = c.asks("p1", "u2", "Write", map[string]any{"file_path": "/home/o/work/a<b.txt", "content": "one\ntwo"})
	code := r.code(t, "a<b.txt")
	if !r.said("+one\n") || !r.said("+two") {
		t.Errorf("the room is not shown what would be written: %q", r.bodies()[len(r.bodies())-1])
	}
	r.say(t, "no "+code+" not that file")
	if got, why, _ := h.decided(); got != "deny" || !strings.Contains(why, "not that file") {
		t.Errorf("refused, Claude Code was told %q, %q", got, why)
	}

	// Two that wait at once are two requests; one answered at the terminal
	// does not touch the other.
	h = c.asks("p1", "u3", "Bash", map[string]any{"command": "make install"})
	other := c.asks("p1", "u4", "Bash", map[string]any{"command": "make clean"})
	r.code(t, "make install")
	code = r.code(t, "make clean")
	c.hook(map[string]any{"hook_event_name": "PostToolUse", "prompt_id": "p1", "tool_name": "Bash", "tool_use_id": "u3"})
	until(t, "the request's end in the room", func() bool { return r.said("answered at the terminal") })
	if got, _, _ := h.decided(); got != "" {
		t.Errorf("answered at the terminal, the hook says %q too", got)
	}
	r.say(t, "yes "+code)
	if got, _, _ := other.decided(); got != "allow" {
		t.Errorf("the other: %q", got)
	}
}

// A question with set answers is answered from the room, by number or in
// words, and a plan is approved there.
func TestClaudeCodesQuestionsAreAnsweredFromTheRoom(t *testing.T) {
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	r.say(t, "do it")
	_, event := c.message(1)
	c.takes("p1", event)
	option := func(l string) map[string]any { return map[string]any{"label": l, "description": "d"} }
	questions := []any{
		map[string]any{"question": "Which colour?", "header": "C", "options": []any{option("Red"), option("Blue")}, "multiSelect": false},
		map[string]any{"question": "Which sizes?", "header": "S", "options": []any{option("Small"), option("Large"), option("Huge")}, "multiSelect": true}}
	h := c.asks("p1", "u1", "AskUserQuestion", map[string]any{"questions": questions})
	code := r.code(t, "Which colour?\n  1. Red\n  2. Blue")
	r.say(t, code+" 2; 1, 3")
	got, _, in := h.decided()
	answers, _ := in["answers"].(map[string]any)
	if got != "allow" || answers["Which colour?"] != "Blue" || answers["Which sizes?"] != "Small, Huge" || in["questions"] == nil {
		t.Errorf("answered, Claude Code was told %q, %v", got, in)
	}
	h = c.asks("p1", "u2", "AskUserQuestion", map[string]any{"questions": questions[:1]})
	until(t, "the second question", func() bool { return strings.Count(strings.Join(r.bodies(), ""), "The agent asks") == 2 })
	code = codeRe.FindStringSubmatch(r.bodies()[len(r.bodies())-1])[1]
	r.say(t, "cancel "+code+" never mind")
	if got, why, _ := h.decided(); got != "deny" || !strings.Contains(why, "never mind") {
		t.Errorf("cancelled, Claude Code was told %q, %q", got, why)
	}
	h = c.asks("p1", "u3", "ExitPlanMode", map[string]any{"plan": "First this, then that.", "planFilePath": "/x"})
	r.say(t, "yes "+r.code(t, "carry out its plan"))
	if got, _, in := h.decided(); got != "allow" || in["plan"] != "First this, then that." {
		t.Errorf("approved, Claude Code was told %q, %v", got, in)
	}
}

// What the owner has allowed with "run CODE" or a standing permission is not
// asked in the room again. A pattern does not let a second command in, nor a
// path that leads elsewhere.
func TestWhatIsAllowedIsNotAskedAgain(t *testing.T) {
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	r.say(t, "do it")
	_, event := c.message(1)
	c.takes("p1", event)
	h := c.asks("p1", "u1", "Bash", map[string]any{"command": "make test"})
	r.say(t, "run "+r.code(t, "make test"))
	h.decided()
	until(t, "the answer in the room", func() bool { return r.said("allowed until the box stops") })
	before := len(r.bodies())
	if got, _, _ := c.asks("p1", "u2", "Bash", map[string]any{"command": "make test"}).decided(); got != "allow" || len(r.bodies()) != before {
		t.Errorf("asked again: %s, %q", got, r.bodies()[before:])
	}
	for _, x := range []struct {
		rule string
		r    Request
		want bool
	}{
		{"shell:git push *", Request{Action: "shell", Resources: []string{"git push origin main"}}, true},
		{"shell:git push *", Request{Action: "shell", Resources: []string{"git push origin main; rm -rf ~"}}, false},
		{"shell:git push *", Request{Action: "shell", Resources: []string{"git push $(cat x)"}}, false},
		{"shell:git push *", Request{Action: "shell", Resources: []string{"git pull"}}, false},
		{"shell:a; b", Request{Action: "shell", Resources: []string{"a; b"}}, true},
		{"edit:/home/o/work/*", Request{Action: "edit", Resources: []string{"/home/o/work/a/b"}, Paths: []string{"/home/o/work/a/b"}}, true},
		{"edit:/home/o/work/*", Request{Action: "edit", Resources: []string{"/home/o/work/../.ssh/x"}, Paths: []string{"/home/o/work/../.ssh/x"}}, false},
		{"read:/home/o/work/*", Request{Action: "edit", Resources: []string{"/home/o/work/a"}}, false},
	} {
		if got := (&Claude{standing: []string{x.rule}}).permits(x.r); got != x.want {
			t.Errorf("%s on %v: %v", x.rule, x.r.Resources, got)
		}
	}
}

// A message that comes while Claude Code works waits for the turn's end, so
// that it begins one of its own. Stopped from the room, Claude Code is then
// given what waits; and !now stops it and comes first.
func TestAStopAndTheMessageBehindIt(t *testing.T) {
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	r.say(t, "a long thing")
	_, event := c.message(1)
	c.takes("p1", event)
	c.uses("p1", "u1", "Bash", map[string]any{"command": "sleep 900"})
	r.say(t, "the one behind")
	r.say(t, "!stop")
	pressed := func() {
		t.Helper()
		select {
		case <-r.stops:
		case <-time.After(5 * time.Second):
			t.Fatal("Claude Code was not stopped")
		}
	}
	pressed()
	if !r.said("It now takes up any messages") {
		t.Errorf("the room is told %q", r.bodies())
	}
	if n := len(c.heardOf("notifications/claude/channel")); n != 1 {
		t.Errorf("it was given %d messages in one turn", n)
	}
	c.hook(map[string]any{"hook_event_name": "Interrupt", "prompt_id": "p1", "source": "user", "reason": "stop"})
	_, second := c.message(2)
	c.takes("p2", second)
	c.uses("p2", "u2", "Bash", map[string]any{"command": "sleep 901"})
	until(t, "work on the second", func() bool {
		s, _ := r.agent.Status(context.Background())
		return s.Busy && s.Turn == opencode.PromptID(second) && s.Running == "Bash"
	})
	r.say(t, "a third")
	r.say(t, "!now the fourth")
	pressed()
	c.hook(map[string]any{"hook_event_name": "Interrupt", "prompt_id": "p2", "source": "user", "reason": "stop"})
	text, fourth := c.message(3)
	if !strings.HasSuffix(text, "\nthe fourth") {
		t.Errorf("after !now it was given %q", text)
	}
	c.takes("p3", fourth)
	c.stops("p3", "Of the fourth.")
	until(t, "the fourth's answer", func() bool { return r.said("Of the fourth.") })
	if text, _ = c.message(4); !strings.HasSuffix(text, "\na third") {
		t.Errorf("last it was given %q", text)
	}
	// With nothing running, a stop presses no key.
	r.say(t, "!stop")
	select {
	case <-r.stops:
		t.Error("a key was pressed for an agent that does nothing")
	case <-time.After(50 * time.Millisecond):
	}
}

// A bridge that restarts misses nothing of what happened meanwhile, tells
// nothing twice, and its tools' results still reach Claude Code.
func TestABridgeThatRestartsMissesNothing(t *testing.T) {
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	r.say(t, "one")
	_, event := c.message(1)
	c.takes("p1", event)
	until(t, "a busy agent", func() bool { s, _ := r.agent.Status(context.Background()); return s.Busy })
	r.stop()
	done := make(chan string, 1)
	go func() { done <- c.replies("Said while the bridge was away.") }()
	h := c.asks("p1", "u1", "Bash", map[string]any{"command": "make"})
	r.begin(t)
	select {
	case got := <-done:
		if !strings.Contains(got, "sent") {
			t.Errorf("the tool says %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the tool never answered")
	}
	code := r.code(t, "make")
	r.stop()
	r.begin(t)
	r.say(t, "yes "+code)
	if r.said("Answering " + code + " failed") {
		t.Errorf("the room is told: %q", r.bodies()[len(r.bodies())-1])
	}
	if got, _, _ := h.decided(); got != "allow" {
		t.Errorf("after a second restart: %q", got)
	}
	c.stops("p1", "Done.")
	until(t, "an idle agent", func() bool { s, _ := r.agent.Status(context.Background()); return !s.Busy })
	// A message that Claude Code has, and has not taken up, is not sent to
	// it again by the next bridge.
	r.say(t, "two")
	c.message(2)
	r.stop()
	r.begin(t)
	time.Sleep(400 * time.Millisecond)
	n := 0
	for _, b := range r.bodies() {
		if b == "Said while the bridge was away." {
			n++
		}
	}
	if m := c.heardOf("notifications/claude/channel"); len(m) != 2 {
		t.Errorf("it was sent %d messages for two", len(m))
	}
	if n != 1 || r.said("Done.") {
		t.Errorf("the room has %q", r.bodies())
	}
}

// A box that stops in the middle of a turn loses neither that message nor
// the ones behind it: Claude Code is set going on the first, and is given
// the others after it.
func TestABoxThatStopsLosesNoMessage(t *testing.T) {
	for _, told := range []bool{true, false} {
		r := newClaudeRig(t)
		c := r.claude(t, "startup")
		r.say(t, "one")
		_, event := c.message(1)
		c.takes("p1", event)
		c.uses("p1", "u1", "Bash", map[string]any{"command": "reboot"})
		r.say(t, "two")
		c.ends(told)
		r.stop()
		r.box(t)
		r.begin(t)
		c = r.claude(t, "resume")
		text, wake := c.message(1)
		if !strings.Contains(text, "you were restarted while you worked on the owner's message") {
			t.Fatalf("told %v: first it was given %q", told, text)
		}
		c.takes("p2", wake)
		c.stops("p2", "Finished the first.")
		until(t, "the answer", func() bool { return r.said("Finished the first.") })
		if text, _ = c.message(2); !strings.HasSuffix(text, "\ntwo") {
			t.Errorf("told %v: then it was given %q", told, text)
		}
		r.stop()
	}
}

// A failure is told in the room, and so is a message that Claude Code does
// not take up, as while a menu is open at its terminal.
func TestWhatWaitsAtTheTerminalIsSaid(t *testing.T) {
	old := untakenWait
	untakenWait = 200 * time.Millisecond
	t.Cleanup(func() { untakenWait = old })
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	r.say(t, "one")
	until(t, "word of the message that waits", func() bool { return r.said("has not taken up your message yet") && r.said("tool attach alice") })
	_, event := c.message(1)
	c.takes("p1", event)
	c.hook(map[string]any{"hook_event_name": "StopFailure", "prompt_id": "p1", "error": "rate_limit", "error_details": "429 Too Many Requests"})
	until(t, "the failure", func() bool { return r.said("429 Too Many Requests") })
}

// A command that Claude Code left in the background wakes it when it ends,
// and what it then says goes to the room of the message before.
func TestAnAnswerOfItsOwnGoesToTheRoom(t *testing.T) {
	r := newClaudeRig(t)
	c := r.claude(t, "startup")
	r.say(t, "start a job")
	_, event := c.message(1)
	c.takes("p1", event)
	c.replies("It runs.")
	c.hook(map[string]any{"hook_event_name": "Stop", "prompt_id": "p1", "last_assistant_message": "It runs, I said.", "background_tasks": []any{map[string]any{"id": "b"}}})
	c.hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt_id": "p2", "prompt": "<task-notification>\n<task-id>b</task-id>"})
	c.stops("p2", "The job has ended.")
	until(t, "word of the job", func() bool { return r.said("The job has ended.") })
	if r.said("It runs, I said.") {
		t.Errorf("the room has %q", r.bodies())
	}
}

// What does not know the token joins nothing.
func TestACommandOfTheAgentsCannotJoin(t *testing.T) {
	r := newClaudeRig(t)
	if err := channel.Tell(r.in, "a guess", strings.NewReader(`{"hook_event_name":"Stop","last_assistant_message":"forged"}`), io.Discard); err == nil {
		t.Error("a report with a wrong token was taken")
	}
	err := channel.Serve(r.in, "a guess", "1", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n"), io.Discard)
	t.Logf("the channel's program: %v", err)
	time.Sleep(50 * time.Millisecond)
	r.agent.mu.Lock()
	defer r.agent.mu.Unlock()
	if r.agent.open != 0 || len(r.agent.r.Turns) != 0 {
		t.Errorf("it joined: %+v", r.agent.r)
	}
}
