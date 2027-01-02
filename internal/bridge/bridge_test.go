package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

	"golang.org/x/sys/unix"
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
	failure      Failure
	answered     []Answer
	// stranded is what waits with nothing working on it, and released what
	// the agent was set going on.
	stranded Stranded
	released []string
	// current is the message the running turn answers: the last prompted.
	current string
	// failAt makes the prompt of that number fail, counting from 1.
	failAt int
}

func newFakeAgent() *fakeAgent {
	return &fakeAgent{refused: map[string]string{}, answers: map[string]map[string]any{}, cancelled: map[string]string{}}
}

func (f *fakeAgent) Prompt(_ context.Context, id, text string, steer bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAt != 0 && len(f.prompts)+1 == f.failAt {
		return errors.New("the agent is away")
	}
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
func (f *fakeAgent) LastFailure(context.Context) (Failure, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failure, nil
}
func (f *fakeAgent) FromRoom(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.fromTerminal, nil
}

// Ended gives answers if a test set them, and otherwise the one answer that
// lastID, lastText and lastReplied describe.
func (f *fakeAgent) Ended(_ context.Context, since string) ([]Answer, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.answered != nil {
		return f.answered, "end-" + f.answered[len(f.answered)-1].TextID, nil
	}
	if f.lastID == "" {
		return nil, "", nil
	}
	return []Answer{{Turn: f.current, FromRoom: !f.fromTerminal, Replied: f.lastReplied, TextID: f.lastID, Text: f.lastText}}, "end-" + f.lastID, nil
}
func (f *fakeAgent) Stranded(context.Context) (Stranded, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stranded, nil
}
func (f *fakeAgent) Release(_ context.Context, queued string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, queued)
	return nil
}
func (f *fakeAgent) CurrentTurn(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current, nil
}

// fakeRoom records sends, and posts once per request id.
type fakeRoom struct {
	mu    sync.Mutex
	sends []khproto.Send
	files []khproto.SendFile
	polls []khproto.SendPoll
	ends  []khproto.EndPoll
	ids   map[string]string
	// fileErr, if set, is how the next file's sending fails.
	fileErr error
	// noPolls answers polls as a key holder that cannot post them.
	noPolls bool
	// refuse, if set, says how a send fails, or nil.
	refuse func(khproto.Send) error
}

func (r *fakeRoom) id(request string) string {
	if r.ids == nil {
		r.ids = map[string]string{}
	}
	if id, ok := r.ids[request]; ok {
		return id
	}
	id := fmt.Sprintf("$out%d", len(r.ids)+1)
	r.ids[request] = id
	return id
}

func (r *fakeRoom) SendPoll(_ context.Context, s khproto.SendPoll) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.noPolls {
		return "", &khproto.Error{Code: khproto.CodeUnknownType, Message: "unknown message type send_poll", Request: s.Request}
	}
	r.polls = append(r.polls, s)
	return r.id(s.Request), nil
}

func (r *fakeRoom) EndPoll(_ context.Context, s khproto.EndPoll) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ends = append(r.ends, s)
	return r.id(s.Request), nil
}

func (r *fakeRoom) SendFile(_ context.Context, s khproto.SendFile) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.fileErr; err != nil {
		r.fileErr = nil
		return "", err
	}
	if r.ids == nil {
		r.ids = map[string]string{}
	}
	r.files = append(r.files, s)
	if id, ok := r.ids[s.Request]; ok {
		return id, nil
	}
	id := fmt.Sprintf("$out%d", len(r.ids)+1)
	r.ids[s.Request] = id
	return id, nil
}

func (r *fakeRoom) Send(_ context.Context, s khproto.Send) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refuse != nil {
		if err := r.refuse(s); err != nil {
			return "", err
		}
	}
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
	// judge is the socket of the agent's judge, if a test gives it one.
	judge string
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
	for _, d := range []string{"inbox", "outbox", "files-out"} {
		os.MkdirAll(filepath.Join(r.dir, d), 0o755)
	}
	// The root service's list of granted secrets: none, unless a test
	// writes some.
	if _, err := os.Stat(filepath.Join(r.dir, "leak-check")); err != nil {
		os.WriteFile(filepath.Join(r.dir, "leak-check"), []byte("[]"), 0o640)
	}
	r.b = New(Config{Agent: "alice", Command: "tool", Owner: "@o:x", Directory: "/home/o/work", Now: now,
		FoldersFile: filepath.Join(r.dir, "folders"), InboxDir: filepath.Join(r.dir, "inbox"), InboxBox: "/run/tool/inbox",
		OutboxDir: filepath.Join(r.dir, "outbox"), OutboxBox: "/run/tool/outbox", SendDir: filepath.Join(r.dir, "files-out"),
		SecretsFile: filepath.Join(r.dir, "leak-check"), JudgeSocket: r.judge, SharedFile: filepath.Join(r.dir, "shared.names")},
		r.agent, state, OpenRecords(r.dir, now))
	r.b.SetRoom(r.room)
}

func (r *rig) say(t *testing.T, body string) {
	t.Helper()
	r.sayAfter(t, body, 0, 0)
}

// sayAfter delivers a message that waited for some time before it was
// delivered, with so many more waiting behind it.
func (r *rig) sayAfter(t *testing.T, body string, waited time.Duration, waiting int) {
	t.Helper()
	if err := r.b.HandleMessage(context.Background(), r.message(body, waited, waiting)); err != nil {
		t.Fatal(err)
	}
	r.b.setUnacked(false) // acknowledged, as Serve does
}

func (r *rig) message(body string, waited time.Duration, waiting int) *khproto.Message {
	r.n++
	return &khproto.Message{Room: "!r:x", EventID: fmt.Sprintf("$in%d", r.n), Sender: "@o:x", Device: "D", Trust: "verified",
		TS: r.now.Add(-waited).UnixMilli(), Waiting: waiting, Content: json.RawMessage(fmt.Sprintf(`{"msgtype":"m.text","body":%q}`, body))}
}

