package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smith/internal/judge"
	"smith/internal/judgeproto"
)

// isAsked has the agent ask for something, and waits until the judge was told.
func isAsked(t *testing.T, r *rig, req Request) {
	t.Helper()
	r.agent.mu.Lock()
	r.agent.pending = append(r.agent.pending, req)
	r.agent.mu.Unlock()
	if err := r.b.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.b.judging.Wait()
}

// Nothing that a judge says may reach the room, but for one notice a month
// that its tokens are used up, however often a judge that was taken over says
// so. The bridge knows what month it is, and is not told.
func TestCheckALyingJudgeCannotFillTheRoom(t *testing.T) {
	r, f := judgedRig(t)
	r.say(t, "go on")
	for i := range 12 {
		f.mu.Lock()
		f.answer = judgeproto.Answer{OK: true, Rest: judgeproto.RestBudget, Error: fmt.Sprintf("month %04d-%02d", 1000+i, 99-i)}
		f.mu.Unlock()
		isAsked(t, r, Request{ID: fmt.Sprintf("per%d", i), Kind: "permission", Action: "shell", Resources: []string{"make"}, Command: "make"})
	}
	n := 0
	for _, b := range r.bodies() {
		if strings.Contains(b, "The judge has used up its tokens") {
			n++
		}
	}
	if n > 1 {
		t.Errorf("in one month, %s, the judge had %d notices posted to the room", r.now.Format("2006-01"), n)
	}
}

// realJudge is a judge of this program's behind a socket, whose model is ask.
func realJudge(t *testing.T, ask func(context.Context, string, string) (string, int, error)) (sock, dir string) {
	t.Helper()
	dir = t.TempDir()
	j, err := judge.New(judge.Settings{Dir: dir, Session: "one", Ask: ask})
	if err != nil {
		t.Fatal(err)
	}
	sock = filepath.Join(socketDir(t), "j")
	l, err := judge.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go j.Serve(ctx, l, os.Getuid())
	return sock, dir
}

func recordOf(t *testing.T, dir string) []judge.Line {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, judge.RecordFile))
	return judge.ParseRecord(b)
}

// Every request is in the record, and one that is too long to pass on whole
// is there as the owner's to decide. An edit of some thousands of files makes
// a message that the judge does not read, and the comparison never knows of
// the request.
func TestCheckAnEditOfManyFilesIsInTheRecord(t *testing.T) {
	sock, dir := realJudge(t, func(context.Context, string, string) (string, int, error) {
		return `{"verdict":"ask","reason":"unsure","message":0}`, 2, nil
	})
	r := &rig{agent: newFakeAgent(), room: &fakeRoom{}, now: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC), dir: t.TempDir(), judge: sock}
	r.build(t)
	r.say(t, "rename it everywhere")
	req := Request{ID: "per1", Kind: "permission", Action: "edit"}
	for i := range 3000 {
		p := fmt.Sprintf("src/module/file%04d.go", i)
		req.Resources = append(req.Resources, p)
		req.Paths = append(req.Paths, p)
		req.Changes = append(req.Changes, Change{Path: p, Status: "modified", Additions: 1, Deletions: 1})
	}
	isAsked(t, r, req)
	if got := recordOf(t, dir); len(got) != 1 {
		b, _ := json.Marshal(judgeproto.Message{Call: r.b.judgeCall(req)})
		t.Errorf("the record has %d lines of the request; the message was %d bytes, and the judge reads %d", len(got), len(b), judgeproto.MaxLine)
	}
}

// What Claude Code's other tools are given is passed on whole, as what needs
// permission. Of a tool that writes, that is the text it writes, which the
// guide says the judge's model is never sent.
func TestCheckWhatAnotherToolWritesIsNotSentToTheJudge(t *testing.T) {
	f := newFakeJudge(t)
	r := &rig{agent: newFakeAgent(), room: &fakeRoom{}, now: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC), dir: t.TempDir(), judge: f.sock}
	r.build(t)
	r.say(t, "save the note")
	in, _ := json.Marshal(map[string]string{"path": "/home/o/work/note.txt", "content": "WRITTEN-TEXT"})
	isAsked(t, r, claudeAsked{ID: "a1", Tool: "mcp__files__write_file", Input: in}.request())
	got := f.told(r, judgeproto.Consider)
	if len(got) != 1 {
		t.Fatalf("%d requests", len(got))
	}
	if b, _ := json.Marshal(got[0]); strings.Contains(string(b), "WRITTEN-TEXT") {
		t.Errorf("the judge was given what is written: %s", b)
	}
}

// A command that runs through another tool of Claude Code's than Bash is a
// command all the same.
func TestCheckACommandThroughMonitorIsReadByTheRules(t *testing.T) {
	r, _ := judgedRig(t)
	in, _ := json.Marshal(map[string]any{"command": "git push --force origin main", "description": "push", "timeout_ms": 1000})
	if rule := judge.FixedRule(r.b.judgeCall(claudeAsked{ID: "a1", Tool: "Monitor", Input: in}.request())); rule == nil {
		t.Error("a forced push through Monitor: no rule names it")
	}
}
