package rootd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"smith/internal/config"
	"smith/internal/judge"
	"smith/internal/judgeproto"
	"smith/internal/name"
	"smith/internal/units"
)

// madeAccounts makes no accounts, as fakeAccounts, and keeps which were
// asked for and which were removed.
type madeAccounts struct {
	fakeAccounts
	mu            sync.Mutex
	made, removed []string
}

func (m *madeAccounts) Create(_ context.Context, u string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Contains(m.made, u) {
		m.made = append(m.made, u)
	}
	return nil
}

func (m *madeAccounts) Remove(_ context.Context, u string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = append(m.removed, u)
	return nil
}

// judgeRig is a root service with an agent, alice, whose key holder is
// ready, and a configuration that names a model for the judge at endpoint.
func judgeRig(t *testing.T, endpoint string) (*rig, *fakeUnits, *madeAccounts) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	u := &fakeUnits{whoami: `{"logged_in":true,"owner":"@o:example.org"}`}
	acc := &madeAccounts{}
	key := filepath.Join(t.TempDir(), "judge-key")
	os.WriteFile(key, []byte("made-up-judge-key\n"), 0o600)
	r.s.Units, r.s.Accounts, r.s.LibDir = u, acc, "/lib"
	r.s.Config = &config.Config{Homeserver: "https://m.example", Model: config.Model{Endpoint: "https://models.example.org/v1", Name: "m"},
		Judge: config.Judge{Endpoint: endpoint, Model: "small", TokenFile: key, BudgetTokens: 5000}}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	return r, u, acc
}

func (r *rig) restart(t *testing.T, agent string) Response {
	t.Helper()
	r.do(t, Request{Op: "stop", Agent: agent})
	resp := r.do(t, Request{Op: "start", Agent: agent})
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	return resp
}

func envOf(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		k, v, _ := strings.Cut(l, "=")
		out[k] = v
	}
	return out
}

// judgeStart is the command that started the judge's service, if one did.
func judgeStart(u *fakeUnits) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.calls {
		if strings.HasPrefix(c, "systemd-run --unit="+units.JudgeUnit("alice")) {
			return c
		}
	}
	return ""
}

// An agent has no judge unless its owner sets it one. Until then it has
// nothing of a judge: no account, no folder, no key, no settings, no
// service, and its bridge is told of none.
func TestAnAgentWithoutAJudgeHasNothingOfIt(t *testing.T) {
	r, u, acc := judgeRig(t, "")
	r.restart(t, "alice")
	dir := filepath.Join(r.s.StateDir, "agents", "alice")
	for _, p := range []string{filepath.Join(dir, "judge"), filepath.Join(dir, "judge-token"), filepath.Join(dir, "judge.env"),
		filepath.Join(r.s.RunDir, "judge")} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was made for an agent without a judge", p)
		}
	}
	if slices.Contains(acc.made, units.JudgeUser("alice")) || len(acc.made) != 2 {
		t.Errorf("the accounts made: %v", acc.made)
	}
	if _, told := envOf(t, filepath.Join(dir, "bridge.env"))["BRIDGE_JUDGE_SOCKET"]; told {
		t.Error("the bridge was told of a judge")
	}
	if slices.ContainsFunc(u.calls, func(c string) bool { return strings.Contains(c, name.Judge()) }) {
		t.Errorf("a command named the judge: %v", u.calls)
	}
	if a, _ := r.s.readAgent("alice"); a.Judge != "" {
		t.Errorf("a new agent's judge is set to %q", a.Judge)
	}
}