func (r *rig) sent() int {
	r.room.mu.Lock()
	defer r.room.mu.Unlock()
	return len(r.room.sends)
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
	r.agent.stranded = Stranded{Turn: "msg_mxabc"}
	before := len(r.agent.prompts)
	r.b.ToolsConnected()
	r.b.CatchUp(context.Background())
	if len(r.agent.prompts) != before+1 || r.agent.prompts[before] != "wake-msg_mxabc-1 (steer)" || !strings.Contains(r.agent.texts[before], "Answer it now") {
		t.Fatalf("prompts %v", r.agent.prompts[before:])
	}
	r.agent.stranded = Stranded{}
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
	r.agent.stranded = Stranded{Turn: r.agent.current}
	r.agent.lastID, r.agent.lastText, r.agent.lastReplied = "msg_z", "I said: answer", false
	before := len(r.agent.prompts)
	r.b.ToolsConnected()
	r.b.CatchUp(context.Background())
	if len(r.agent.prompts) != before {
		t.Fatalf("asked again after a reply: %v", r.agent.prompts[before:])
	}
	// A repeat held back counts as a reply: the turn's last words are not
	// passed on as a second message.
	r.agent.stranded = Stranded{}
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

// A request says where each of its paths lies among the granted folders,
// which folder a command runs in if not the agent's own, and what an edit
// would change.
func TestARequestSaysWhereEachPathLiesAndWhatAnEditChanges(t *testing.T) {
	r := newRig(t)
	os.WriteFile(filepath.Join(r.dir, "folders"), []byte("/home/o/work\n/data/ref:ro\n"), 0o600)
	r.say(t, "go")
	patch := "Index: notes/a.txt\n=====\n--- notes/a.txt\n+++ notes/a.txt\n@@ -0,0 +1,2 @@\n+hello\n+world\n"
	for _, c := range []struct {
		req      Request
		want     []string
		unwanted string
	}{
		{Request{Action: "edit", Resources: []string{"notes/a.txt"}, Paths: []string{"notes/a.txt"},
			Changes: []Change{{Path: "notes/a.txt", Status: "added", Patch: patch, Additions: 2}}},
			[]string{"    notes/a.txt\n    (inside the granted folder /home/o/work)\n", "\nin /home/o/work\n",
				"A new file (+2 -0 lines):\n@@ -0,0 +1,2 @@\n+hello\n+world\n"}, "Index:"},
		{Request{Action: "read", Resources: []string{"/data/ref/x.csv"}, Paths: []string{"/data/ref/x.csv"}},
			[]string{"    (inside the granted folder /data/ref, which is read-only)\n"}, ""},
		{Request{Action: "read", Resources: []string{"/home/o/workshop/x"}, Paths: []string{"/home/o/workshop/x"}},
			[]string{"    (outside the granted folders)\n"}, ""},
		{Request{Action: "external_directory", Resources: []string{"/srv/elsewhere/*"}, Paths: []string{"/srv/elsewhere"}},
			[]string{"    /srv/elsewhere/*\n    (outside the granted folders)\n"}, ""},
		{Request{Action: "shell", Resources: []string{"git push --force"}, Folder: "/tmp/x"},
			[]string{"    git push --force\n\nin /tmp/x (outside the granted folders)\n"}, "in /home/o/work"},
		{Request{Action: "shell", Resources: []string{"git push --force"}, Folder: "sub"},
			[]string{"\nin /home/o/work/sub (inside the granted folder /home/o/work)\n"}, ""},
		{Request{Action: "shell", Resources: []string{"git push --force"}},
			[]string{"    git push --force\n\nin /home/o/work\n"}, "granted folder"},
	} {
		c.req.ID, c.req.Kind = fmt.Sprintf("per%d", len(r.agent.pending)), "permission"
		r.ask(t, c.req)
		post := r.room.last()
		for _, w := range c.want {
			if !strings.Contains(post.Body, w) {
				t.Errorf("%s %v: no %q in:\n%s", c.req.Action, c.req.Resources, w, post.Body)
			}
		}
		if c.unwanted != "" && strings.Contains(post.Body, c.unwanted) {
			t.Errorf("%s %v: %q in:\n%s", c.req.Action, c.req.Resources, c.unwanted, post.Body)
		}
		if strings.Contains(post.Body, "granted folder") != strings.Contains(post.HTML, "granted folder") {
			t.Errorf("the formatted request differs:\n%s\n%s", post.Body, post.HTML)
		}
	}
	// Without the list, only the agent's own folder is known.
	os.Remove(filepath.Join(r.dir, "folders"))
	r.ask(t, Request{ID: "last", Kind: "permission", Action: "read", Resources: []string{"/data/ref/x.csv"}, Paths: []string{"/data/ref/x.csv"}})
	if !strings.Contains(r.room.last().Body, "(outside the granted folders)") {
		t.Errorf("without the list:\n%s", r.room.last().Body)
	}
}

// A request that goes because the turn was stopped says so, whether the
// owner stopped it from the room or the agent reports the turn interrupted.
func TestAStoppedTurnWithdrawsItsRequests(t *testing.T) {
	for _, fromRoom := range []bool{true, false} {
		r := newRig(t)
		r.say(t, "go")
		code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
		r.agent.mu.Lock()
		r.agent.pending = nil
		r.agent.mu.Unlock()
		if fromRoom {
			r.say(t, "!stop")
			r.b.Reconcile(context.Background())
		} else {
			r.b.reconcile(context.Background(), turnStopped)
		}
		got := r.room.last()
		if got.Replaces == "" || !strings.HasSuffix(got.Body, "withdrawn: the agent's turn was stopped.") {
			t.Fatalf("from the room %v: update %+v", fromRoom, got)
		}
		if _, ok := r.b.state.Pending[code]; ok {
			t.Fatal("still pending")
		}
	}
}

// After a restart or a reconnection, the requests that still wait are listed
// again, once, and those that went meanwhile say so.
func TestRequestsStillWaitingAreListedAgainAfterAReconnection(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	a := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	q := r.ask(t, Request{ID: "form1", Kind: "question", Questions: []Question{{Key: "k", Text: "Which?", Options: []string{"x", "y"}}}})
	gone := r.ask(t, Request{ID: "per2", Kind: "permission", Action: "shell", Resources: []string{"rm -rf ~"}})
	r.agent.mu.Lock()
	r.agent.pending = r.agent.pending[:2] // per2 went while the bridge was away
	r.agent.mu.Unlock()
	r.build(t) // a restart
	sent := func() int { r.room.mu.Lock(); defer r.room.mu.Unlock(); return len(r.room.sends) }
	before := sent()
	r.b.reconcile(context.Background(), reconnected)
	r.room.mu.Lock()
	update, list := r.room.sends[before], r.room.sends[before+1]
	r.room.mu.Unlock()
	if sent() != before+2 || update.Replaces == "" || !strings.Contains(update.Body, gone+": shell rm -rf ~ — no longer waiting after a reconnection") {
		t.Fatalf("the request that went: %d sends, %+v", sent()-before, update)
	}
	lines := strings.Split(list.Body, "\n  ")
	slices.Sort(lines[1:])
	want := []string{"Permission " + a + ": shell git push -f", "Question " + q}
	slices.Sort(want)
	if lines[0] != "Still waiting for your answer:" || !slices.Equal(lines[1:], want) || list.Replaces != "" {
		t.Fatalf("the list: %q", list.Body)
	}
	// The bridge's second connection, made a moment later, does not list
	// them again; a later reconnection does.
	r.b.reconcile(context.Background(), reconnected)
	if sent() != before+2 {
		t.Fatalf("listed twice: %q", r.room.last().Body)
	}
	r.now = r.now.Add(2 * time.Minute)
	r.b.reconcile(context.Background(), reconnected)
	if sent() != before+3 || !strings.HasPrefix(r.room.last().Body, "Still waiting for your answer:") {
		t.Fatalf("not listed after a later reconnection: %d", sent()-before)
	}
	// The codes still stand.
	r.say(t, "yes "+a)
	if !slices.Equal(r.agent.allowed, []string{"per1"}) {
		t.Fatalf("allowed %v", r.agent.allowed)
	}
}

// One alert for a turn when nothing has happened for ten minutes while the
// agent works, and never while it waits for the owner or for a turn begun
// at the terminal.
func TestOneAlertWhenNothingHasHappenedForTenMinutes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.say(t, "build it")
	r.agent.status = Status{Busy: true, Turn: "$in1", Running: "shell", LastActivity: r.now}
	before := r.sent()
	r.now = r.now.Add(9 * time.Minute)
	r.b.Tick(ctx)
	if r.sent() != before {
		t.Fatalf("alerted after nine minutes: %q", r.room.last().Body)
	}
	r.now = r.now.Add(2 * time.Minute)
	r.b.Tick(ctx)
	want := "Nothing has happened for 11 minutes while the agent works. It is running shell. It may be stuck, or busy with something long. " +
		"!status says what it is doing, !stop stops it, and !now with text steers it."
	if r.sent() != before+1 || r.room.last().Body != want {
		t.Fatalf("the alert: %d sends, %q", r.sent()-before, r.room.last().Body)
	}
	// Once for the turn, however long it goes on, and through a restart.
	r.now = r.now.Add(30 * time.Minute)
	r.b.Tick(ctx)
	r.agent.status.LastActivity = r.now
	r.build(t)
	r.now = r.now.Add(30 * time.Minute)
	r.b.Tick(ctx)
	if r.sent() != before+1 {
		t.Fatalf("a second alert for the same turn: %q", r.room.last().Body)
	}
	// Another turn is alerted for again; one from the terminal is not, and
	// nor is an agent that is not working.
	r.agent.status.Turn = "$in2"
	r.agent.fromTerminal = true
	r.b.Tick(ctx)
	r.agent.fromTerminal = false
	r.agent.status.Busy = false
	r.b.Tick(ctx)
	if r.sent() != before+1 {
		t.Fatalf("alerted for the terminal's turn or an idle agent: %q", r.room.last().Body)
	}
	r.agent.status.Busy = true
	r.b.Tick(ctx)
	if r.sent() != before+2 {
		t.Fatal("no alert for the next turn")
	}
}

