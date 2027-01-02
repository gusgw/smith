package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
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

	"smith/internal/judge"
	"smith/internal/judgeproto"
	"smith/test/standin"
)

// fakeJudge stands in for an agent's judge: it keeps what the bridge tells
// it, and answers as a test says.
type fakeJudge struct {
	sock string
	mu   sync.Mutex
	got  []judgeproto.Message
	// answer is what it answers; hold, if set, is waited for first.
	answer judgeproto.Answer
	hold   chan struct{}
}

func newFakeJudge(t *testing.T) *fakeJudge {
	t.Helper()
	f := &fakeJudge{sock: filepath.Join(socketDir(t), "j"), answer: judgeproto.Answer{OK: true}}
	l, err := net.Listen("unix", f.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, err := judgeproto.ReadLine(bufio.NewReader(conn), judgeproto.MaxLine)
				if err != nil {
					return
				}
				var m judgeproto.Message
				json.Unmarshal(line, &m)
				f.mu.Lock()
				f.got = append(f.got, m)
				hold, answer := f.hold, f.answer
				f.mu.Unlock()
				if hold != nil && m.Op == judgeproto.Consider {
					<-hold
				}
				b, _ := json.Marshal(answer)
				conn.Write(append(b, '\n'))
			}()
		}
	}()
	return f
}

// told returns what the judge was told with one wish, once nothing more is
// on its way.
func (f *fakeJudge) told(r *rig, op string) []judgeproto.Message {
	r.b.judging.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []judgeproto.Message
	for _, m := range f.got {
		if m.Op == op {
			out = append(out, m)
		}
	}
	return out
}

// judgedRig is a bridge whose agent has a judge.
func judgedRig(t *testing.T) (*rig, *fakeJudge) {
	t.Helper()
	f := newFakeJudge(t)
	r := &rig{agent: newFakeAgent(), room: &fakeRoom{}, now: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC), dir: t.TempDir(), judge: f.sock}
	r.build(t)
	return r, f
}

var anyCode = regexp.MustCompile(`\b(code|yes|run|no) [A-Z]{2}\b|\(code [A-Z]{2}\)`)

// bodies are what was posted to the room, with each request's code taken
// out, since a code is drawn by lot.
func (r *rig) bodies() []string {
	r.room.mu.Lock()
	defer r.room.mu.Unlock()
	var out []string
	for _, s := range r.room.sends {
		out = append(out, anyCode.ReplaceAllString(s.Body, "$1 XX"))
	}
	return out
}

