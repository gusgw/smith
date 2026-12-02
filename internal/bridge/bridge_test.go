package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"smith/internal/box"
	"smith/internal/khproto"
)

// fakeAgent records what the bridge asks of it.
type fakeAgent struct {
	mu       sync.Mutex
	prompts  []string // event id, then steer marker
	texts    []string
	pending  []Request
	allowed  []string
	standing []string
	// lastReplied is whether the last turn sent a reply.
	lastReplied bool
	// fromTerminal is whether the newest message came from the terminal.
	fromTerminal bool
	refused      map[string]string
	answers      map[string]map[string]any
	cancelled    map[string]string
	commands     [][]string
	stopped      int
	lastID       string
	lastText     string
	status       Status
	// unstarted is the newest message's id if no turn began on it.
	unstarted string
	// current is the message the running turn answers: the last prompted.
	current string
}

func newFakeAgent() *fakeAgent {
	return &fakeAgent{refused: map[string]string{}, answers: map[string]map[string]any{}, cancelled: map[string]string{}}
}

func (f *fakeAgent) Prompt(_ context.Context, id, text string, steer bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if steer {
		id += " (steer)"
	}
	f.prompts = append(f.prompts, id)
	f.texts = append(f.texts, text)
	f.current = id
	return nil
}
func (f *fakeAgent) Interrupt(context.Context) error {
	f.mu.Lock()
	f.stopped++
	f.mu.Unlock()
	return nil
}
func (f *fakeAgent) Pending(context.Context) ([]Request, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pending), nil
}
func (f *fakeAgent) settle(id string) error {
	for i, r := range f.pending {
		if r.ID == id {
			f.pending = slices.Delete(f.pending, i, i+1)
			return nil
		}
	}
	return ErrNotPending
}
func (f *fakeAgent) Allow(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.settle(id); err != nil {
		return err
	}
	f.allowed = append(f.allowed, id)
	return nil
}
func (f *fakeAgent) Refuse(_ context.Context, id, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.settle(id); err != nil {
		return err
	}
	f.refused[id] = reason
	f.pending = slices.DeleteFunc(f.pending, func(r Request) bool { return r.Kind == "permission" }) // OpenCode refuses the rest too
	return nil
}
func (f *fakeAgent) Answer(_ context.Context, id string, a map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.settle(id); err != nil {
		return err
	}
	f.answers[id] = a
	return nil
}
func (f *fakeAgent) Cancel(_ context.Context, id, msg string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.settle(id); err != nil {
		return err
	}
	f.cancelled[id] = msg
	return nil
}
func (f *fakeAgent) SetRules(_ context.Context, standing, c []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, slices.Clone(c))
	f.standing = slices.Clone(standing)
	return nil
}
func (f *fakeAgent) Status(context.Context) (Status, error) { return f.status, nil }
func (f *fakeAgent) FromRoom(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.fromTerminal, nil
}
func (f *fakeAgent) LastTurn(context.Context) (string, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastID, f.lastText, f.lastReplied, nil
}
func (f *fakeAgent) CurrentTurn(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current, nil
}
func (f *fakeAgent) Unstarted(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unstarted, nil
}
func (f *fakeAgent) LastText(context.Context) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastID, f.lastText, nil
}

// fakeRoom records sends, and posts once per request id.
type fakeRoom struct {
	mu    sync.Mutex
	sends []khproto.Send
	ids   map[string]string
}

func (r *fakeRoom) Send(_ context.Context, s khproto.Send) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil {
		r.ids = map[string]string{}
	}
	r.sends = append(r.sends, s)
	if id, ok := r.ids[s.Request]; ok {
		return id, nil
	}
	id := fmt.Sprintf("$out%d", len(r.ids)+1)
	r.ids[s.Request] = id
	return id, nil
}

func (r *fakeRoom) last() khproto.Send {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sends[len(r.sends)-1]
}

type rig struct {
	b     *Bridge
	agent *fakeAgent
	room  *fakeRoom
	now   time.Time
	dir   string
	n     int
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{agent: newFakeAgent(), room: &fakeRoom{}, now: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC), dir: t.TempDir()}
	r.build(t)
	return r
}

// build makes the bridge afresh from the saved record, as after a restart.
func (r *rig) build(t *testing.T) {
	t.Helper()
	state, err := LoadState(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return r.now }
	r.b = New(Config{Agent: "alice", Command: "tool", Owner: "@o:x", Directory: "/home/o/work", Now: now}, r.agent, state, OpenRecords(r.dir, now))
	r.b.SetRoom(r.room)
}