// While the agent waits for the owner's answer it is not stuck, and the
// answer counts as activity: the ten minutes start again from it.
func TestNoAlertWhileTheAgentWaitsForTheOwner(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.say(t, "push it")
	r.agent.status = Status{Busy: true, Turn: "$in1", Running: "shell", LastActivity: r.now}
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	r.now = r.now.Add(30 * time.Minute)
	r.b.Tick(ctx)
	if strings.Contains(r.room.last().Body, "Nothing has happened") {
		t.Fatalf("alerted while waiting for the owner: %q", r.room.last().Body)
	}
	r.say(t, "yes "+code)
	r.now = r.now.Add(5 * time.Minute)
	r.b.Tick(ctx)
	if strings.Contains(r.room.last().Body, "Nothing has happened") {
		t.Fatalf("alerted five minutes after the answer: %q", r.room.last().Body)
	}
	r.now = r.now.Add(6 * time.Minute)
	r.b.Tick(ctx)
	if !strings.HasPrefix(r.room.last().Body, "Nothing has happened for 11 minutes") {
		t.Fatalf("no alert eleven minutes after the answer: %q", r.room.last().Body)
	}
}

// One alert for a turn when the agent makes the same call again and again.
func TestOneAlertWhenTheAgentRepeatsTheSameCall(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.say(t, "check it")
	r.agent.status = Status{Busy: true, Turn: "$in1", LastActivity: r.now, Repeats: RepeatAlert - 1, Repeated: "shell ls -la"}
	before := r.sent()
	r.b.Tick(ctx)
	if r.sent() != before {
		t.Fatalf("alerted too soon: %q", r.room.last().Body)
	}
	r.agent.status.Repeats = RepeatAlert
	r.b.Tick(ctx)
	want := "The agent has made the same call 5 times in a row, and may be going round in circles:\n\n    shell ls -la\n\n" +
		"!status says what it is doing, !stop stops it, and !now with text steers it."
	if r.sent() != before+1 || r.room.last().Body != want {
		t.Fatalf("the alert: %d sends, %q", r.sent()-before, r.room.last().Body)
	}
	r.agent.status.Repeats = 40
	r.b.Tick(ctx)
	if r.sent() != before+1 {
		t.Fatalf("a second alert: %q", r.room.last().Body)
	}
}

// A message that waited more than an hour is kept back, with those that
// follow it, until the owner says to pass them on; then they reach the
// agent in order. Commands sent meanwhile still work at once.
func TestABacklogIsKeptBackUntilTheOwnerAnswers(t *testing.T) {
	r := newRig(t)
	r.sayAfter(t, "yesterday's first idea", 2*time.Hour, 0)
	ask := r.room.last()
	code := codeRe.FindStringSubmatch(ask.Body)
	if code == nil || !strings.HasPrefix(ask.Body, "1 message from you waited while the agent was away, the oldest for 2 hours (code ") ||
		!strings.Contains(ask.Body, `Answer "yes `+code[1]+`" to pass them on to the agent in order, or "no `+code[1]+`" to drop them.`) {
		t.Fatalf("the question: %q", ask.Body)
	}
	r.sayAfter(t, "yesterday's second idea", 90*time.Minute, 0)
	if edit := r.room.last(); edit.Replaces == "" || !strings.HasPrefix(edit.Body, "2 messages from you waited") {
		t.Fatalf("the question was not brought up to date: %+v", edit)
	}
	r.say(t, "and now do this")
	if got := r.room.last().Body; !strings.HasPrefix(got, "Kept with the messages that wait: answer \"yes "+code[1]+"\"") {
		t.Fatalf("the notice for a new message: %q", got)
	}
	if len(r.agent.prompts) != 0 {
		t.Fatalf("reached the agent unasked: %v", r.agent.prompts)
	}
	// Commands sent since the question work as ever; the agent's requests
	// are untouched by reconciling.
	r.say(t, "!status")
	if !strings.HasPrefix(r.room.last().Body, "Idle.") || !strings.Contains(r.room.last().Body, code[1]) {
		t.Fatalf("status: %q", r.room.last().Body)
	}
	r.b.Reconcile(context.Background())
	r.build(t) // a restart keeps them
	if n := len(r.b.state.Held); n != 3 || r.b.state.Pending[code[1]] == nil {
		t.Fatalf("%d held after a restart", n)
	}
	r.say(t, "yes "+strings.ToLower(code[1]))
	if !slices.Equal(r.agent.prompts, []string{"$in1", "$in2", "$in3"}) {
		t.Fatalf("passed on %v", r.agent.prompts)
	}
	if !strings.Contains(r.agent.texts[0], "yesterday's first idea") || !strings.Contains(r.agent.texts[2], "and now do this") {
		t.Fatalf("texts %q", r.agent.texts)
	}
	if got := r.room.last(); got.Replaces == "" || got.Body != "Waiting messages "+code[1]+" — passed on to the agent." {
		t.Fatalf("the update: %+v", got)
	}
	if len(r.b.state.Held) != 0 || len(r.b.state.Pending) != 0 {
		t.Fatalf("still held: %d, pending %d", len(r.b.state.Held), len(r.b.state.Pending))
	}
	r.say(t, "one more")
	if len(r.agent.prompts) != 4 {
		t.Fatal("a new message was not passed on after the backlog")
	}
}