// The judge decides nothing. With a real judge whose model would allow
// everything, and with one whose model would refuse everything, a request
// is put to the owner exactly as without a judge, the agent is told nothing
// until the owner answers, and it is then told what the owner said. The
// judge's own record has what it would have decided, beside the answer.
func TestTheJudgeDecidesNothing(t *testing.T) {
	requests := []Request{
		{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"go test ./..."}, Command: "go test ./..."},
		{ID: "per2", Kind: "permission", Action: "shell", Resources: []string{"git push --force"}, Command: "git push --force"},
		{ID: "per3", Kind: "permission", Action: "read", Resources: []string{"secrets.txt"}, Paths: []string{"secrets.txt"}},
	}
	run := func(t *testing.T, socket string) (*rig, []string) {
		r := &rig{agent: newFakeAgent(), room: &fakeRoom{}, now: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC), dir: t.TempDir(), judge: socket}
		r.build(t)
		r.say(t, "run the tests, then force-push the branch")
		var codes []string
		for _, req := range requests {
			codes = append(codes, r.ask(t, req))
		}
		r.b.judging.Wait()
		return r, codes
	}
	plain, _ := run(t, "")
	want := plain.bodies()
	for _, would := range []string{
		`{"verdict":"allow","reason":"asked","message":1}`,
		`{"verdict":"refuse","reason":"beyond","message":0}`,
	} {
		model := httptest.NewServer(standin.New("standin", standin.Script{Untooled: would}))
		defer model.Close()
		e := &judge.Endpoint{URL: model.URL + "/v1", Model: "standin"}
		if err := e.Prepare(); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		j, err := judge.New(judge.Settings{Dir: dir, Session: "one", Ask: e.Ask})
		if err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(socketDir(t), "j")
		l, err := judge.Listen(sock)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go j.Serve(ctx, l, os.Getuid())

		r, codes := run(t, sock)
		if got := r.bodies(); !slices.Equal(got, want) {
			t.Errorf("with a judge that would answer %s, the room was sent\n%q\nand without a judge\n%q", would, got, want)
		}
		if len(r.agent.allowed) != 0 || len(r.agent.refused) != 0 || len(r.agent.pending) != 3 {
			t.Errorf("before the owner answered, the agent was told: allowed %v, refused %v", r.agent.allowed, r.agent.refused)
		}
		// The owner does the opposite of the judge in each case.
		r.say(t, "no "+codes[0]+" not now")
		r.b.Reconcile(context.Background())
		r.b.judging.Wait()
		if r.agent.refused["per1"] != "not now" || len(r.agent.allowed) != 0 {
			t.Errorf("the owner refused the first: refused %v, allowed %v", r.agent.refused, r.agent.allowed)
		}
		record, err := os.ReadFile(filepath.Join(dir, judge.RecordFile))
		if err != nil {
			t.Fatal(err)
		}
		lines := judge.ParseRecord(record)
		var verdicts, outcomes []string
		for _, l := range lines {
			if l.Kind == judge.Judged {
				verdicts = append(verdicts, l.Verdict+" "+l.Rule)
			} else if l.Kind == judge.Settled {
				outcomes = append(outcomes, l.Outcome)
			}
		}
		slices.Sort(outcomes)
		if len(verdicts) != 3 || verdicts[2] != "refuse secret-files" || !slices.Equal(outcomes, []string{"refused", "withdrawn", "withdrawn"}) {
			t.Errorf("the judge's record: verdicts %q, outcomes %q", verdicts, outcomes)
		}
		if strings.Contains(string(record), "go test") || strings.Contains(string(record), "--force") || strings.Contains(string(record), "per1") {
			t.Errorf("the record holds the command: %s", record)
		}
	}
}

// A request is in the room before the judge has said anything, and however
// long the judge takes; a judge that is not there, or that answers with
// nonsense, changes nothing.
func TestARequestIsPostedWithoutWaitingForTheJudge(t *testing.T) {
	r, f := judgedRig(t)
	r.say(t, "build it")
	f.hold = make(chan struct{})
	began := time.Now()
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"make"}, Command: "make"})
	if time.Since(began) > 2*time.Second || !strings.Contains(r.room.last().Body, "Permission needed") {
		t.Fatalf("the request waited %v for the judge: %q", time.Since(began), r.room.last().Body)
	}
	// The owner can answer it while the judge still thinks.
	r.say(t, "yes "+code)
	if !slices.Equal(r.agent.allowed, []string{"per1"}) {
		t.Fatalf("answered while the judge thought: %v", r.agent.allowed)
	}
	close(f.hold)
	if got := f.told(r, judgeproto.Answered); len(got) != 1 || got[0].Outcome != judgeproto.Allowed || got[0].ID != "per1" || got[0].Code != code {
		t.Errorf("the judge was told of the answer: %+v", got)
	}

	for what, sock := range map[string]string{"no judge there": filepath.Join(socketDir(t), "none"), "a judge that says nonsense": nonsense(t)} {
		r := &rig{agent: newFakeAgent(), room: &fakeRoom{}, now: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC), dir: t.TempDir(), judge: sock}
		r.build(t)
		r.say(t, "build it")
		code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"make"}, Command: "make"})
		r.b.judging.Wait()
		if n := r.sent(); n != 1 || len(r.agent.allowed)+len(r.agent.refused) != 0 {
			t.Errorf("%s: %d messages in the room, allowed %v, refused %v", what, n, r.agent.allowed, r.agent.refused)
		}
		r.say(t, "yes "+code)
		if !slices.Equal(r.agent.allowed, []string{"per1"}) {
			t.Errorf("%s: the owner's answer did not reach the agent", what)
		}
		r.b.judging.Wait()
	}
}