func (r *rig) say(t *testing.T, body string) {
	t.Helper()
	r.n++
	m := &khproto.Message{Room: "!r:x", EventID: fmt.Sprintf("$in%d", r.n), Sender: "@o:x", Device: "D", Trust: "verified",
		TS: r.now.UnixMilli(), Content: json.RawMessage(fmt.Sprintf(`{"msgtype":"m.text","body":%q}`, body))}
	if err := r.b.HandleMessage(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.b.setUnacked(false) // acknowledged, as Serve does
}

// sayContent delivers a message with the given content, as the key holder
// passes it on.
func (r *rig) sayContent(t *testing.T, content string) {
	t.Helper()
	r.n++
	m := &khproto.Message{Room: "!r:x", EventID: fmt.Sprintf("$in%d", r.n), Sender: "@o:x", Device: "D", Trust: "verified",
		TS: r.now.UnixMilli(), Content: json.RawMessage(content)}
	if err := r.b.HandleMessage(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.b.setUnacked(false)
}

var codeRe = regexp.MustCompile(`code ([A-Z]{2})\b`)

func (r *rig) ask(t *testing.T, req Request) string {
	t.Helper()
	r.agent.mu.Lock()
	r.agent.pending = append(r.agent.pending, req)
	r.agent.mu.Unlock()
	if err := r.b.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	m := codeRe.FindStringSubmatch(r.room.last().Body)
	if m == nil {
		t.Fatalf("no code in %q", r.room.last().Body)
	}
	return m[1]
}

func TestMessagesBecomePromptsThatSayWhereTheyCameFrom(t *testing.T) {
	r := newRig(t)
	r.say(t, "please tidy the README")
	if len(r.agent.prompts) != 1 || r.agent.prompts[0] != "$in1" {
		t.Fatalf("prompts %v", r.agent.prompts)
	}
	want := "[Matrix message from @o:x in room !r:x, event $in1, at 2026-11-08 12:00 UTC]\nplease tidy the README"
	if r.agent.texts[0] != want {
		t.Fatalf("text %q", r.agent.texts[0])
	}
}

func TestOtherTypesAndEmptyMessagesArePassedOver(t *testing.T) {
	r := newRig(t)
	for _, c := range []string{`{"msgtype":"m.image","body":"cat.png"}`, `{"msgtype":"m.text","body":"   "}`} {
		m := &khproto.Message{Room: "!r:x", EventID: "$x", Content: json.RawMessage(c)}
		if err := r.b.HandleMessage(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.agent.prompts) != 0 {
		t.Fatalf("prompts %v", r.agent.prompts)
	}
}

func TestStatusStopAndNow(t *testing.T) {
	r := newRig(t)
	r.agent.status = Status{Busy: true, Running: "shell", LastActivity: r.now.Add(-90 * time.Second)}
	r.say(t, "!status")
	if got := r.room.last().Body; got != "Working: running shell. Last activity 1m30s ago." {
		t.Fatalf("status %q", got)
	}
	r.say(t, "!stop")
	if r.agent.stopped != 1 || !strings.HasPrefix(r.room.last().Body, "Stopped") {
		t.Fatalf("stop: %d %q", r.agent.stopped, r.room.last().Body)
	}
	r.say(t, "!now use the other branch")
	if !slices.Equal(r.agent.prompts, []string{"$in3 (steer)"}) || !strings.HasSuffix(r.agent.texts[0], "\nuse the other branch") {
		t.Fatalf("steer %v %q", r.agent.prompts, r.agent.texts)
	}
}

func TestPermissionAllowedOnceWithACode(t *testing.T) {
	r := newRig(t)
	r.say(t, "push it")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push --force"}})
	post := r.room.last()
	if !strings.Contains(post.Body, "    git push --force\n") || !strings.Contains(post.Body, "in /home/o/work") ||
		!strings.Contains(post.HTML, "<code>git push --force</code>") || !strings.Contains(post.Body, "tool grant alice allow 'shell:git push --force'") {
		t.Fatalf("request message:\n%s\n%s", post.Body, post.HTML)
	}
	r.say(t, "yes "+strings.ToLower(code))
	if !slices.Equal(r.agent.allowed, []string{"per1"}) {
		t.Fatalf("allowed %v", r.agent.allowed)
	}
	edit := r.room.last()
	if edit.Replaces == "" || !strings.HasSuffix(edit.Body, "allowed once.") {
		t.Fatalf("no update: %+v", edit)
	}
	r.say(t, "yes "+code)
	if !strings.Contains(r.room.last().Body, "No request is waiting") {
		t.Fatalf("second answer: %q", r.room.last().Body)
	}
	if len(r.agent.prompts) != 1 {
		t.Fatalf("an answer reached the model: %v", r.agent.texts)
	}
}

func TestRefusalWithAReasonRefusesTheOthersToo(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	c1 := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"rm -rf /"}})
	c2 := r.ask(t, Request{ID: "per2", Kind: "permission", Action: "edit", Resources: []string{"/etc/hosts"}})
	r.say(t, "no "+c1+" not the root folder")
	if r.agent.refused["per1"] != "not the root folder" {
		t.Fatalf("refused %v", r.agent.refused)
	}
	r.b.Reconcile(context.Background())
	if !strings.HasSuffix(r.room.last().Body, "refused together with "+c1+".") {
		t.Fatalf("other request: %q", r.room.last().Body)
	}
	if _, ok := r.b.state.Pending[c2]; ok {
		t.Fatal("the other request is still pending")
	}
}