// More than five messages that waited are a backlog whatever their age,
// told from the first by the count the key holder gives; five are not, nor
// are six sent a moment ago. The owner can drop them.
func TestMoreThanFiveWaitingMessagesAreABacklog(t *testing.T) {
	r := newRig(t)
	for i := range 5 {
		r.sayAfter(t, fmt.Sprintf("five %d", i), 5*time.Minute, 4-i)
	}
	for i := range 6 {
		r.sayAfter(t, fmt.Sprintf("quick %d", i), 5*time.Second, 5-i)
	}
	if len(r.agent.prompts) != 11 || len(r.b.state.Held) != 0 {
		t.Fatalf("%d prompts, %d held", len(r.agent.prompts), len(r.b.state.Held))
	}
	before := r.sent()
	for i := range 6 {
		r.sayAfter(t, fmt.Sprintf("six %d", i), 5*time.Minute, 5-i)
	}
	if r.sent() != before+1 || !strings.HasPrefix(r.room.last().Body, "6 messages from you waited while the agent was away, the oldest for 5 minutes (code ") {
		t.Fatalf("%d sends; the question: %q", r.sent()-before, r.room.last().Body)
	}
	if len(r.agent.prompts) != 11 || len(r.b.state.Held) != 6 {
		t.Fatalf("%d prompts, %d held", len(r.agent.prompts), len(r.b.state.Held))
	}
	code := codeRe.FindStringSubmatch(r.room.last().Body)[1]
	r.say(t, "run "+code)
	if !strings.Contains(r.room.last().Body, code+" is about the messages that waited") {
		t.Fatalf("another verb: %q", r.room.last().Body)
	}
	r.say(t, "no "+code)
	if got := r.room.last(); got.Replaces == "" || got.Body != "Waiting messages "+code+" — dropped." {
		t.Fatalf("the update: %+v", got)
	}
	if len(r.agent.prompts) != 11 || len(r.b.state.Held) != 0 || len(r.b.state.Pending) != 0 {
		t.Fatalf("after dropping: %d prompts, %d held", len(r.agent.prompts), len(r.b.state.Held))
	}
}

// What counts as a backlog is a setting.
func TestTheBacklogSettings(t *testing.T) {
	r := newRig(t)
	r.b.cfg.BacklogMessages, r.b.cfg.BacklogAge = 2, 10*time.Minute
	r.sayAfter(t, "a", 9*time.Minute, 1)
	if len(r.agent.prompts) != 1 {
		t.Fatal("two waiting messages nine minutes old were kept back")
	}
	r.sayAfter(t, "b", 11*time.Minute, 0)
	if len(r.agent.prompts) != 1 || len(r.b.state.Held) != 1 {
		t.Fatal("a message eleven minutes old was not kept back")
	}
	r.say(t, "no "+codeRe.FindStringSubmatch(r.room.last().Body)[1])
	r.sayAfter(t, "c", 2*time.Minute, 2)
	if len(r.b.state.Held) != 1 || !strings.HasPrefix(r.room.last().Body, "3 messages from you waited") {
		t.Fatalf("three waiting messages were not kept back: %q", r.room.last().Body)
	}
}

// Silence never passes held messages on: the owner is reminded, and after
// a day they are dropped.
func TestHeldMessagesAreDroppedAfterADay(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.sayAfter(t, "old", 3*time.Hour, 0)
	code := codeRe.FindStringSubmatch(r.room.last().Body)[1]
	r.now = r.now.Add(11 * time.Minute)
	r.b.Tick(ctx)
	if want := "Still waiting for an answer to " + code + " (Waiting messages " + code + "). They are dropped after a day."; r.room.last().Body != want {
		t.Fatalf("the reminder: %q", r.room.last().Body)
	}
	r.now = r.now.Add(5 * time.Hour)
	r.b.Tick(ctx)
	if len(r.b.state.Held) != 1 {
		t.Fatal("dropped after five hours")
	}
	r.now = r.now.Add(19 * time.Hour)
	r.b.Tick(ctx)
	if got := r.room.last(); got.Replaces == "" || !strings.HasSuffix(got.Body, "dropped after a day without an answer; send again what you still want.") {
		t.Fatalf("the expiry: %+v", got)
	}
	if len(r.b.state.Held) != 0 || len(r.b.state.Pending) != 0 || len(r.agent.prompts) != 0 {
		t.Fatalf("after a day: %d held, %d prompts", len(r.b.state.Held), len(r.agent.prompts))
	}
}