// Set to record, an agent's judge is started with the agent, before its
// bridge: under an account of its own, with a folder of its own and a copy
// of its own key that only it can read, able to write nothing else, and
// allowed by the kernel to reach the endpoint's address and no other.
func TestAJudgeIsStartedWithItsAgent(t *testing.T) {
	r, u, acc := judgeRig(t, "http://192.0.2.7:4000/v1")
	resp := r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	if !resp.OK || !resp.Changed || resp.Judge.Mode != JudgeRecord {
		t.Fatalf("%+v", resp)
	}
	if again := r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord}); !again.OK || again.Changed {
		t.Fatalf("set again: %+v", again)
	}
	if judgeStart(u) != "" {
		t.Fatal("the judge started before the agent's next start")
	}
	if resp := r.restart(t, "alice"); len(resp.Warnings) != 0 {
		t.Fatalf("warnings: %v", resp.Warnings)
	}
	dir, run := filepath.Join(r.s.StateDir, "agents", "alice"), filepath.Join(r.s.RunDir, "judge", "alice")
	if !slices.Contains(acc.made, units.JudgeUser("alice")) {
		t.Errorf("the accounts made: %v", acc.made)
	}
	for path, want := range map[string]os.FileMode{
		filepath.Join(dir, "judge"):        os.ModeDir | 0o700,
		filepath.Join(dir, "judge-token"):  0o440,
		filepath.Join(dir, "judge.env"):    0o644,
		filepath.Join(r.s.RunDir, "judge"): os.ModeDir | 0o711,
		run:                                os.ModeDir | os.ModeSetgid | 0o750,
	} {
		if fi, err := os.Stat(path); err != nil || fi.Mode() != want {
			t.Errorf("%s: %v %v, want %v", path, fi.Mode(), err, want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "judge-token")); string(b) != "made-up-judge-key\n" {
		t.Errorf("the judge's copy of its key: %q", b)
	}
	env := envOf(t, filepath.Join(dir, "judge.env"))
	sock := filepath.Join(run, units.JudgeSocketName)
	for k, want := range map[string]string{"JUDGE_AGENT": "alice", "JUDGE_STATE_DIR": filepath.Join(dir, "judge"), "JUDGE_SOCKET": sock,
		"JUDGE_BRIDGE_UID": fmt.Sprint(os.Getuid()), "JUDGE_ENDPOINT": "http://192.0.2.7:4000/v1", "JUDGE_API": "", "JUDGE_MODEL": "small",
		"JUDGE_KEY_FILE": filepath.Join(dir, "judge-token"), "JUDGE_BUDGET": "5000", "JUDGE_DEADLINE": "0"} {
		if env[k] != want {
			t.Errorf("%s is %q, want %q", k, env[k], want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "judge.env")); strings.Contains(string(b), "made-up-judge-key") {
		t.Error("the settings hold the key itself")
	}
	if got := envOf(t, filepath.Join(dir, "bridge.env"))["BRIDGE_JUDGE_SOCKET"]; got != sock {
		t.Errorf("the bridge is told of the judge at %q", got)
	}
	start := judgeStart(u)
	user := units.JudgeUser("alice")
	for _, want := range []string{"--uid=" + user, "--gid=" + user, "--property=IPAddressDeny=any",
		"--property=IPAddressAllow=192.0.2.7 ", "--setenv=JUDGE_ADDRESSES=192.0.2.7 ", "--setenv=JUDGE_SESSION=",
		"--property=EnvironmentFile=" + filepath.Join(dir, "judge.env"), "--property=CapabilityBoundingSet= ",
		"--property=ReadWritePaths=" + filepath.Join(dir, "judge") + " " + run + " ", "--property=NoNewPrivileges=yes",
		"--property=ProtectSystem=strict", "--property=ProtectHome=yes", "--property=Restart=on-failure",
		"-- " + filepath.Join("/lib", name.Judge())} {
		if !strings.Contains(start+" ", want) {
			t.Errorf("the judge's service was started without %q:\n%s", want, start)
		}
	}
	// It is there before the bridge that tells it of requests.
	started, bridge := -1, -1
	for i, c := range u.calls {
		if c == start {
			started = i
		}
		if strings.HasPrefix(c, "systemctl start ") && strings.Contains(c, name.Bridge()+"@alice") {
			bridge = i
		}
	}
	if started < 0 || bridge < started {
		t.Errorf("the judge was call %d and the bridge call %d", started, bridge)
	}
	// Each run of the agent is a session of its own.
	session := func() string {
		_, rest, _ := strings.Cut(judgeStart(u), "--setenv=JUDGE_SESSION=")
		s, _, _ := strings.Cut(rest, " ")
		return s
	}
	first := session()
	u.calls = nil
	r.restart(t, "alice")
	if second := session(); len(first) != 16 || len(second) != 16 || first == second {
		t.Errorf("the sessions of two runs: %q and %q", first, second)
	}
	if !slices.Contains(u.calls, "systemctl stop "+units.JudgeUnit("alice")) {
		t.Errorf("the judge was not stopped with its agent: %v", u.calls)
	}
	// The status says that it is judged.
	st := r.do(t, Request{Op: "status"})
	if len(st.Agents) != 1 || st.Agents[0].Judge != JudgeRecord {
		t.Errorf("the status: %+v", st.Agents)
	}

	// Set to off, from the next start it has no key and no settings, and
	// the bridge is told of no judge; what it recorded is kept.
	os.WriteFile(filepath.Join(dir, "judge", judge.RecordFile), []byte("{}\n"), 0o600)
	if resp := r.do(t, Request{Op: "judge", Agent: "alice", Value: "off"}); !resp.OK || !resp.Changed || resp.Judge.Mode != "" {
		t.Fatalf("%+v", resp)
	}
	u.calls = nil
	r.restart(t, "alice")
	if judgeStart(u) != "" || !slices.Contains(u.calls, "systemctl stop "+units.JudgeUnit("alice")) {
		t.Errorf("after it was set to off: %v", u.calls)
	}
	for _, gone := range []string{"judge-token", "judge.env"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s is still there", gone)
		}
	}
	if _, told := envOf(t, filepath.Join(dir, "bridge.env"))["BRIDGE_JUDGE_SOCKET"]; told {
		t.Error("the bridge is still told of a judge")
	}
	if _, err := os.Stat(filepath.Join(dir, "judge", judge.RecordFile)); err != nil {
		t.Errorf("the record was not kept: %v", err)
	}
	// Removing the agent removes the judge's account and its socket's
	// folder with the rest.
	r.do(t, Request{Op: "stop", Agent: "alice"})
	if resp := r.do(t, Request{Op: "remove", Agent: "alice"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if _, err := os.Lstat(run); err == nil || !slices.Contains(acc.removed, user) {
		t.Errorf("after the agent was removed: the folder %v, the accounts removed %v", err, acc.removed)
	}
}

// An endpoint that is given by name is looked up by the judge's own
// program, as the judge's own account and never as root, and the judge may
// reach what was found. What is not an address is not taken. An endpoint
// on this machine is its two addresses, and the agents' endpoint is the
// judge's unless it is given one of its own.
func TestTheJudgeMayReachOnlyTheEndpointsAddresses(t *testing.T) {
	r, u, _ := judgeRig(t, "https://judge.example.org/v1")
	r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	u.addresses = "192.0.2.7\n2001:db8::1\nnot an address\n10.0.0.1; IPAddressAllow=any\n"
	r.restart(t, "alice")
	start := judgeStart(u)
	if !strings.Contains(start, "--property=IPAddressAllow=192.0.2.7 2001:db8::1 --") || !strings.Contains(start, "--setenv=JUDGE_ADDRESSES=192.0.2.7,2001:db8::1 ") {
		t.Errorf("the addresses allowed:\n%s", start)
	}
	user := units.JudgeUser("alice")
	looked := slices.IndexFunc(u.calls, func(c string) bool { return strings.HasSuffix(c, " addresses judge.example.org") })
	if looked < 0 || !strings.Contains(u.calls[looked], "--uid="+user) || !strings.HasPrefix(u.calls[looked], "systemd-run --pipe --wait ") {
		t.Errorf("the name was not looked up as the judge's account: %v", u.calls)
	}
	for endpoint, want := range map[string]string{
		"http://localhost:8080/v1":        "IPAddressAllow=127.0.0.1 ::1 ",
		"http://[2001:db8::2]:8080/v1":    "IPAddressAllow=2001:db8::2 ",
		"":                                "IPAddressAllow=192.0.2.7 2001:db8::1 ",
		"https://bad_host.example.org/v1": "",
	} {
		r.s.Config.Judge.Endpoint = endpoint
		u.calls = nil
		resp := r.restart(t, "alice")
		start := judgeStart(u)
		if want == "" {
			if start != "" || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "is not a host's name") {
				t.Errorf("%s: %q, and it started with %q", endpoint, resp.Warnings, start)
			}
			continue
		}
		if !strings.Contains(start+" ", want) {
			t.Errorf("%s: want %q in\n%s", endpoint, want, start)
		}
	}
}

// Whatever goes wrong with the judge, the agent starts, and the start says
// what the matter is: a name that cannot be looked up, a key that cannot be
// read, a service that does not start, and a configuration that has lost
// the judge's model.
func TestTheJudgesTroublesNeverStopTheAgent(t *testing.T) {
	r, u, _ := judgeRig(t, "https://judge.example.org/v1")
	r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	dir := filepath.Join(r.s.StateDir, "agents", "alice")
	started := func(what, want string) {
		t.Helper()
		u.calls = nil
		resp := r.restart(t, "alice")
		if len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], want) {
			t.Errorf("%s: the warnings are %q, want %q", what, resp.Warnings, want)
		}
		if !slices.ContainsFunc(u.calls, func(c string) bool {
			return strings.HasPrefix(c, "systemctl start ") && strings.Contains(c, name.Bridge()+"@alice")
		}) {
			t.Errorf("%s: the agent's bridge was not started: %v", what, u.calls)
		}
		if running, _ := r.e.Running(context.Background(), name.Machine("alice")); !running {
			t.Errorf("%s: the agent's box is not running", what)
		}
	}
	started("a name that cannot be looked up", "the address of the judge's endpoint, judge.example.org, could not be looked up")
	if judgeStart(u) != "" {
		t.Error("the judge was started with no address to reach")
	}
	u.addresses, u.failJudge = "192.0.2.7\n", true
	started("a service that does not start", "the judge of alice did not start")
	u.failJudge = false
	key := r.s.Config.Judge.TokenFile
	os.Remove(key)
	started("a key that cannot be read", "reading the judge's key")
	if _, told := envOf(t, filepath.Join(dir, "bridge.env"))["BRIDGE_JUDGE_SOCKET"]; told || judgeStart(u) != "" {
		t.Error("with no key to give it, the judge was started or the bridge told of it")
	}
	os.WriteFile(key, []byte("k\n"), 0o600)
	r.s.Config.Judge.Model = ""
	started("no model in the configuration", "the configuration names no model for the judge")
	r.s.Config.Judge.Model = "small"
	u.calls = nil
	if resp := r.restart(t, "alice"); len(resp.Warnings) != 0 || judgeStart(u) == "" {
		t.Errorf("once all is mended: %q, %v", resp.Warnings, u.calls)
	}
}