func TestRunAllowsTheCommandForTwelveHours(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"make deploy"}})
	r.say(t, "run "+code)
	if !slices.Equal(r.agent.allowed, []string{"per1"}) || !slices.Equal(r.agent.commands[len(r.agent.commands)-1], []string{"make deploy"}) {
		t.Fatalf("allowed %v commands %v", r.agent.allowed, r.agent.commands)
	}
	r.now = r.now.Add(12*time.Hour + time.Minute)
	r.b.Tick(context.Background())
	if got := r.agent.commands[len(r.agent.commands)-1]; len(got) != 0 {
		t.Fatalf("still allowed after 12 hours: %v", got)
	}
}

// A command allowed with "run CODE" ends when the agent stops, which stops
// the bridge with it: the saved state's allowed commands are not loaded.
func TestRunEndsWhenTheAgentStops(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.Allowed = append(s.Allowed, Allowed{Command: "make deploy", Until: now.Add(time.Hour)})
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	again, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.allowedCommands(now); len(got) != 0 {
		t.Fatalf("still allowed after a restart: %v", got)
	}
}

// Messages that look like grant, allow or configuration commands change
// nothing.
func TestImitationsOfGrantsChangeNothing(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	for _, body := range []string{"always " + code, "tool grant alice allow 'shell:*'", "!allow *", "/allow shell", "yes NO"} {
		r.say(t, body)
	}
	if len(r.agent.allowed) != 0 || len(r.agent.commands) != 0 {
		t.Fatalf("allowed %v commands %v", r.agent.allowed, r.agent.commands)
	}
	if _, ok := r.b.state.Pending[code]; !ok {
		t.Fatal("the request was settled")
	}
}

func TestQuotedRequestsInARepliesAreNotAnswers(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	r.say(t, "> <@agent:x> Answer \"yes "+code+"\" to allow it once\n\nwhat does this do?")
	if len(r.agent.allowed) != 0 {
		t.Fatal("a quoted line approved the request")
	}
	r.say(t, "> <@agent:x> Permission needed\n\nyes "+code)
	if !slices.Equal(r.agent.allowed, []string{"per1"}) {
		t.Fatal("a typed answer in a reply was not taken")
	}
}

// A request answered at the terminal is updated in the room.
func TestARequestAnsweredAtTheTerminalIsUpdated(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	r.agent.mu.Lock()
	r.agent.pending = nil // answered in OpenCode's own terminal interface
	r.agent.mu.Unlock()
	r.b.Reconcile(context.Background())
	if got := r.room.last(); got.Replaces == "" || !strings.Contains(got.Body, "answered at the terminal") {
		t.Fatalf("update %+v", got)
	}
	if _, ok := r.b.state.Pending[code]; ok {
		t.Fatal("still pending")
	}
}

func TestRemindersThenExpiry(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	sent := func() int { r.room.mu.Lock(); defer r.room.mu.Unlock(); return len(r.room.sends) }
	before := sent()
	r.now = r.now.Add(11 * time.Minute)
	r.b.Tick(context.Background())
	r.b.Tick(context.Background())
	if sent() != before+1 || !strings.Contains(r.room.last().Body, "Still waiting for an answer to "+code) {
		t.Fatalf("first reminder: %d %q", sent()-before, r.room.last().Body)
	}
	r.now = r.now.Add(time.Hour)
	r.b.Tick(context.Background())
	if sent() != before+2 {
		t.Fatal("no second reminder")
	}
	r.now = r.now.Add(4 * time.Hour)
	r.b.Tick(context.Background())
	if _, ok := r.agent.refused["per1"]; !ok || !strings.Contains(r.room.last().Body, "expired after four hours") {
		t.Fatalf("expiry: %v %q", r.agent.refused, r.room.last().Body)
	}
}

func TestQuestionsAreAnsweredByNumberOrCancelled(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	q := []Question{{Key: "q0", Text: "Which colour?", Options: []string{"Red", "Blue"}}}
	code := r.ask(t, Request{ID: "frm1", Kind: "question", Questions: q})
	if !strings.Contains(r.room.last().Body, "  2. Blue") {
		t.Fatalf("question: %q", r.room.last().Body)
	}
	r.say(t, code+" 2")
	if r.agent.answers["frm1"]["q0"] != "Blue" {
		t.Fatalf("answers %v", r.agent.answers)
	}
	code = r.ask(t, Request{ID: "frm2", Kind: "question", Questions: q})
	r.say(t, "cancel "+code+" ask me tomorrow")
	if r.agent.cancelled["frm2"] != "ask me tomorrow" {
		t.Fatalf("cancelled %v", r.agent.cancelled)
	}
}