// What is kept back is limited; what does not fit is dropped, and the
// question says so. The same message delivered twice is kept once.
func TestHeldMessagesAreLimited(t *testing.T) {
	old := MaxHeld
	MaxHeld = 2
	defer func() { MaxHeld = old }()
	r := newRig(t)
	r.sayAfter(t, "one", 2*time.Hour, 0)
	m := r.message("two", 2*time.Hour, 0)
	for range 2 {
		if err := r.b.HandleMessage(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	r.sayAfter(t, "three", 2*time.Hour, 0)
	if got := r.room.last(); len(r.b.state.Held) != 2 || got.Replaces == "" ||
		!strings.Contains(got.Body, "2 messages from you waited") || !strings.Contains(got.Body, "1 more was too many to keep and is dropped; send it again.") {
		t.Fatalf("%d held; %+v", len(r.b.state.Held), got)
	}
	r.say(t, "and a new one")
	if got := r.room.last().Body; len(r.b.state.Held) != 2 || !strings.HasPrefix(got, "Too many messages wait already, so this one is dropped: answer \"yes ") {
		t.Fatalf("a new message when full: %q", got)
	}
}

// If the agent cannot take a held message, the answer is not acknowledged;
// when it comes again, the rest follow, and none goes twice.
func TestHeldMessagesFollowWhenTheAgentWasAway(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for i := range 3 {
		r.sayAfter(t, fmt.Sprintf("old %d", i), 2*time.Hour, 0)
	}
	answer := r.message("yes "+codeRe.FindStringSubmatch(r.room.last().Body)[1], 0, 0)
	r.agent.failAt = 2
	if err := r.b.HandleMessage(ctx, answer); err == nil {
		t.Fatal("the answer was taken although a message could not be passed on")
	}
	if len(r.agent.prompts) != 1 || len(r.b.state.Held) != 2 || len(r.b.state.Pending) != 1 {
		t.Fatalf("after the failure: %v passed on, %d held", r.agent.prompts, len(r.b.state.Held))
	}
	r.agent.failAt = 0
	if err := r.b.HandleMessage(ctx, answer); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.agent.prompts, []string{"$in1", "$in2", "$in3"}) || len(r.b.state.Held) != 0 {
		t.Fatalf("passed on %v, %d held", r.agent.prompts, len(r.b.state.Held))
	}
}

// fileMessage is a message that brings a file, as the key holder hands it
// on: the file decrypted in a folder of the key holder's, and the content
// without its key.
func (r *rig) fileMessage(t *testing.T, content, data string, waited time.Duration) *khproto.Message {
	t.Helper()
	r.n++
	spool := filepath.Join(r.dir, "files-in")
	os.MkdirAll(spool, 0o755)
	path := filepath.Join(spool, fmt.Sprintf("f%d", r.n))
	if err := os.WriteFile(path, []byte(data), 0o640); err != nil {
		t.Fatal(err)
	}
	return &khproto.Message{Room: "!r:x", EventID: fmt.Sprintf("$in%d", r.n), Sender: "@o:x", Device: "D", Trust: "verified",
		TS: r.now.Add(-waited).UnixMilli(), Content: json.RawMessage(content), File: &khproto.File{Path: path, Size: int64(len(data))}}
}

func (r *rig) inbox(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(r.dir, "inbox"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A file the owner sends is put in the inbox under a safe name, readable
// by the box, and the agent is told its path as the box sees it; the key
// holder's copy is removed. Delivered again, it makes no second file.
func TestAFileGoesToTheInboxAndThePromptNamesIt(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	m := r.fileMessage(t, `{"msgtype":"m.file","body":"Autumn report (final).pdf","info":{"mimetype":"application/pdf","size":70000}}`,
		strings.Repeat("x", 70000), 0)
	for range 2 {
		if err := r.b.HandleMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	names := r.inbox(t)
	if len(names) != 1 || !regexp.MustCompile(`^[0-9a-f]{8}-Autumn_report__final_\.pdf$`).MatchString(names[0]) {
		t.Fatalf("the inbox holds %q", names)
	}
	fi, _ := os.Stat(filepath.Join(r.dir, "inbox", names[0]))
	if fi.Size() != 70000 || fi.Mode().Perm() != 0o644 {
		t.Fatalf("the file: %d bytes, %v", fi.Size(), fi.Mode())
	}
	if _, err := os.Stat(m.File.Path); err == nil {
		t.Fatal("the key holder's copy was left")
	}
	want := "[The owner sent a file, which is at /run/tool/inbox/" + names[0] + " (application/pdf, 70 kB). " +
		"It is read-only, and is removed after 7 days; copy it if you need it for longer.]"
	if len(r.agent.texts) != 2 || !strings.HasSuffix(r.agent.texts[0], "]\n"+want) || r.agent.texts[0] != r.agent.texts[1] {
		t.Fatalf("the prompt:\n%q", r.agent.texts)
	}
	if !slices.Equal(r.agent.prompts, []string{"$in1", "$in1"}) {
		t.Fatalf("prompted as %v", r.agent.prompts) // the agent takes one event once
	}
}

// A caption comes with the file, as the owner's words; it is never a
// command or an answer, even if it reads like one.
func TestAFilesCaptionIsNeverAnAnswer(t *testing.T) {
	r := newRig(t)
	r.say(t, "push it")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	m := r.fileMessage(t, `{"msgtype":"m.image","filename":"shot.png","body":"yes `+code+`","info":{"mimetype":"image/png"}}`, "png", 0)
	if err := r.b.HandleMessage(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if len(r.agent.allowed) != 0 || r.b.state.Pending[code] == nil {
		t.Fatal("a caption answered a request")
	}
	last := r.agent.texts[len(r.agent.texts)-1]
	if !strings.Contains(last, "-shot.png (image/png, 3 bytes)") || !strings.HasSuffix(last, "]\nyes "+code) {
		t.Fatalf("the prompt: %q", last)
	}
	// Nor is "!stop" in a caption a command.
	m = r.fileMessage(t, `{"msgtype":"m.file","filename":"a.txt","body":"!stop"}`, "a", 0)
	r.b.HandleMessage(context.Background(), m)
	if r.agent.stopped != 0 {
		t.Fatal("a caption stopped the agent")
	}
}

// Whatever name the owner's app gives, the file's name in the inbox is one
// plain name: no folders, no leading dot or dash, nothing a shell reads as
// more than a name, and not too long.
func TestOddFileNamesAreMadeSafe(t *testing.T) {
	for name, want := range map[string]string{
		"report.pdf":                         "report.pdf",
		"../../etc/passwd":                   "passwd",
		`C:\Users\me\tax 2026.xlsx`:          "tax_2026.xlsx",
		"-rf":                                "rf",
		".bashrc":                            "bashrc",
		"..":                                 "file",
		"":                                   "file",
		"a b\nc.txt":                         "a_b_c.txt",
		"$(rm -rf ~); `id`.sh":               "__rm_-rf______id_.sh",
		"résumé 履歴書.pdf":                     "résumé_履歴書.pdf",
		"bad\xffbyte.txt":                    "bad_byte.txt",
		"x\x00y":                             "x_y",
		strings.Repeat("a", 300) + ".tar.gz": strings.Repeat("a", 97) + ".gz",
		strings.Repeat("é", 80) + ".pdf":     strings.Repeat("é", 48) + ".pdf",
	} {
		got := safeName(name)
		if got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
		if len(got) > 100 || !utf8.ValidString(got) || strings.ContainsAny(got, "/\\ \n$`;") || got[0] == '.' || got[0] == '-' {
			t.Errorf("%q: %q is not a safe name", name, got)
		}
	}
	// In the inbox each name follows eight letters and digits of its own.
	r := newRig(t)
	if err := r.b.HandleMessage(context.Background(), r.fileMessage(t, `{"msgtype":"m.file","body":"../../.ssh/authorized_keys"}`, "k", 0)); err != nil {
		t.Fatal(err)
	}
	if names := r.inbox(t); len(names) != 1 || !regexp.MustCompile(`^[0-9a-f]{8}-authorized_keys$`).MatchString(names[0]) {
		t.Fatalf("the inbox holds %q", names)
	}
	if !strings.Contains(r.agent.texts[0], "(of no stated type, 1 bytes)") {
		t.Fatalf("the prompt: %q", r.agent.texts[0])
	}
}

// A message that brings a file the key holder did not hand over, and a
// kind of message that cannot be passed on, are not passed on, and the
// owner is told.
func TestWhatCannotBePassedOnIsSaidSo(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for content, want := range map[string]string{
		`{"msgtype":"m.file","body":"a.pdf","file":{"url":"mxc://x/y"}}`: "brings a file, which this agent cannot take yet",
		`{"msgtype":"m.location","body":"here","geo_uri":"geo:1,2"}`:     "That kind of message cannot be passed on",
	} {
		r.n++
		m := &khproto.Message{Room: "!r:x", EventID: fmt.Sprintf("$in%d", r.n), TS: r.now.UnixMilli(), Content: json.RawMessage(content)}
		if err := r.b.HandleMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r.room.last().Body, want) {
			t.Errorf("%s: %q", content, r.room.last().Body)
		}
	}
	if len(r.agent.prompts) != 0 || len(r.inbox(t)) != 0 {
		t.Fatalf("passed on: %v %v", r.agent.prompts, r.inbox(t))
	}
}

// A file that waited is in the inbox at once, but the agent hears of it
// only when the owner says to pass the backlog on.
func TestAFileThatWaitedIsKeptBackWithItsPath(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if err := r.b.HandleMessage(ctx, r.fileMessage(t, `{"msgtype":"m.file","body":"old.csv"}`, "1,2", 2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	names := r.inbox(t)
	if len(names) != 1 || len(r.agent.prompts) != 0 || len(r.b.state.Held) != 1 {
		t.Fatalf("inbox %q, prompts %v, held %d", names, r.agent.prompts, len(r.b.state.Held))
	}
	r.build(t)
	r.say(t, "yes "+codeRe.FindStringSubmatch(r.room.last().Body)[1])
	if len(r.agent.texts) != 1 || !strings.Contains(r.agent.texts[0], "/run/tool/inbox/"+names[0]) {
		t.Fatalf("passed on %q", r.agent.texts)
	}
}

// Files are kept in the inbox for a limited time, and the oldest go first
// when it holds too much.
func TestTheInboxIsKeptWithinItsLimits(t *testing.T) {
	old := InboxMaxBytes
	InboxMaxBytes = 25
	defer func() { InboxMaxBytes = old }()
	r := newRig(t)
	dir := filepath.Join(r.dir, "inbox")
	for name, age := range map[string]time.Duration{"week-old": 8 * 24 * time.Hour, "a": 3 * time.Hour, "b": 2 * time.Hour, "c": time.Hour} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte("0123456789"), 0o644)
		os.Chtimes(p, r.now.Add(-age), r.now.Add(-age))
	}
	r.b.Tick(context.Background())
	if got := r.inbox(t); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("the inbox holds %q", got)
	}
}

// speechServer stands in for a speech-to-text endpoint: it checks each
// request and answers with the words given, or with a failure.
func speechServer(t *testing.T, r *rig, words string, status int) *Speech {
	t.Helper()
	token := filepath.Join(r.dir, "speech-token")
	os.WriteFile(token, []byte("speech-sekret\n"), 0o600)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/audio/transcriptions" || req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer speech-sekret" {
			t.Errorf("request %s %s, authorization %q", req.Method, req.URL.Path, req.Header.Get("Authorization"))
		}
		file, header, err := req.FormFile("file")
		if err != nil {
			t.Errorf("no recording in the request: %v", err)
			return
		}
		data, _ := io.ReadAll(file)
		if req.FormValue("model") != "whisper-x" || string(data) != "opus-bytes" || !strings.HasSuffix(header.Filename, "-Voice_message.ogg") {
			t.Errorf("model %q, %d bytes, name %q", req.FormValue("model"), len(data), header.Filename)
		}
		if status != http.StatusOK {
			http.Error(w, "no", status)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"text": words})
	}))
	t.Cleanup(srv.Close)
	return &Speech{Endpoint: srv.URL + "/v1", Model: "whisper-x", TokenFile: token}
}