// The setting has two values, off and record, and no other. It needs a
// model in the configuration, and an agent whose requests come through the
// bridge.
func TestAJudgeIsSetToRecordOrOff(t *testing.T) {
	r, _, _ := judgeRig(t, "")
	for _, v := range []string{"decide", "on", "allow", "auto"} {
		resp := r.do(t, Request{Op: "judge", Agent: "alice", Value: v})
		if resp.OK || !strings.Contains(resp.Error, "there is no setting that lets it decide") {
			t.Errorf("%s: %+v", v, resp)
		}
	}
	if a, _ := r.s.readAgent("alice"); a.Judge != "" {
		t.Errorf("the judge is set to %q", a.Judge)
	}
	r.s.Config.Judge.Model = ""
	if resp := r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord}); resp.OK || !strings.Contains(resp.Error, "names no model for the judge") {
		t.Errorf("with no model: %+v", resp)
	}
	r.s.Config.Judge.Model = "small"
	if resp := r.do(t, Request{Op: "judge", Agent: "nobody", Value: JudgeRecord}); resp.OK {
		t.Errorf("an agent that is not there: %+v", resp)
	}
	// An agent that runs a program of its own, outside Matrix, asks
	// nothing through the bridge.
	own := filepath.Join(r.folder, "prog")
	os.WriteFile(own, []byte("#!/bin/sh\n"), 0o755)
	if resp := r.do(t, Request{Op: "new", Agent: "bob", Folder: r.folder, Program: &Program{Kind: OwnProgram, Path: own}}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if resp := r.do(t, Request{Op: "judge", Agent: "bob", Value: JudgeRecord}); resp.OK || !strings.Contains(resp.Error, "no request of its comes through here to be judged") {
		t.Errorf("an agent with a program of its own: %+v", resp)
	}
}