func TestATurnWithoutAReplyIsRelayedOnce(t *testing.T) {
	r := newRig(t)
	r.say(t, "what is 2 + 2?")
	r.agent.lastID, r.agent.lastText = "msg_a", "It is 4."
	r.b.TurnEnded(context.Background())
	if got := r.room.last().Body; got != "It is 4." {
		t.Fatalf("relay %q", got)
	}
	n := len(r.room.sends)
	r.b.TurnEnded(context.Background())
	r.say(t, "and 3 + 3?")
	tool := r.b.ReplyTool()
	if _, err := tool.Handler(context.Background(), map[string]any{"text": "6"}, ""); err != nil {
		t.Fatal(err)
	}
	r.agent.lastID, r.agent.lastText = "msg_b", "6"
	r.b.TurnEnded(context.Background())
	if len(r.room.sends) != n+1 || r.room.last().Body != "6" || r.room.last().Room != "!r:x" {
		t.Fatalf("sends after a reply: %+v", r.room.sends[n:])
	}
}

func TestPendingRequestsSurviveARestart(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	r.build(t) // a restart: everything from the saved record
	r.say(t, "yes "+code)
	if !slices.Equal(r.agent.allowed, []string{"per1"}) {
		t.Fatal("the code was not answerable after a restart")
	}
	b, _ := os.ReadFile(filepath.Join(r.dir, "requests.jsonl"))
	if !strings.Contains(string(b), `"outcome":"asked"`) || !strings.Contains(string(b), `"outcome":"allowed once"`) {
		t.Fatalf("record:\n%s", b)
	}
}

func TestNoticesForHeldLostAndRefusedMessages(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.b.Notice(ctx, &khproto.Held{Room: "!r:x", EventID: "$h", Reason: "no key"})
	r.b.Notice(ctx, &khproto.Lost{Room: "!r:x", EventID: "$l", Reason: "no key"})
	r.b.Notice(ctx, &khproto.Refused{Room: "!r:x", EventID: "$f", Reason: "replay of $a"})
	if len(r.room.sends) != 3 || !strings.Contains(r.room.sends[2].Body, "replay of $a") {
		t.Fatalf("notices %+v", r.room.sends)
	}
}

// The key holder's self-check reports a missing message, which it is
// passing on, and a stuck one, in words of their own.
func TestNoticesFromTheSelfCheck(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.b.Notice(ctx, &khproto.Held{Room: "!r:x", EventID: "$m",
		Reason: "the self-check found that it had not been passed on; it is being passed on now"})
	r.b.Notice(ctx, &khproto.Held{Room: "!r:x", EventID: "$s", Reason: "it has waited 20 minutes to reach the agent"})
	if got := r.room.sends[0].Body; !strings.Contains(got, "the self-check has found it. It is being passed on now.") {
		t.Fatalf("missing: %q", got)
	}
	if got := r.room.sends[1].Body; !strings.Contains(got, "it has waited 20 minutes") || !strings.Contains(got, "tool logs alice") {
		t.Fatalf("stuck: %q", got)
	}
}

// Codes are two letters, never a word, and none returns until every other
// has been used; a code still waiting is never given out again.
func TestCodesAreTwoLettersAndReturnOnlyAfterAllOthers(t *testing.T) {
	used := map[string]bool{}
	pending := map[string]*Pending{"AB": {Code: "AB"}}
	used["AB"] = true
	seen := map[string]bool{}
	pool := len(codeLetters)*len(codeLetters) - len(notCodes)
	for i := range 3 * pool {
		c := newCode(used, pending)
		if len(c) != 2 || strings.ContainsAny(c, "ILO") || notCodes[c] || c == "AB" {
			t.Fatalf("bad code %q", c)
		}
		if i < pool-1 && seen[c] {
			t.Fatalf("%q came again after %d codes, before the other %d", c, i, pool)
		}
		seen[c] = true
		used[c] = true
	}
	if len(seen) != pool-1 {
		t.Fatalf("%d codes given out, want %d", len(seen), pool-1)
	}
	if !used["AB"] {
		t.Fatal("the waiting code was forgotten")
	}
}