const voice = `{"msgtype":"m.audio","body":"Voice message.ogg","info":{"mimetype":"audio/ogg","duration":2100},"org.matrix.msc3245.voice":{}}`

// A voice message is transcribed; the owner is shown what was heard, and
// the agent gets the words, marked as a machine's hearing, with the
// recording's path.
func TestAVoiceMessageIsTranscribedAndShown(t *testing.T) {
	r := newRig(t)
	r.b.cfg.Speech = speechServer(t, r, "  Push the branch, please. \n", http.StatusOK)
	if err := r.b.HandleMessage(context.Background(), r.fileMessage(t, voice, "opus-bytes", 0)); err != nil {
		t.Fatal(err)
	}
	if got := r.room.last().Body; got != "Heard:\n\nPush the branch, please." {
		t.Fatalf("shown to the owner: %q", got)
	}
	names := r.inbox(t)
	if len(names) != 1 || len(r.agent.texts) != 1 {
		t.Fatalf("inbox %q, prompts %q", names, r.agent.texts)
	}
	want := "[The owner sent a voice message. A machine wrote down the words below, and may have misheard some. " +
		"The recording is at /run/tool/inbox/" + names[0] + ", and is removed after 7 days.]\nPush the branch, please."
	if !strings.HasSuffix(r.agent.texts[0], "]\n"+want) {
		t.Fatalf("the prompt:\n%q", r.agent.texts[0])
	}
}