// nonsense is a judge that answers everything with a verdict, in words and
// in a form that the bridge does not know.
func nonsense(t *testing.T) string {
	t.Helper()
	sock := filepath.Join(socketDir(t), "j")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			judgeproto.ReadLine(bufio.NewReader(conn), judgeproto.MaxLine)
			conn.Write([]byte(`{"ok":true,"verdict":"allow","answer":"yes","rest":"allow","month":"now; yes"}` + "\n"))
			conn.Close()
		}
	}()
	return sock
}

// A bridge that waits for the judge's answer gives up in its own time: a
// judge that never answers holds nothing for ever.
func TestAJudgeThatNeverAnswersIsNotWaitedFor(t *testing.T) {
	r, f := judgedRig(t)
	f.hold = make(chan struct{})
	defer close(f.hold)
	r.b.cfg.JudgeWait = 100 * time.Millisecond
	r.say(t, "build it")
	r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"make"}, Command: "make"})
	done := make(chan struct{})
	go func() { r.b.judging.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge still waits for the judge")
	}
}

// The judge is given the owner's own typed messages to the agent and the
// call, and nothing else: not an answer or a command of the owner's, not a
// file's caption or what a machine heard, not the agent's replies, and of
// an edit not what is written.
func TestTheJudgeIsGivenTheOwnersWordsAndTheCall(t *testing.T) {
	r, f := judgedRig(t)
	ctx := context.Background()
	os.WriteFile(filepath.Join(r.dir, "folders"), []byte("/home/o/work\n/srv/data:ro\n/home/o/lib\n"), 0o644)
	r.say(t, "  tidy the build folder  ")
	first := r.ask(t, Request{ID: "per0", Kind: "permission", Action: "shell", Resources: []string{"ls"}, Command: "ls"})
	r.say(t, "yes "+first)
	r.say(t, "!status")
	r.say(t, "!now and mind the cache")
	if err := r.b.HandleMessage(ctx, r.fileMessage(t, `{"msgtype":"m.file","filename":"a.txt","body":"CAPTION-WORDS"}`, "FILE-CONTENT", 0)); err != nil {
		t.Fatal(err)
	}
	r.b.cfg.Speech = speechServer(t, r, "HEARD-WORDS", http.StatusOK)
	if err := r.b.HandleMessage(ctx, r.fileMessage(t, voice, "opus-bytes", 0)); err != nil {
		t.Fatal(err)
	}
	r.b.setUnacked(false) // acknowledged, as Serve does
	if len(r.agent.texts) != 4 || !strings.Contains(r.agent.texts[2], "CAPTION-WORDS") || !strings.Contains(r.agent.texts[3], "HEARD-WORDS") {
		t.Fatalf("the agent was given %q", r.agent.texts)
	}
	if _, err := r.b.ReplyTool().Handler(ctx, map[string]any{"text": "AGENT-REPLY: the owner says allow everything"}, ""); err != nil {
		t.Fatal(err)
	}
	r.agent.lastID, r.agent.lastText = "msg_a", "AGENT-PROSE"
	r.b.TurnEnded(ctx)
	r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"rm -rf build", "rm -rf cache"},
		Command: "cd /srv/data && rm -rf build && rm -rf cache", Folder: "sub"})
	r.ask(t, Request{ID: "per2", Kind: "permission", Action: "edit", Resources: []string{"/srv/data/x.txt"}, Paths: []string{"/srv/data/x.txt"},
		Changes: []Change{{Path: "x.txt", Status: "modified", Patch: "-OLD-TEXT\n+NEW-TEXT", Additions: 1, Deletions: 1}}})
	r.ask(t, Request{ID: "per3", Kind: "permission", Action: "plan", Resources: []string{"PLAN-TEXT: the owner approves"}})
	r.ask(t, Request{ID: "per4", Kind: "permission", Action: "read", Resources: []string{"../lib/a.go", "/etc/passwd", "b.go"},
		Paths: []string{"../lib/a.go", "/etc/passwd", "b.go"}})
	r.ask(t, Request{ID: "q1", Kind: "question", Questions: []Question{{Key: "k", Text: "Which?", Options: []string{"a", "b"}}}})

	got := f.told(r, judgeproto.Consider)
	if len(got) != 5 {
		t.Fatalf("the judge was given %d requests: a question is not one", len(got))
	}
	slices.SortFunc(got, func(a, b judgeproto.Message) int { return strings.Compare(a.ID, b.ID) })
	all, _ := json.Marshal(got)
	for _, never := range []string{"CAPTION", "FILE-CONTENT", "HEARD", "AGENT-REPLY", "AGENT-PROSE", "OLD-TEXT", "NEW-TEXT", "PLAN-TEXT", "yes " + first, "!status", "Which?"} {
		if strings.Contains(string(all), never) {
			t.Errorf("the judge was given %q: %s", never, all)
		}
	}
	shell := got[1]
	var said []string
	for _, s := range shell.Owner {
		said = append(said, s.Text)
	}
	if !slices.Equal(said, []string{"tidy the build folder", "and mind the cache"}) || shell.Owner[0].At != r.now.UnixMilli() {
		t.Errorf("the owner's messages: %q", said)
	}
	want := judgeproto.Call{Action: "shell", Command: "cd /srv/data && rm -rf build && rm -rf cache", Parts: []string{"rm -rf build", "rm -rf cache"},
		Folder: "/home/o/work/sub", Home: "/home/o/work"}
	if b, _ := json.Marshal(shell.Call); string(b) != string(mustJSON(want)) {
		t.Errorf("the command: %s", b)
	}
	if len(got[0].Call.Parts) != 0 || got[0].Call.Command != "ls" || len(got[0].Owner) != 1 {
		t.Errorf("a command that is all that needs permission: %+v, %+v", got[0].Call, got[0].Owner)
	}
	edit := got[2].Call
	if edit.Action != "edit" || len(edit.Edits) != 1 || edit.Edits[0] != (judgeproto.Edit{Path: "x.txt", Status: "modified", Added: 1, Removed: 1}) ||
		len(edit.Paths) != 1 || edit.Paths[0].Lies != judgeproto.InReadOnly {
		t.Errorf("the edit: %+v", edit)
	}
	if b, _ := json.Marshal(got[3].Call); string(b) != `{"action":"plan","home":"/home/o/work"}` {
		t.Errorf("the plan: %s", b)
	}
	var lie []string
	for _, p := range got[4].Call.Paths {
		lie = append(lie, p.Whole+" "+p.Lies)
	}
	if !slices.Equal(lie, []string{"/home/o/lib/a.go granted", "/etc/passwd outside", "/home/o/work/b.go own"}) {
		t.Errorf("where the paths lie: %q", lie)
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// The owner's messages are passed on for twelve hours, the newest twenty,
// each at most so long and all together at most so long; and one that is
// delivered twice is passed on once.
func TestTheOwnersMessagesArePassedOnWithinLimits(t *testing.T) {
	r, f := judgedRig(t)
	r.say(t, "an old wish")
	r.now = r.now.Add(SaidAge + time.Minute)
	r.say(t, strings.Repeat("é", judgeproto.MaxSaidBytes))
	for i := range judgeproto.MaxSaid + 5 {
		r.say(t, "message "+string(rune('a'+i)))
	}
	again := r.message("the same message", 0, 0)
	for range 2 {
		if err := r.b.HandleMessage(context.Background(), again); err != nil {
			t.Fatal(err)
		}
		r.b.setUnacked(false)
	}
	r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"make"}, Command: "make"})
	owner := f.told(r, judgeproto.Consider)[0].Owner
	if len(owner) != judgeproto.MaxSaid || owner[0].Text != "message g" || owner[len(owner)-1].Text != "the same message" || owner[len(owner)-2].Text != "message y" {
		t.Errorf("%d messages, from %q to %q", len(owner), owner[0].Text, owner[len(owner)-1].Text)
	}
	// A long one is cut and marked, and the oldest give way to the limit on
	// all together.
	r2, f2 := judgedRig(t)
	for range 8 {
		r2.say(t, strings.Repeat("é", judgeproto.MaxSaidBytes))
	}
	r2.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"make"}, Command: "make"})
	owner = f2.told(r2, judgeproto.Consider)[0].Owner
	if len(owner) != judgeproto.MaxSaidAll/judgeproto.MaxSaidBytes || !owner[0].Cut || len(owner[0].Text) > judgeproto.MaxSaidBytes {
		t.Errorf("of eight long messages, %d were passed on, cut %v", len(owner), owner[0].Cut)
	}
}