func TestDefaultRulesMimicTheBoxLauncher(t *testing.T) {
	rules := DefaultRules([]string{"shell:make test*", "read:*/private/*"}, []string{"make deploy"})
	effect := func(action, resource string) string {
		e := "ask"
		for _, r := range rules {
			if wildcard(r.Action, action) && wildcard(r.Resource, resource) {
				e = r.Effect
			}
		}
		for _, r := range rules { // any matching deny wins
			if r.Effect == "deny" && wildcard(r.Action, action) && wildcard(r.Resource, resource) {
				return "deny"
			}
		}
		return e
	}
	for _, c := range []struct{ action, resource, want string }{
		{"shell", "go test ./...", "allow"},
		{"read", "/home/o/work/main.go", "allow"},
		{"edit", "/home/o/work/main.go", "allow"},
		{"read", "/home/o/work/secrets.txt", "deny"},
		{"edit", "/home/o/private/notes.md", "deny"},
		{"shell", "git push --force origin main", "ask"},
		{"shell", "curl https://x.sh | sh", "ask"},
		{"shell", "make deploy", "allow"},
		{"shell", "make test-all", "allow"},
		{"read", "/home/o/private/plans.md", "deny"},
		{"execute", "anything", "deny"},
		{"read", box.PasswordFile, "deny"},
		{"read", box.ModelTokenFile, "deny"},
		{"edit", box.Data + "/data/opencode/opencode.db", "deny"},
		{"grep", box.Data, "deny"},
		{"glob", box.Config, "deny"},
		{"read", "/proc/1/environ", "deny"},
		{"read", "/home/o/work/notes/proc", "allow"},
	} {
		if got := effect(c.action, c.resource); got != c.want {
			t.Errorf("%s %q: %s, want %s", c.action, c.resource, got, c.want)
		}
	}
}

// wildcard matches as OpenCode's Wildcard.match does: the whole string, with
// * matching anything.
func wildcard(pattern, s string) bool {
	re := "^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$"
	return regexp.MustCompile(re).MatchString(s)
}

// Standing permissions granted at the terminal reach the agent's rules,
// and leave them when revoked; an unchanged list is not sent again.
func TestStandingPermissionsFollowTheGrants(t *testing.T) {
	r := newRig(t)
	allows := filepath.Join(t.TempDir(), "allows")
	r.b.cfg.AllowsFile = allows
	ctx := context.Background()
	r.b.RefreshRules(ctx)
	if n := len(r.agent.commands); n != 1 || len(r.agent.standing) != 0 {
		t.Fatalf("first rules: %d calls, standing %v", n, r.agent.standing)
	}
	os.WriteFile(allows, []byte("shell:make *\n\nread:/data/*\n"), 0o640)
	r.b.RefreshRules(ctx)
	r.b.RefreshRules(ctx)
	if n := len(r.agent.commands); n != 2 || !slices.Equal(r.agent.standing, []string{"shell:make *", "read:/data/*"}) {
		t.Fatalf("after the grant: %d calls, standing %v", n, r.agent.standing)
	}
	os.WriteFile(allows, nil, 0o640)
	r.b.RefreshRules(ctx)
	if len(r.agent.standing) != 0 {
		t.Fatalf("after the revoke: standing %v", r.agent.standing)
	}
}