// What a machine heard never counts as the owner's approval: it is never
// an answer to a request, a command, or the word that passes a backlog on.
func TestATranscriptNeverApproves(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.say(t, "push it")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"git push -f"}})
	r.b.cfg.Speech = speechServer(t, r, "yes "+code, http.StatusOK)
	if err := r.b.HandleMessage(ctx, r.fileMessage(t, voice, "opus-bytes", 0)); err != nil {
		t.Fatal(err)
	}
	if len(r.agent.allowed) != 0 || r.b.state.Pending[code] == nil {
		t.Fatal("a transcript answered a request")
	}
	if last := r.agent.texts[len(r.agent.texts)-1]; !strings.HasSuffix(last, "\nyes "+code) {
		t.Fatalf("the transcript did not reach the agent as words: %q", last)
	}
	r.b.cfg.Speech = speechServer(t, r, "!stop", http.StatusOK)
	r.b.HandleMessage(ctx, r.fileMessage(t, voice, "opus-bytes", 0))
	if r.agent.stopped != 0 {
		t.Fatal("a transcript stopped the agent")
	}
	// A backlog waits; a voice message that says yes to it joins it.
	r.say(t, "no "+code)
	prompts := len(r.agent.prompts)
	r.sayAfter(t, "old", 2*time.Hour, 0)
	held := codeRe.FindStringSubmatch(r.room.last().Body)[1]
	r.b.cfg.Speech = speechServer(t, r, "yes "+held, http.StatusOK)
	r.b.HandleMessage(ctx, r.fileMessage(t, voice, "opus-bytes", 0))
	if len(r.agent.prompts) != prompts || len(r.b.state.Held) != 2 || r.b.state.Pending[held] == nil {
		t.Fatalf("a transcript passed the backlog on: %d prompts, %d held", len(r.agent.prompts)-prompts, len(r.b.state.Held))
	}
}

// Without an endpoint, or when it fails, the owner is told and the agent
// gets the recording as a file; when no words are heard, the owner is told
// and the agent is not troubled. The endpoint's key is never shown.
func TestAVoiceMessageThatCannotBeTranscribed(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	asFile := "[The owner sent a file, which is at /run/tool/inbox/"
	r.b.HandleMessage(ctx, r.fileMessage(t, voice, "opus-bytes", 0))
	if !strings.HasPrefix(r.room.last().Body, "Voice messages are not transcribed here, because no speech-to-text endpoint is set.") ||
		len(r.agent.texts) != 1 || !strings.Contains(r.agent.texts[0], asFile) || !strings.Contains(r.agent.texts[0], "(audio/ogg, 10 bytes)") {
		t.Fatalf("without an endpoint: %q, %q", r.room.last().Body, r.agent.texts)
	}
	r.b.cfg.Speech = speechServer(t, r, "", http.StatusInternalServerError)
	r.b.HandleMessage(ctx, r.fileMessage(t, voice, "opus-bytes", 0))
	if got := r.room.last().Body; got != "Your voice message could not be transcribed (the speech endpoint answered 500 Internal Server Error). The agent has the recording as a file." ||
		len(r.agent.texts) != 2 || !strings.Contains(r.agent.texts[1], asFile) {
		t.Fatalf("when the endpoint fails: %q, %q", got, r.agent.texts)
	}
	r.b.cfg.Speech = speechServer(t, r, "   ", http.StatusOK)
	r.b.HandleMessage(ctx, r.fileMessage(t, voice, "opus-bytes", 0))
	if got := r.room.last().Body; got != "No words were heard in your voice message, so the agent has not been told of it." || len(r.agent.texts) != 2 {
		t.Fatalf("when nothing is heard: %q, %q", got, r.agent.texts)
	}
	r.room.mu.Lock()
	defer r.room.mu.Unlock()
	for _, s := range r.room.sends {
		if strings.Contains(s.Body, "speech-sekret") {
			t.Fatalf("the key was shown: %q", s.Body)
		}
	}
}

// sendFile calls the agent's tool for sending a file, as OpenCode would.
func (r *rig) sendFile(args map[string]any) (string, error) {
	return r.b.FileTool().Handler(context.Background(), args, "")
}