// Asked without a value, the root service reads the judge's record and
// says how the judge's verdicts compare with the owner's answers, and what
// the month has cost. It believes nothing in the record but the few words
// a line may hold, and follows no link put in the record's place.
func TestTheJudgesRecordIsReadForTheOwner(t *testing.T) {
	r, u, _ := judgeRig(t, "http://192.0.2.7:4000/v1")
	resp := r.do(t, Request{Op: "judge", Agent: "alice"})
	if !resp.OK || resp.Judge.Mode != "" || resp.Judge.Comparison.Answered != 0 || resp.Judge.Budget != 5000 || resp.Judge.Model != "small" {
		t.Fatalf("with no judge yet: %+v", resp.Judge)
	}
	r.do(t, Request{Op: "judge", Agent: "alice", Value: JudgeRecord})
	r.restart(t, "alice")
	dir := filepath.Join(r.s.StateDir, "agents", "alice", "judge")
	at := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	var record []byte
	add := func(l judge.Line) {
		at = at.Add(time.Minute)
		l.Time = at
		b, _ := json.Marshal(l)
		record = append(record, append(b, '\n')...)
	}
	for i, c := range []struct{ verdict, outcome string }{{judge.Allow, judgeproto.Allowed}, {judge.Allow, judgeproto.Refused},
		{judge.Refuse, judgeproto.Allowed}, {judge.Ask, judgeproto.Allowed}} {
		id := fmt.Sprintf("%016x", i)
		add(judge.Line{Kind: judge.Judged, ID: id, Code: fmt.Sprintf("A%c", 'A'+i), Action: "shell", Verdict: c.verdict})
		add(judge.Line{Kind: judge.Settled, ID: id, Code: fmt.Sprintf("A%c", 'A'+i), Outcome: c.outcome})
	}
	record = append(record, []byte(`{"time":"2027-01-10T13:00:00Z","kind":"judged","id":"00000000000000ff","code":"ZZ","action":"\u001b[2Jwiped","verdict":"allow"}`+"\n")...)
	record = append(record, []byte("not a line\n")...)
	os.WriteFile(filepath.Join(dir, judge.RecordFile), record, 0o600)
	os.WriteFile(filepath.Join(dir, judge.StateFile), []byte(`{"session":"x","month":"2027-01","tokens":1234}`), 0o600)
	u.mu.Lock()
	u.calls = nil
	u.mu.Unlock()
	resp = r.do(t, Request{Op: "judge", Agent: "alice"})
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	c := resp.Judge.Comparison
	if resp.Judge.Mode != JudgeRecord || c.Answered != 4 || c.AgreedAllowed != 1 || c.WouldAllow != 1 || c.WouldRefuse != 1 || c.WouldAsk != 1 ||
		c.AskedForNothing != 1 || len(c.Those) != 1 || c.Those[0].Code != "AB" || c.Those[0].Action != "shell" {
		t.Errorf("the comparison: %+v", c)
	}
	if resp.Judge.Spent != (judge.Spent{Month: "2027-01", Tokens: 1234}) || resp.Judge.Endpoint != "http://192.0.2.7:4000/v1" {
		t.Errorf("%+v", resp.Judge)
	}
	if !slices.Contains(u.calls, "systemctl is-active "+units.JudgeUnit("alice")) {
		t.Errorf("the judge's service was not asked after: %v", u.calls)
	}
	// A link in the record's place leads nowhere.
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	os.WriteFile(elsewhere, record, 0o600)
	os.Remove(filepath.Join(dir, judge.RecordFile))
	os.Symlink(elsewhere, filepath.Join(dir, judge.RecordFile))
	if resp := r.do(t, Request{Op: "judge", Agent: "alice"}); resp.OK {
		t.Errorf("a link in the record's place was followed: %+v", resp.Judge.Comparison)
	}
}