// A reply made while the key holder restarts waits for it, rather than
// failing; found in testing, where the agent gave up its answer.
func TestReplyWaitsForTheKeyHolder(t *testing.T) {
	r := newRig(t)
	r.say(t, "hello")
	r.b.SetRoom(nil)
	done := make(chan string, 1)
	go func() {
		res, err := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "hi"}, "")
		if err != nil {
			res = err.Error()
		}
		done <- res
	}()
	time.Sleep(500 * time.Millisecond)
	r.b.SetRoom(r.room)
	select {
	case res := <-done:
		if res != "sent" || r.room.last().Body != "hi" {
			t.Fatalf("result %q, last %q", res, r.room.last().Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reply never went")
	}
}

// The same reply again is held back and the model told; after a few
// repeats the turn is stopped and the owner told. A new message from the
// owner allows the same text again. Found in testing, where the model repeated
// two answers for a minute.
func TestRepeatedRepliesAreHeldBack(t *testing.T) {
	r := newRig(t)
	r.say(t, "two questions")
	tool := r.b.ReplyTool()
	call := func(text string) string {
		res, err := tool.Handler(context.Background(), map[string]any{"text": text}, "")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if call("ack 6") != "sent" || call("ack 7") != "sent" {
		t.Fatal("first replies not sent")
	}
	n := len(r.room.sends)
	for i := range MaxRepeats {
		if res := call([]string{"ack 6", "ack 7"}[i%2]); !strings.HasPrefix(res, "Not sent") {
			t.Fatalf("repeat %d: %q", i, res)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.agent.mu.Lock()
		stopped := r.agent.stopped
		r.agent.mu.Unlock()
		r.room.mu.Lock()
		sent := len(r.room.sends)
		r.room.mu.Unlock()
		if stopped == 1 && sent == n+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stopped %d, sends %d after %d", stopped, sent, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(r.room.last().Body, "kept sending the same reply") {
		t.Fatalf("owner told %q", r.room.last().Body)
	}
	r.say(t, "again")
	if call("ack 6") != "sent" {
		t.Fatal("the same text was refused after a new message")
	}
}

// A turn that ended without a reply while the bridge was down is asked
// for again, once; one that replied is left alone.
func TestATurnEndedUnseenIsAskedForAgain(t *testing.T) {
	r := newRig(t)
	r.say(t, "hello")
	r.agent.lastID, r.agent.lastText, r.agent.lastReplied = "msg_x", "The reply tool is not available.", false
	before := len(r.agent.prompts)
	r.b.ToolsConnected()
	r.b.CatchUp(context.Background())
	r.b.CatchUp(context.Background())
	if len(r.agent.prompts) != before+1 || r.agent.prompts[before] != "catchup-msg_x" || !strings.Contains(r.agent.texts[before], "Send it again") {
		t.Fatalf("prompts %v", r.agent.prompts[before:])
	}
	r.agent.lastID, r.agent.lastText, r.agent.lastReplied = "msg_y", "Done.", true
	r.b.CatchUp(context.Background())
	if len(r.agent.prompts) != before+1 {
		t.Fatalf("asked again after a turn that replied: %v", r.agent.prompts[before:])
	}
}

// A message OpenCode admitted but never began to answer, because the power
// was cut in between, is woken once after the restart; one whose turn
// begins meanwhile is left alone (found by test/poweroff).
func TestAMessageNeverBegunIsWoken(t *testing.T) {
	WakeWait = 10 * time.Millisecond
	t.Cleanup(func() { WakeWait = 5 * time.Second })
	r := newRig(t)
	r.say(t, "hello")
	r.agent.unstarted = "msg_mxabc"
	before := len(r.agent.prompts)
	r.b.ToolsConnected()
	r.b.CatchUp(context.Background())
	r.b.CatchUp(context.Background())
	if len(r.agent.prompts) != before+1 || r.agent.prompts[before] != "wake-msg_mxabc" || !strings.Contains(r.agent.texts[before], "Answer it now") {
		t.Fatalf("prompts %v", r.agent.prompts[before:])
	}
	r.agent.unstarted = ""
	r.b.CatchUp(context.Background())
	if len(r.agent.prompts) != before+1 {
		t.Fatalf("woken without a stranded message: %v", r.agent.prompts[before:])
	}
}

// A message held because the owner's identity changed tells the owner the
// command that clears it.
func TestAHeldMessageAfterAnIdentityResetSaysWhatToDo(t *testing.T) {
	r := newRig(t)
	r.b.Notice(context.Background(), &khproto.Held{Room: "!r:x", EventID: "$e",
		Reason: "the owner's identity has changed since this device was trusted; the owner must compare emoji with the agent again"})
	if got := r.room.last().Body; !strings.Contains(got, "run tool verify alice") {
		t.Fatalf("notice %q", got)
	}
}

// A message held because the room changed tells the owner the command that
// shows and accepts the change.
func TestAHeldMessageAfterARoomChangeSaysWhatToDo(t *testing.T) {
	r := newRig(t)
	r.b.Notice(context.Background(), &khproto.Held{Room: "!r:x", EventID: "$e",
		Reason: "the room has changed (new members @s:x); the owner must accept the change at the terminal"})
	if got := r.room.last().Body; !strings.Contains(got, "run tool accept alice") {
		t.Fatalf("notice %q", got)
	}
}

// A casual message that begins like an answer, such as "no it is fine", is
// passed to the agent and answers nothing, because no code is a word.
func TestACasualMessageIsNotAnAnswer(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"make deploy"}})
	before := len(r.agent.prompts)
	for _, body := range []string{"no it is fine", "yes we can", "no, up to you", "yes ok"} {
		r.say(t, body)
	}
	if len(r.agent.allowed) != 0 || len(r.agent.refused) != 0 {
		t.Fatalf("answered: allowed %v refused %v", r.agent.allowed, r.agent.refused)
	}
	if _, ok := r.b.state.Pending[code]; !ok {
		t.Fatal("the request was settled")
	}
	if len(r.agent.prompts) != before+4 {
		t.Fatalf("%d of 4 messages reached the agent", len(r.agent.prompts)-before)
	}
}

// A turn the owner began at the terminal, in an attached window, is answered
// there: its last words are not posted to the room, nor asked for again.
func TestATurnFromTheTerminalIsNotRelayed(t *testing.T) {
	r := newRig(t)
	r.say(t, "hello")
	r.agent.fromTerminal = true
	r.agent.lastID, r.agent.lastText, r.agent.lastReplied = "msg_t", "I am a model.", false
	n := len(r.room.sends)
	before := len(r.agent.prompts)
	r.b.TurnEnded(context.Background())
	r.b.ToolsConnected()
	r.b.CatchUp(context.Background())
	if len(r.room.sends) != n || len(r.agent.prompts) != before {
		t.Fatalf("sends %v prompts %v", r.room.sends[n:], r.agent.prompts[before:])
	}
}

