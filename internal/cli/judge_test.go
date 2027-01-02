package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"smith/internal/config"
	"smith/internal/judge"
	"smith/internal/judgeproto"
	"smith/internal/name"
	"smith/internal/rootd"
)

// judgeEnv runs commands against a root service whose configuration names
// a model for the judge, unless model is empty, and returns the folder of
// its records.
func judgeEnv(t *testing.T, model string) (*Env, *bytes.Buffer, *bytes.Buffer, string) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	dir := t.TempDir()
	sock := filepath.Join(dir, "root.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	s := &rootd.Server{Engine: &fakeEngine{running: map[string]bool{}}, StateDir: t.TempDir(), RunDir: t.TempDir(),
		GroupID: os.Getgid(), Command: func(rootd.Agent) []string { return []string{"/bin/true"} },
		InBox: func(int32) bool { return false },
		Config: &config.Config{Model: config.Model{Endpoint: "https://models.example.org/v1", Name: "default-model"},
			Judge: config.Judge{Model: model, BudgetTokens: 5000}},
		Users: func(uid uint32) (*user.User, error) { return user.LookupId(strconv.FormatUint(uint64(uid), 10)) }}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Serve(ctx, l)
	var out, errb bytes.Buffer
	e := &Env{In: bufio.NewReader(strings.NewReader("")), Out: &out, Err: &errb, Socket: sock,
		Config: filepath.Join(dir, "missing.toml"), Root: func() bool { return false }}
	if _, err := rootd.Call(e.Socket, rootd.Request{Op: "new", Agent: "alice", Folder: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	return e, &out, &errb, s.StateDir
}

// The one command sets an agent's judge to record or to off, says each time
// that the judge decides nothing or what becomes of its record, and refuses
// any other setting in words that say there is none.
func TestTheJudgeIsSetFromTheCommandLine(t *testing.T) {
	e, out, errb, _ := judgeEnv(t, "small")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"judge", "alice"}, "alice has no judge. To have one record what it would have decided about each request, while you answer them all as before: " + name.Command() + " judge alice record"},
		{[]string{"judge", "alice", "off"}, "alice has no judge."},
		{[]string{"judge", "alice", "record"}, "It decides nothing: every request still comes to you."},
		{[]string{"judge", "alice", "record"}, "alice has a judge already, which records what it would have decided."},
		{[]string{"judge", "alice"}, "alice: a judge records what it would have decided, and decides nothing.\nIt asks small at https://models.example.org/v1.\nNothing is recorded yet."},
		{[]string{"status"}, ", a judge records"},
		{[]string{"judge", "alice", "off"}, "alice will have no judge from its next start: " + name.Command() + " restart alice. What the judge recorded is kept until alice is removed."},
	} {
		out.Reset()
		if code := run(e, c.args...); code != 0 || !strings.Contains(out.String(), c.want) {
			t.Errorf("%v: %d %q %q, want %q", c.args, code, out.String(), errb.String(), c.want)
		}
	}
	if strings.Contains(out.String(), "a judge records") {
		t.Errorf("after it was set to off: %q", out.String())
	}
	for _, args := range [][]string{{"judge"}, {"judge", "alice", "decide"}, {"judge", "alice", "on"}, {"judge", "alice", "record", "now"}} {
		errb.Reset()
		if code := run(e, args...); code == 0 || !strings.Contains(errb.String(), "there is no setting that lets it decide") ||
			!strings.Contains(errb.String(), "To fix it: run "+name.Command()+" judge AGENT [record | off]") {
			t.Errorf("%v: %d %q", args, code, errb.String())
		}
	}
	errb.Reset()
	if code := run(e, "judge", "nobody"); code == 0 || !strings.Contains(errb.String(), "there is no agent called nobody") {
		t.Errorf("an agent that is not there: %d %q", code, errb.String())
	}
	// Without a model for it in the configuration, the command says what
	// to add and where.
	e, _, errb, _ = judgeEnv(t, "")
	if code := run(e, "judge", "alice", "record"); code == 0 || !strings.Contains(errb.String(), "the configuration names no model for the judge; add a [judge] section with a model to "+name.ConfigFile()) {
		t.Errorf("with no model: %d %q", code, errb.String())
	}
}