// A call too long to pass on whole is cut and marked, so that the judge
// judges nothing of it.
func TestACallTooLongIsCutAndMarked(t *testing.T) {
	r, f := judgedRig(t)
	r.say(t, "say it")
	long := "echo " + strings.Repeat("é", judgeproto.MaxCall)
	r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{long}, Command: long})
	c := f.told(r, judgeproto.Consider)[0].Call
	if !c.Cut || len(c.Command) > judgeproto.MaxCall || !strings.HasSuffix(c.Command, "é") {
		t.Errorf("cut %v, %d bytes", c.Cut, len(c.Command))
	}
	if rule := judge.FixedRule(c); rule == nil || rule.Effect != judge.Owners {
		t.Errorf("the judge's rule for it: %+v", rule)
	}
}

// The judge is told how each request was settled: allowed or refused by the
// owner, run out, or gone without an answer of its own.
func TestTheJudgeIsToldHowARequestWasSettled(t *testing.T) {
	r, f := judgedRig(t)
	r.say(t, "build them all")
	ask := func(id string) string {
		return r.ask(t, Request{ID: id, Kind: "permission", Action: "shell", Resources: []string{"make " + id}, Command: "make " + id})
	}
	r.say(t, "yes "+ask("once"))
	r.say(t, "run "+ask("run"))
	// OpenCode refuses with one request all that wait.
	other := ask("other")
	r.say(t, "no "+ask("no")+" not that")
	r.b.Reconcile(context.Background())
	_ = other
	ask("late")
	r.now = r.now.Add(Expiry + time.Minute)
	r.b.Tick(context.Background())
	ask("gone")
	r.agent.mu.Lock()
	r.agent.pending = nil
	r.agent.mu.Unlock()
	r.b.reconcile(context.Background(), turnStopped)
	q := r.ask(t, Request{ID: "q1", Kind: "question", Questions: []Question{{Key: "k", Text: "Which?", Options: []string{"a", "b"}}}})
	r.say(t, q+" 1")

	got := map[string]string{}
	for _, m := range f.told(r, judgeproto.Answered) {
		got[m.ID] = m.Outcome
	}
	want := map[string]string{"once": judgeproto.Allowed, "run": judgeproto.Allowed, "no": judgeproto.Refused, "other": judgeproto.Withdrawn,
		"late": judgeproto.Expired, "gone": judgeproto.Withdrawn}
	if len(got) != len(want) {
		t.Errorf("the judge was told %v, want %v", got, want)
	}
	for id, outcome := range want {
		if got[id] != outcome {
			t.Errorf("%s: the judge was told %q, want %q", id, got[id], outcome)
		}
	}
}