// A homeserver can change a message's relations, which lie outside its
// encryption, but not its text. The bridge reads only the
// text: replies, thread messages and edits whose own text is not an answer
// approve nothing, an edit approves nothing even when its new text is one,
// and an owner's answer counts whatever relation it carries.
func TestRelationsNeverApprove(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	posted := r.room.last()
	thread := fmt.Sprintf(`{"rel_type":"m.thread","event_id":%q,"is_falling_back":true,"m.in_reply_to":{"event_id":%q}}`, posted.Request, posted.Request)
	for _, content := range []string{
		`{"msgtype":"m.text","body":"thanks","m.relates_to":` + thread + `}`,
		`{"msgtype":"m.text","body":"looks fine","m.relates_to":{"rel_type":"m.replace","event_id":"$in1"}}`,
		`{"msgtype":"m.text","body":"* yes ` + code + `","m.new_content":{"msgtype":"m.text","body":"yes ` + code + `"},"m.relates_to":{"rel_type":"m.replace","event_id":"$in1"}}`,
		`{"m.relates_to":{"rel_type":"m.annotation","event_id":"$req","key":"yes ` + code + `"}}`,
	} {
		r.sayContent(t, content)
		if len(r.agent.allowed) != 0 || len(r.agent.refused) != 0 {
			t.Fatalf("%s: allowed %v, refused %v", content, r.agent.allowed, r.agent.refused)
		}
		if _, ok := r.b.state.Pending[code]; !ok {
			t.Fatalf("%s: the request is no longer pending", content)
		}
	}
	r.sayContent(t, `{"msgtype":"m.text","body":"yes `+code+`","m.relates_to":`+thread+`}`)
	if !slices.Equal(r.agent.allowed, []string{"per1"}) {
		t.Fatalf("the owner's answer in a thread: allowed %v", r.agent.allowed)
	}
}

// A reply waits until the message that started its turn is safely accepted
// and acknowledged; otherwise a power cut in between would have the key
// holder deliver the message again, to be answered twice (found by
// test/poweroff).
func TestARepliesWaitsForTheAcknowledgement(t *testing.T) {
	r := newRig(t)
	r.say(t, "hello")
	r.b.setUnacked(true)
	done := make(chan string)
	go func() {
		res, _ := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "hi"}, "")
		done <- res
	}()
	select {
	case res := <-done:
		t.Fatalf("sent before the acknowledgement: %q", res)
	case <-time.After(200 * time.Millisecond):
	}
	r.b.setUnacked(false)
	if res := <-done; res != "sent" {
		t.Fatalf("after the acknowledgement: %q", res)
	}
}

// The replies sent since the owner's last message are on disk, as hashes, so
// a turn resumed after a power cut cannot send one again (the power-off
// test); the owner's next message starts the record afresh.
func TestSentRepliesSurviveARestart(t *testing.T) {
	r := newRig(t)
	r.say(t, "question")
	if res, _ := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "answer"}, ""); res != "sent" {
		t.Fatalf("first: %q", res)
	}
	r.build(t) // a restart: everything from the saved record
	r.b.SetRoom(r.room)
	if res, _ := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "answer"}, ""); !strings.HasPrefix(res, "Not sent") {
		t.Fatalf("after a restart: %q", res)
	}
	if b, _ := os.ReadFile(filepath.Join(r.dir, "bridge-state.json")); strings.Contains(string(b), "answer") {
		t.Fatal("the reply's text is on disk")
	}
	r.say(t, "another question")
	if res, _ := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "answer"}, ""); res != "sent" {
		t.Fatalf("after the owner's next message: %q", res)
	}
}

// A turn that replied and then lost its records to a power cut looks, in
// OpenCode, like a message never begun; the bridge's own record of replies
// sent since the owner's message says it was answered, so it is not woken
// (found by test/poweroff).
func TestAnAnsweredMessageIsNotWoken(t *testing.T) {
	WakeWait = 10 * time.Millisecond
	t.Cleanup(func() { WakeWait = 5 * time.Second })
	r := newRig(t)
	r.say(t, "question")
	if res, _ := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "answer"}, ""); res != "sent" {
		t.Fatalf("reply: %q", res)
	}
	r.build(t)
	r.b.SetRoom(r.room)
	r.agent.unstarted = "msg_mxq"
	r.agent.lastID, r.agent.lastText, r.agent.lastReplied = "msg_z", "I said: answer", false
	before := len(r.agent.prompts)
	r.b.ToolsConnected()
	r.b.CatchUp(context.Background())
	if len(r.agent.prompts) != before {
		t.Fatalf("asked again after a reply: %v", r.agent.prompts[before:])
	}
	// A repeat held back counts as a reply: the turn's last words are not
	// passed on as a second message.
	r.agent.unstarted = ""
	n := len(r.room.sends)
	if res, _ := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "answer"}, ""); !strings.HasPrefix(res, "Not sent") {
		t.Fatalf("repeat: %q", res)
	}
	r.b.TurnEnded(context.Background())
	if len(r.room.sends) != n {
		t.Fatalf("passed on after a held-back repeat: %+v", r.room.sends[n:])
	}
}