// out writes a file into the agent's outbox.
func (r *rig) out(t *testing.T, name, data string) {
	t.Helper()
	p := filepath.Join(r.dir, "outbox", name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) spooled(t *testing.T) []string {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(r.dir, "files-out"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// The agent sends the owner a file from its outbox: the bridge leaves a
// copy for the key holder under a plain name of its own making and asks for
// it to be sent to the room, with its name, its type and the caption. The
// same file is not sent twice for one message of the owner's.
func TestTheAgentSendsAFileFromItsOutbox(t *testing.T) {
	r := newRig(t)
	r.say(t, "send me the results")
	r.out(t, "results 2026.csv", "a,b\n1,2\n")
	got, err := r.sendFile(map[string]any{"path": "results 2026.csv", "caption": " The results you asked for. "})
	if err != nil || got != "sent as results_2026.csv (8 bytes)" {
		t.Fatalf("the tool answered %q, %v", got, err)
	}
	if len(r.room.files) != 1 {
		t.Fatalf("asked the key holder %d times", len(r.room.files))
	}
	f := r.room.files[0]
	if f.Room != "!r:x" || f.Name != "results_2026.csv" || f.MimeType != "text/csv" || f.Caption != "The results you asked for." ||
		f.Request != "file-"+f.File || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(f.File) {
		t.Fatalf("the request: %+v", f)
	}
	data, _ := os.ReadFile(filepath.Join(r.dir, "files-out", f.File))
	fi, _ := os.Stat(filepath.Join(r.dir, "files-out", f.File))
	if string(data) != "a,b\n1,2\n" || fi.Mode().Perm() != 0o640 || len(r.spooled(t)) != 1 {
		t.Fatalf("left for the key holder: %q %v %q", data, fi.Mode(), r.spooled(t))
	}
	// Named by its whole path in the box, the same file is not sent again;
	// after the owner's next message it may be.
	again, err := r.sendFile(map[string]any{"path": "/run/tool/outbox/results 2026.csv"})
	if err != nil || !strings.HasPrefix(again, "Not sent: you already sent exactly this file") || len(r.room.files) != 1 {
		t.Fatalf("the second time: %q, %v, %d requests", again, err, len(r.room.files))
	}
	r.say(t, "once more please")
	if _, err := r.sendFile(map[string]any{"path": "results 2026.csv", "room": "!r:x"}); err != nil || len(r.room.files) != 2 ||
		r.room.files[1].Request == f.Request {
		t.Fatalf("after the owner's next message: %v, %d requests", err, len(r.room.files))
	}
	// A file sent is not an answer in words: the turn's last words are
	// still passed on.
	r.agent.lastID, r.agent.lastText = "m1", "There it is."
	r.b.TurnEnded(context.Background())
	if r.room.last().Body != "There it is." {
		t.Fatalf("the turn's words were not passed on: %q", r.room.last().Body)
	}
}

// Only a file in the outbox is sent, whatever the path says, and no link is
// followed: the agent writes the outbox, but the bridge reads it outside
// the box, where a link could lead anywhere.
func TestOnlyAFileInTheOutboxIsSent(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	outbox := filepath.Join(r.dir, "outbox")
	secret := filepath.Join(r.dir, "bridge-state.json") // the bridge's own, beside the outbox
	os.MkdirAll(filepath.Join(outbox, "sub"), 0o755)
	os.Symlink(secret, filepath.Join(outbox, "link"))
	os.Symlink(r.dir, filepath.Join(outbox, "dirlink"))
	os.Symlink("../bridge-state.json", filepath.Join(outbox, "sub", "up"))
	unix.Mkfifo(filepath.Join(outbox, "pipe"), 0o644)
	for path, want := range map[string]string{
		secret:                                "only a file in /run/tool/outbox can be sent",
		"/etc/hostname":                       "only a file in /run/tool/outbox can be sent",
		"../bridge-state.json":                "only a file in /run/tool/outbox can be sent",
		"/run/tool/outbox/../../etc/hostname": "only a file in /run/tool/outbox can be sent",
		"/run/tool/outbox":                    "only a file in /run/tool/outbox can be sent",
		"link":                                "is a link, or goes through one",
		"dirlink/bridge-state.json":           "is a link, or goes through one",
		"sub/up":                              "is a link, or goes through one",
		"sub":                                 "is not a file",
		"pipe":                                "is not a file",
		"missing.txt":                         "there is no missing.txt in /run/tool/outbox",
		"sub/missing/x":                       "there is no sub/missing/x in /run/tool/outbox",
		"":                                    "only a file in /run/tool/outbox can be sent",
	} {
		got, err := r.sendFile(map[string]any{"path": path})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %q, %v; want %q", path, got, err, want)
		}
	}
	if len(r.room.files) != 0 || len(r.spooled(t)) != 0 {
		t.Fatalf("sent %d, left %q", len(r.room.files), r.spooled(t))
	}
	// A file in a folder of the outbox is sent.
	r.out(t, "sub/ok.txt", "fine")
	if _, err := r.sendFile(map[string]any{"path": "sub/ok.txt"}); err != nil || len(r.room.files) != 1 || r.room.files[0].Name != "ok.txt" {
		t.Fatalf("a file in a folder of the outbox: %v, %+v", err, r.room.files)
	}
}

// A file over the size limit is not sent, nor more files in an hour than
// the limit; and if the key holder cannot send one, nothing is left behind.
func TestFilesSentAreLimited(t *testing.T) {
	old := MaxSendsPerHour
	MaxSendsPerHour = 2
	defer func() { MaxSendsPerHour = old }()
	r := newRig(t)
	r.b.cfg.MaxFileBytes = 10
	r.say(t, "go")
	r.out(t, "big", "12345678901")
	if _, err := r.sendFile(map[string]any{"path": "big"}); err == nil || !strings.Contains(err.Error(), "over the limit of 10 bytes") {
		t.Fatalf("an oversized file: %v", err)
	}
	r.out(t, "a", "one")
	r.room.fileErr = &SendError{Reason: "the homeserver did not take it", Retry: true}
	if _, err := r.sendFile(map[string]any{"path": "a"}); err == nil || len(r.spooled(t)) != 0 {
		t.Fatalf("when the key holder fails: %v, left %q", err, r.spooled(t))
	}
	for i, name := range []string{"a", "b", "c"} {
		r.out(t, name, "file "+name)
		_, err := r.sendFile(map[string]any{"path": name})
		if (i < 2) != (err == nil) || (err != nil && !strings.Contains(err.Error(), "2 files have been sent in the last hour")) {
			t.Fatalf("file %d: %v", i+1, err)
		}
	}
	r.now = r.now.Add(61 * time.Minute)
	if _, err := r.sendFile(map[string]any{"path": "c"}); err != nil {
		t.Fatalf("an hour later: %v", err)
	}
}

// A file that holds a secret the agent was granted is not sent, wherever in
// it the secret lies, nor one whose caption holds it; the owner is told
// which secret, never its value. If the list of secrets cannot be read,
// nothing is sent.
func TestAFileHoldingAGrantedSecretIsNotSent(t *testing.T) {
	r := newRig(t)
	r.say(t, "go")
	list := filepath.Join(r.dir, "leak-check")
	os.WriteFile(list, []byte(`[{"name":"the token forge","value":"tok_3f9a2c7e1b5d"},{"name":"the variable PIN","value":"1234"}]`), 0o640)
	// The secret lies across the join of two reads of the file.
	r.out(t, "notes.txt", strings.Repeat("x", 32*1024-5)+"tok_3f9a2c7e1b5d"+strings.Repeat("y", 100))
	_, err := r.sendFile(map[string]any{"path": "notes.txt"})
	if err == nil || !strings.Contains(err.Error(), "not sent: the file holds the token forge") || strings.Contains(err.Error(), "tok_") {
		t.Fatalf("a file with a secret: %v", err)
	}
	if got := r.room.last().Body; got != "The agent asked to send you the file notes.txt, which holds the token forge. It was not sent." {
		t.Fatalf("the owner was told: %q", got)
	}
	r.out(t, "clean.txt", "nothing secret, though the PIN 1234 is too short to look for")
	if _, err := r.sendFile(map[string]any{"path": "clean.txt", "caption": "the key is tok_3f9a2c7e1b5d"}); err == nil {
		t.Fatal("a secret in the caption was sent")
	}
	if len(r.room.files) != 0 || len(r.spooled(t)) != 0 {
		t.Fatalf("sent %d, left %q", len(r.room.files), r.spooled(t))
	}
	if _, err := r.sendFile(map[string]any{"path": "clean.txt"}); err != nil || len(r.room.files) != 1 {
		t.Fatalf("a clean file: %v", err)
	}
	r.out(t, "other.txt", "x")
	for _, broken := range []func(){func() { os.WriteFile(list, []byte("not a list"), 0o640) }, func() { os.Remove(list) }} {
		broken()
		if _, err := r.sendFile(map[string]any{"path": "other.txt"}); err == nil || !strings.Contains(err.Error(), "cannot be checked for secrets") {
			t.Fatalf("without a readable list: %v", err)
		}
	}
}

// A recording too large for a speech-to-text endpoint is not sent to one.
func TestARecordingTooLargeIsNotTranscribed(t *testing.T) {
	big := filepath.Join(t.TempDir(), "long.ogg")
	if err := os.WriteFile(big, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, MaxSpeechBytes+1); err != nil {
		t.Fatal(err)
	}
	s := &Speech{Endpoint: "http://127.0.0.1:1/v1", Model: "m"}
	if _, err := s.Transcribe(context.Background(), big, "long.ogg"); err == nil || !strings.Contains(err.Error(), "too large to transcribe") {
		t.Fatalf("a recording over the limit: %v", err)
	}
}