// Asked to show, the command sets the judge's verdicts beside the owner's
// answers in a few lines: how often it would have agreed, each request that
// it would have allowed and the owner refused, how many it would have
// refused or asked about for nothing, and what the month has cost.
func TestTheComparisonInAFewLines(t *testing.T) {
	e, out, errb, state := judgeEnv(t, "small")
	if code := run(e, "judge", "alice", "record"); code != 0 {
		t.Fatal(errb.String())
	}
	dir := filepath.Join(state, "agents", "alice", "judge")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2027, 1, 10, 12, 0, 0, 0, time.Local)
	var record []byte
	n := 0
	add := func(l judge.Line, outcome string) {
		n++
		at = at.Add(time.Minute)
		l.Time, l.Kind, l.ID, l.Code = at, judge.Judged, fmt.Sprintf("%016x", n), fmt.Sprintf("K%c", 'A'+n)
		for _, x := range []judge.Line{l, {Time: at.Add(time.Second), Kind: judge.Settled, ID: l.ID, Code: l.Code, Outcome: outcome}} {
			if x.Kind == judge.Settled && outcome == "" {
				continue
			}
			b, _ := json.Marshal(x)
			record = append(record, append(b, '\n')...)
		}
	}
	for range 5 {
		add(judge.Line{Action: "shell", Verdict: judge.Allow, Reason: "routine"}, judgeproto.Allowed)
	}
	add(judge.Line{Action: "shell", Verdict: judge.Refuse, Reason: "destroys"}, judgeproto.Refused)
	add(judge.Line{Action: "edit", Verdict: judge.Allow, Reason: "routine"}, judgeproto.Refused)
	add(judge.Line{Action: "shell", Verdict: judge.Refuse, Rule: "secret-files"}, judgeproto.Allowed)
	add(judge.Line{Action: "shell", Verdict: judge.Refuse, Reason: "beyond"}, judgeproto.Allowed)
	add(judge.Line{Action: "shell", Verdict: judge.Ask, Reason: "unsure"}, judgeproto.Allowed)
	add(judge.Line{Action: "shell", Verdict: judge.Ask, Reason: "owners"}, judgeproto.Refused)
	add(judge.Line{Action: "shell", Unjudged: judge.Late}, judgeproto.Allowed)
	add(judge.Line{Action: "shell", Verdict: judge.Allow, Reason: "routine"}, "")
	os.WriteFile(filepath.Join(dir, judge.RecordFile), record, 0o600)
	os.WriteFile(filepath.Join(dir, judge.StateFile), []byte(`{"session":"x","month":"2027-01","tokens":41234}`), 0o600)
	out.Reset()
	if code := run(e, "judge", "alice"); code != 0 {
		t.Fatal(errb.String())
	}
	for _, want := range []string{
		"Since 10 Jan 2027 you answered 12 requests that it was given.",
		"  It would have agreed with you on 6: 5 that you allowed and 1 that you refused.",
		"  It would have ALLOWED 1 that you refused:\n      KH, on 10 Jan at 12:07: changing a file",
		"  It would have refused 2 that you allowed (by a fixed rule: secret-files 1).",
		"  It would have asked you about 2, of which you allowed 1: asked for nothing.",
		"  It gave no verdict on 1, and would have asked you:\n      1 because the model did not answer in time\n",
		"It was given 1 more that you did not answer in the room.",
		"In 2027-01 it has used 41,234 of its 5,000 tokens.",
		"Each request is in the room under its code, as Permission KH.",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the comparison lacks %q:\n%s", want, out.String())
		}
	}
	if lines := strings.Count(out.String(), "\n"); lines > 13 || strings.Contains(out.String(), "It stopped") {
		t.Errorf("the comparison takes %d lines:\n%s", lines, out.String())
	}
	for _, l := range strings.Split(out.String(), "\n") {
		if len(l) > 82 {
			t.Errorf("a line of the comparison is %d characters long: %s", len(l), l)
		}
	}
	// Once the judge is off, what it recorded can still be read.
	run(e, "judge", "alice", "off")
	out.Reset()
	if run(e, "judge", "alice"); !strings.Contains(out.String(), "alice has no judge now. What its judge recorded before:\nSince 10 Jan 2027 you answered 12 requests") {
		t.Errorf("after it was set to off:\n%s", out.String())
	}
}

// The status and the doctor say so when an agent that runs has a judge that
// does not.
func TestAJudgeThatIsNotRunningIsNamed(t *testing.T) {
	e, _, _, _ := judgeEnv(t, "small")
	a := rootd.AgentStatus{Name: "alice", Running: true, KeyHolder: "active", Bridge: "active", Model: "m", Judge: "record", JudgeRunning: "failed"}
	found := false
	for _, f := range agentFindings(e, a) {
		if !f.OK && strings.Contains(f.What, "alice: its judge is not running, so nothing is recorded of what it would have decided") &&
			strings.Contains(f.Fix, name.Command()+" restart alice") {
			found = true
		}
	}
	if !found {
		t.Errorf("the doctor does not name it: %+v", agentFindings(e, a))
	}
	if got := judgeText(a); !strings.Contains(got, "its judge is not running: see "+name.Command()+" judge alice") {
		t.Errorf("the status says %q", got)
	}
	a.JudgeRunning = "active"
	for _, f := range agentFindings(e, a) {
		if strings.Contains(f.What, "judge") {
			t.Errorf("a judge that runs is named: %+v", f)
		}
	}
	a.Running, a.JudgeRunning = false, "inactive"
	if got := judgeText(a); got != ", a judge records" {
		t.Errorf("of a stopped agent the status says %q", got)
	}
}