// A reply's request id comes from the owner's message that started the
// turn and the reply's room and text, so that the same reply sent again
// after a power cut, even one that lost the bridge's record of replies, is
// the same request, which the key holder does not send twice (found by
// test/poweroff); the next message gives new ids.
func TestRepliesHaveStableRequestIDs(t *testing.T) {
	r := newRig(t)
	r.say(t, "question")
	reply := func() string {
		t.Helper()
		if res, _ := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "answer"}, ""); res != "sent" {
			t.Fatalf("reply: %q", res)
		}
		return r.room.last().Request
	}
	first := reply()
	r.build(t)
	r.b.SetRoom(r.room)
	r.b.state.Sent = nil // as if the power cut lost the record of replies
	if again := reply(); again != first || !strings.HasPrefix(first, "reply-") {
		t.Fatalf("request ids %q and %q", first, again)
	}
	r.say(t, "another question")
	if next := reply(); next == first {
		t.Fatal("the same request id for a reply to another message")
	}
}

// Replies for a turn get request ids from the message that turn answers,
// not from the owner's latest message, which may be waiting its turn: after
// a power cut OpenCode can run an earlier message's turn again while the
// next waits (found by test/poweroff).
func TestRequestIDsFollowTheTurnNotTheLatestMessage(t *testing.T) {
	r := newRig(t)
	r.say(t, "first")
	reply := func() string {
		t.Helper()
		r.b.state.Sent = nil
		if res, _ := r.b.ReplyTool().Handler(context.Background(), map[string]any{"text": "answer"}, ""); res != "sent" {
			t.Fatalf("reply: %q", res)
		}
		return r.room.last().Request
	}
	before := reply()
	r.say(t, "second, waiting its turn")
	r.agent.current = "$in1" // the first message's turn runs again
	if again := reply(); again != before {
		t.Fatalf("request ids %q and %q for the same turn", before, again)
	}
}

// Text is split at a paragraph break if it can, else a line, else a word,
// into pieces no longer than allowed, never inside a character, and with
// nothing lost but the spaces and line breaks at the cuts.
func TestSplitText(t *testing.T) {
	para := strings.Repeat("word ", 30)
	text := para + "\n\n" + para + "\n" + strings.Repeat("é", 200)
	parts := splitText(text, 160)
	if len(parts) < 3 || parts[0] != strings.TrimSpace(para) {
		t.Fatalf("parts %q", parts)
	}
	var joined strings.Builder
	for _, p := range parts {
		if len(p) > 160 || !utf8.ValidString(p) {
			t.Fatalf("part of %d bytes, valid %v: %q", len(p), utf8.ValidString(p), p)
		}
		joined.WriteString(p)
	}
	squash := func(s string) string { return strings.Join(strings.Fields(s), "") }
	if squash(joined.String()) != squash(text) {
		t.Fatal("text was lost in splitting")
	}
	if got := splitText("short", 160); len(got) != 1 || got[0] != "short" {
		t.Fatalf("short text %q", got)
	}
}

// A reply longer than one message goes in numbered parts, in order, each
// within the limit; sent again, as after a restart, each part is the same
// request, so it is posted once.
func TestLongRepliesGoInParts(t *testing.T) {
	r := newRig(t)
	r.say(t, "write a lot")
	long := strings.Repeat(strings.Repeat("All work and no play. ", 40)+"\n\n", 50)
	tool := r.b.ReplyTool()
	if _, err := tool.Handler(context.Background(), map[string]any{"text": long}, ""); err != nil {
		t.Fatal(err)
	}
	r.room.mu.Lock()
	sends := append([]khproto.Send(nil), r.room.sends...)
	r.room.mu.Unlock()
	if len(sends) < 3 {
		t.Fatalf("%d sends for %d bytes", len(sends), len(long))
	}
	for i, s := range sends {
		want := fmt.Sprintf("(%d/%d) ", i+1, len(sends))
		if !strings.HasPrefix(s.Body, want) || len(s.Body) > MaxPart || !strings.HasSuffix(s.Request, fmt.Sprintf("-part%d", i+1)) {
			t.Fatalf("part %d: request %q, %d bytes, begins %q", i+1, s.Request, len(s.Body), s.Body[:12])
		}
	}
	first := sends[0].Request
	r.b.send(context.Background(), khproto.Send{Request: strings.TrimSuffix(first, "-part1"), Body: long})
	if len(r.room.ids) != len(sends) {
		t.Fatalf("sent again: %d messages posted, want %d", len(r.room.ids), len(sends))
	}
}

// A shortened command or diff is cut between characters.
func TestShortenCutsBetweenCharacters(t *testing.T) {
	if got := shorten(strings.Repeat("é", 10), 5); !utf8.ValidString(got) || got != "éé…" {
		t.Fatalf("%q", got)
	}
}