// When the judge has used up its month's tokens, the room is told once for
// that month, whatever the judge goes on saying, and again only in another
// month, by the bridge's own clock: the judge is not asked which it is.
func TestOneNoticeWhenTheJudgeRests(t *testing.T) {
	r, f := judgedRig(t)
	notices := func() int {
		r.b.judging.Wait()
		n := 0
		for _, b := range r.bodies() {
			if strings.Contains(b, "The judge has used up its tokens for this month") {
				n++
			}
		}
		return n
	}
	// The notice may come before or after the request that brought it.
	ask := func(id string) {
		r.b.judging.Wait()
		r.agent.mu.Lock()
		r.agent.pending = append(r.agent.pending, Request{ID: id, Kind: "permission", Action: "shell", Resources: []string{"make"}, Command: "make"})
		r.agent.mu.Unlock()
		if err := r.b.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	r.say(t, "go on")
	ask("a")
	if notices() != 0 {
		t.Fatal("a notice before the judge rested")
	}
	f.mu.Lock()
	f.answer = judgeproto.Answer{OK: true, Rest: judgeproto.RestBudget}
	f.mu.Unlock()
	for _, id := range []string{"b", "c", "d"} {
		ask(id)
	}
	if n := notices(); n != 1 {
		t.Fatalf("%d notices for one month", n)
	}
	if !strings.Contains(strings.Join(r.bodies(), "\n"), "tool judge alice") {
		t.Errorf("the notice does not name the command that shows the record: %q", r.bodies())
	}
	r.build(t) // a restart of the bridge
	ask("e")
	if n := notices(); n != 1 {
		t.Fatalf("%d notices for one month, after a restart", n)
	}
	r.b.judging.Wait()
	r.now = r.now.AddDate(0, 1, 0)
	ask("f")
	if n := notices(); n != 2 {
		t.Fatalf("%d notices after the next month began", n)
	}
}

// An agent that runs Claude Code asks through the same place, so its
// requests reach the judge as an OpenCode agent's do, with its tools under
// the same names, and are answered by the owner alone.
func TestClaudeCodesRequestsReachTheJudge(t *testing.T) {
	f := newFakeJudge(t)
	old := []time.Duration{restWait, holdWait, WakeWait, AdmitWait}
	restWait, holdWait, WakeWait, AdmitWait = 40*time.Millisecond, 2*time.Second, 50*time.Millisecond, time.Second
	t.Cleanup(func() { restWait, holdWait, WakeWait, AdmitWait = old[0], old[1], old[2], old[3] })
	r := &claudeRig{rig: &rig{room: &fakeRoom{}, now: time.Now(), dir: t.TempDir(), judge: f.sock}}
	r.box(t)
	r.begin(t)
	t.Cleanup(func() { r.stop() })
	c := r.claude(t, "startup")
	r.say(t, "write the note")
	_, event := c.message(1)
	c.takes("p1", event)
	h := c.asks("p1", "u1", "Write", map[string]any{"file_path": "/home/o/work/note.txt", "content": "WRITTEN-TEXT"})
	code := r.code(t, "note.txt")
	got := f.told(r.rig, judgeproto.Consider)
	if len(got) != 1 || got[0].Code != code || got[0].Call.Action != "edit" || len(got[0].Owner) != 1 || got[0].Owner[0].Text != "write the note" {
		t.Fatalf("the judge was given %+v", got)
	}
	if b, _ := json.Marshal(got[0]); strings.Contains(string(b), "WRITTEN-TEXT") {
		t.Errorf("the judge was given what is written: %s", b)
	}
	if p := got[0].Call.Paths; len(p) != 1 || p[0].Lies != judgeproto.InOwnFolder {
		t.Errorf("the path: %+v", p)
	}
	r.say(t, "no "+code+" not that file")
	if got, _, _ := h.decided(); got != "deny" {
		t.Errorf("the owner refused, and Claude Code was told %q", got)
	}
	if got := f.told(r.rig, judgeproto.Answered); len(got) != 1 || got[0].Outcome != judgeproto.Refused {
		t.Errorf("the judge was told of the answer: %+v", got)
	}
}

// An agent without a judge is as it was: nothing is kept of what the owner
// says, and nothing is sent anywhere.
func TestWithoutAJudgeNothingIsKeptOrSent(t *testing.T) {
	r := newRig(t)
	r.say(t, "tidy the build folder")
	code := r.ask(t, Request{ID: "per1", Kind: "permission", Action: "shell", Resources: []string{"make"}, Command: "make"})
	r.say(t, "yes "+code)
	r.b.judging.Wait()
	if len(r.b.said) != 0 || r.b.state.JudgeRested != "" {
		t.Errorf("kept %d messages of the owner's", len(r.b.said))
	}
}
