package rootd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"smith/internal/box"
	"smith/internal/config"
	"smith/internal/name"
	"smith/internal/pin"
	"smith/internal/version"
)

// countingAccounts makes no accounts, and counts what it is asked to make.
type countingAccounts struct {
	fakeAccounts
	made *[]string
}

func (c countingAccounts) Create(_ context.Context, u string) error {
	*c.made = append(*c.made, u)
	return nil
}

// programRig is a rig whose owner has a home of their own, with the
// supervisor and the restricting program in place, as for a real start.
func programRig(t *testing.T) (*rig, *fakeUnits, *[]string) {
	t.Helper()
	r := newRig(t)
	withHome(t, r)
	r.s.Config = nil
	r.s.Supervisor, r.s.Restrict = "/usr/bin/sleep", "/usr/bin/true"
	u := &fakeUnits{}
	made := &[]string{}
	r.s.Units, r.s.Accounts = u, countingAccounts{made: made}
	return r, u, made
}

func boxRecord(t *testing.T, r *rig, agent string) box.ProgramSpec {
	t.Helper()
	spec, err := box.ReadProgram(filepath.Join(r.s.RunDir, "boxes", agent, "program", "program.json"))
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

// An agent may run a program of its owner's in place of OpenCode. It is
// made without accounts, without a port and without a model; its box is
// given the supervisor, the restricting program over its shells, and a
// record of what to run, and nothing of OpenCode's; no key holder or
// bridge is started, stopped or asked; status lists it with what it runs;
// and it is removed like any agent.
func TestAnAgentMayRunAProgramOfItsOwners(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, u, made := programRig(t)
	own := &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"infinity"}}
	if resp := r.do(t, Request{Op: "new", Agent: "job", Folder: r.folder, Program: own}); !resp.OK {
		t.Fatal(resp.Error)
	}
	a, err := r.s.readAgent("job")
	if err != nil || a.Port != 0 || a.Model != "" || a.Account != "" || a.Program == nil || a.Program.Path != "/usr/bin/sleep" {
		t.Fatalf("its record: %+v %v", a, err)
	}
	if got := r.do(t, Request{Op: "grants", Agent: "job"}).Grants; !slices.Equal(got, []string{"bind=" + r.folder}) {
		t.Fatalf("its grants: %v", got)
	}
	resp := r.do(t, Request{Op: "start", Agent: "job"})
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	spec := r.e.running[name.Machine("job")]
	if !slices.Equal(spec.Command, []string{"/usr/bin/sleep"}) {
		t.Fatalf("the box's command: %v", spec.Command)
	}
	run := filepath.Join(r.s.RunDir, "boxes", "job")
	for _, want := range []box.Bind{
		{Source: filepath.Join(run, "program"), Target: box.Program, ReadOnly: true},
		{Source: filepath.Join(run, "secrets"), Target: box.Secrets, ReadOnly: true},
		{Source: "/usr/bin/true", ReadOnly: true},
		{Source: r.s.attachDir("job"), Target: box.Attach},
	} {
		if !slices.Contains(spec.Binds, want) {
			t.Errorf("the box is not given %+v", want)
		}
	}
	for _, b := range spec.Binds {
		for _, only := range []string{box.Config, box.Data, box.Terminal, box.Server, box.Inbox, box.Outbox, box.Claude} {
			if b.Target == only {
				t.Errorf("the box is given %s, which such an agent has not", only)
			}
		}
	}
	// The restricting program is mounted over bash, where the machine has
	// one, and the real one is kept beside it.
	overBash := slices.ContainsFunc(spec.Binds, func(b box.Bind) bool {
		return b.Source == "/usr/bin/true" && strings.HasSuffix(b.Target, "/bash") && b.ReadOnly
	})
	if !overBash {
		t.Errorf("the restricting program is not mounted over bash: %+v", spec.Binds)
	}
	for _, e := range []string{"SUPERVISOR_PROGRAM=" + box.ProgramFile, "SUPERVISOR_RESTRICT=/usr/bin/true", "SUPERVISOR_WORKDIR=" + r.folder,
		"SUPERVISOR_AGENT=job", "BASH_ENV=" + box.EnvFile} {
		if !slices.Contains(spec.Env, e) {
			t.Errorf("no %s among %v", e, spec.Env)
		}
	}
	for _, e := range spec.Env {
		if strings.HasPrefix(e, "SUPERVISOR_OPENCODE=") || strings.HasPrefix(e, "SUPERVISOR_PORT=") || strings.HasPrefix(e, "SUPERVISOR_SERVER_SOCKET=") {
			t.Errorf("the supervisor is told of OpenCode: %s", e)
		}
	}
	rec := boxRecord(t, r, "job")
	if rec.What != "the program /usr/bin/sleep" || rec.Path != "/usr/bin/sleep" || !slices.Equal(rec.Args, []string{"infinity"}) ||
		len(rec.Secrets) != 0 || len(rec.Env) != 1 || !strings.HasPrefix(rec.Env[0], "SHELL=/") || !strings.HasSuffix(rec.Env[0], "/bash") {
		t.Fatalf("the box's record of its program: %+v", rec)
	}
	// Claude Code's settings are for a box that runs Claude Code.
	if _, err := os.Stat(filepath.Join(spec.Root, box.ClaudeManaged)); err == nil {
		t.Errorf("a box that runs another program is given Claude Code's settings")
	}
	if len(*made) != 0 {
		t.Errorf("accounts were made: %v", *made)
	}
	for _, c := range u.calls {
		if strings.Contains(c, name.KeyHolder()) || strings.Contains(c, name.Bridge()) {
			t.Errorf("a key holder or bridge was touched: %s", c)
		}
	}
	for _, f := range []string{"keyholder.env", "bridge.env", "passphrase", "inbox", "outbox"} {
		if _, err := os.Stat(filepath.Join(r.s.agentDir("job"), f)); err == nil {
			t.Errorf("its record holds %s", f)
		}
	}
	st := r.do(t, Request{Op: "status"}).Agents
	if len(st) != 1 || !st[0].Running || st[0].Program != "the program /usr/bin/sleep with infinity" || st[0].Model != "" ||
		st[0].KeyHolder != "" || st[0].Bridge != "" || st[0].Owner != "" || st[0].Versions["supervisor"] != version.Version {
		t.Fatalf("its status: %+v", st)
	}
	if resp := r.do(t, Request{Op: "stop", Agent: "job"}); !resp.OK || !resp.Changed {
		t.Fatalf("stop: %+v", resp)
	}
	for _, c := range u.calls {
		if strings.Contains(c, name.KeyHolder()) || strings.Contains(c, name.Bridge()) {
			t.Errorf("a key holder or bridge was touched: %s", c)
		}
	}
	if resp := r.do(t, Request{Op: "remove", Agent: "job"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if _, err := os.Stat(r.s.agentDir("job")); err == nil {
		t.Fatal("its record outlives it")
	}
}

// What the owner names as the program is checked as every other word the
// root service is given: its kind, that its path is whole and plain and
// leads to a program, and that its arguments are plain and not too many.
// Nothing is made for a program that is refused.
func TestAProgramIsCheckedBeforeItIsRecorded(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := programRig(t)
	notRun := filepath.Join(t.TempDir(), "notes.txt")
	os.WriteFile(notRun, []byte("x"), 0o644)
	many := make([]string, maxProgramArgs+1)
	for _, c := range []struct {
		p    Program
		want string
	}{
		{Program{Kind: "pi"}, "is not a kind of program"},
		{Program{Kind: OwnProgram}, "path is missing"},
		{Program{Kind: OwnProgram, Path: "bash"}, "is not the whole path"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/../bin/bash"}, "is not the whole path"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/ba\nsh"}, "holds a control character"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/" + strings.Repeat("a", maxProgramPath)}, "too long"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/there-is-no-such-program"}, "is not a program on this machine"},
		{Program{Kind: OwnProgram, Path: "/usr/bin"}, "is not a program on this machine"},
		{Program{Kind: OwnProgram, Path: notRun}, "is not a program on this machine"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"one\x00two"}}, "holds a control character"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"one\ntwo"}}, "holds a control character"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"\x1b[2J"}}, "holds a control character"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{strings.Repeat("a", maxProgramArg+1)}}, "too long"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: many}, "at most"},
		{Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: slices.Repeat([]string{strings.Repeat("a", maxProgramArg)}, 5)}, "bytes together"},
		{Program{Kind: ClaudeCode, Path: "/usr/bin/sleep"}, "no path is given"},
	} {
		resp := r.do(t, Request{Op: "new", Agent: "job", Folder: r.folder, Program: &c.p})
		if resp.OK || !strings.Contains(resp.Error, c.want) {
			t.Errorf("%+v: %+v, want a refusal with %q", c.p.Kind+" "+c.p.Path, resp, c.want)
		}
		if _, err := os.Stat(r.s.agentDir("job")); err == nil {
			t.Fatalf("a record was made for %+v", c.p)
		}
	}
	// An agent that runs a program has no owner in Matrix and no model.
	sleep := &Program{Kind: OwnProgram, Path: "/usr/bin/sleep"}
	for _, req := range []Request{{Owner: "@o:example.org"}, {Model: "m"}, {Token: "t"}} {
		req.Op, req.Agent, req.Folder, req.Program = "new", "job", r.folder, sleep
		if resp := r.do(t, req); resp.OK || !strings.Contains(resp.Error, "no owner in Matrix and no model") {
			t.Errorf("%+v: %+v", req, resp)
		}
	}
	// Arguments that begin with a dash, hold spaces or quotes are plain
	// words, and are kept as they are.
	odd := []string{"--flag", "-x", "two words", `"quoted"`, "$HOME", "é"}
	if resp := r.do(t, Request{Op: "new", Agent: "job", Folder: r.folder, Program: &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: odd}}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if a, _ := r.s.readAgent("job"); !slices.Equal(a.Program.Args, odd) {
		t.Fatalf("its arguments: %q", a.Program.Args)
	}
}

// What only an agent with OpenCode, a key holder and a bridge can do is
// refused for one that runs a program of its own, in words that say why;
// every other grant is taken as for any agent.
func TestAnAgentWithAProgramHasNoMatrixOrModel(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, u, made := programRig(t)
	r.do(t, Request{Op: "new", Agent: "job", Folder: r.folder, Program: &Program{Kind: OwnProgram, Path: "/usr/bin/sleep"}})
	for _, req := range []Request{
		{Op: "model", Agent: "job"}, {Op: "model", Agent: "job", Value: "m"},
		{Op: "pin", Agent: "job"}, {Op: "pin", Agent: "job", Kind: "openrouter", Value: "coreweave"},
		{Op: "account", Agent: "job", Kind: "check", Value: "@job:example.org"},
		{Op: "grant", Agent: "job", Kind: "room", Value: "!abc:example.org"},
		{Op: "grant", Agent: "job", Kind: "shared-room", Value: "!abc:example.org"},
		{Op: "grant", Agent: "job", Kind: "allow", Value: "shell:make *"},
	} {
		if resp := r.do(t, req); resp.OK || !strings.Contains(resp.Error, "job runs a program of its own") {
			t.Errorf("%s %s: %+v", req.Op, req.Kind, resp)
		}
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "job", Kind: "claude-login", Value: "true"}); resp.OK || !strings.Contains(resp.Error, "does not run Claude Code") {
		t.Errorf("a login of Claude Code's for another program: %+v", resp)
	}
	for _, g := range [][2]string{{"token", "forge"}, {"env", "FORGE=token:forge"}, {"memory", "1G"}, {"cpus", "2"}, {"sign", "yes"}, {"gh", "true"}} {
		if resp := r.do(t, Request{Op: "grant", Agent: "job", Kind: g[0], Value: g[1]}); !resp.OK || !resp.Changed {
			t.Errorf("grant %s %s: %+v", g[0], g[1], resp)
		}
	}
	// The granted variable is written for the box, as for any agent.
	if resp := r.do(t, Request{Op: "start", Agent: "job"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	env, _ := os.ReadFile(filepath.Join(r.s.RunDir, "boxes", "job", "secrets", "env"))
	if got, err := box.ParseEnv(string(env)); err != nil || !slices.Contains(got, "FORGE=s3cr3t-value") {
		t.Fatalf("the granted variables: %q %v\n%s", got, err, env)
	}
	// A grant made while it runs is applied, with no bridge to tell; but a
	// variable reaches the program only when it is started again.
	if resp := r.do(t, Request{Op: "grant", Agent: "job", Kind: "env", Value: "OTHER=token:forge"}); !resp.OK || resp.Live {
		t.Fatalf("a variable granted to the running box: %+v", resp)
	}
	if len(*made) != 0 {
		t.Errorf("accounts were made: %v", *made)
	}
	for _, c := range u.calls {
		if strings.Contains(c, name.KeyHolder()) || strings.Contains(c, name.Bridge()) {
			t.Errorf("a key holder or bridge was touched: %s", c)
		}
	}
	if _, err := os.Stat(r.s.leakCheckFile("job")); err == nil {
		t.Error("a list of secrets was written for a bridge it has not")
	}
	// An agent that runs OpenCode is none the wiser.
	r.s.Config = &config.Config{Owner: "@o:example.org", Homeserver: "https://matrix.example.org",
		Model: config.Model{Endpoint: "https://m.example/v1", Name: "m"}}
	if resp := r.do(t, Request{Op: "new", Agent: "plain", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if resp := r.do(t, Request{Op: "program", Agent: "plain"}); resp.OK || !strings.Contains(resp.Error, "plain runs OpenCode") {
		t.Errorf("the program of an agent that runs OpenCode: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "grant", Agent: "plain", Kind: "claude-login", Value: "true"}); resp.OK {
		t.Errorf("a login of Claude Code's for an agent that runs OpenCode: %+v", resp)
	}
	if a, _ := r.s.readAgent("plain"); a.Program != nil || a.Port == 0 {
		t.Errorf("its record: %+v", a)
	}
}

// What an agent runs can be shown and changed, from its next start: its
// arguments, or the program itself. Its kind stays, and a change is
// checked as the first choice was.
func TestAnAgentsProgramCanBeChanged(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := programRig(t)
	r.do(t, Request{Op: "new", Agent: "job", Folder: r.folder, Program: &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"1"}}})
	if resp := r.do(t, Request{Op: "program", Agent: "job"}); !resp.OK || resp.Changed || resp.Program != "the program /usr/bin/sleep with 1" {
		t.Fatalf("asked what it runs: %+v", resp)
	}
	same := &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"1"}}
	if resp := r.do(t, Request{Op: "program", Agent: "job", Program: same}); !resp.OK || resp.Changed {
		t.Fatalf("given the same again: %+v", resp)
	}
	other := &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"2", "3"}}
	if resp := r.do(t, Request{Op: "program", Agent: "job", Program: other}); !resp.OK || !resp.Changed || resp.Program != "the program /usr/bin/sleep with 2 3" {
		t.Fatalf("given other arguments: %+v", resp)
	}
	if a, _ := r.s.readAgent("job"); !slices.Equal(a.Program.Args, []string{"2", "3"}) {
		t.Fatalf("its record: %+v", a.Program)
	}
	for _, bad := range []*Program{{Kind: ClaudeCode}, {Kind: OwnProgram, Path: "/usr/bin/no-such"}, {Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"a\nb"}}} {
		if resp := r.do(t, Request{Op: "program", Agent: "job", Program: bad}); resp.OK {
			t.Errorf("%+v was accepted", bad)
		}
	}
	if a, _ := r.s.readAgent("job"); !slices.Equal(a.Program.Args, []string{"2", "3"}) {
		t.Fatalf("a refused change was recorded: %+v", a.Program)
	}
}

// claudeRelease serves a stand-in for a release of Claude Code, and
// returns its pin.
func claudeRelease(t *testing.T, body string) (*httptest.Server, pin.Release) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/claude" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256([]byte(body))
	return srv, pin.Release{Version: "9.9.9", URL: srv.URL + "/claude", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))}
}

// installClaude puts the release in its place, as a command's fetching it
// does.
func installClaude(t *testing.T, r *rig, release pin.Release, body string) {
	t.Helper()
	if _, err := InstallClaudeCode(r.s.StateDir, release, strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
}

// Claude Code comes to the root service from the command that fetches it,
// which passes it after its request. The service keeps it only if it is the
// pinned release, byte for byte, and then for root alone to write; what is
// shorter, longer, another program or nothing at all is refused, and leaves
// nothing behind. The service itself reaches no network: the test's server
// is asked for nothing.
func TestClaudeCodeIsTakenOnlyAsPinned(t *testing.T) {
	r := newRig(t)
	const body = "#!/bin/sh\necho a stand-in for Claude Code\n"
	srv, release := claudeRelease(t, body)
	srv.Close()
	r.s.ClaudeCode = &release
	bin := ClaudeBinary(r.s.StateDir, release)
	sock := filepath.Join(t.TempDir(), "s")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.s.Serve(ctx, l)
	pass := func(req Request, bytes string) Response {
		t.Helper()
		conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		b, _ := json.Marshal(req)
		conn.Write(append(append(b, '\n'), bytes...))
		conn.CloseWrite()
		var resp Response
		if err := json.NewDecoder(conn).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	install := Request{Op: "install", Kind: ClaudeCode}
	check := Request{Op: "install", Kind: ClaudeCode, Value: "check"}
	if ClaudeInstalled(r.s.StateDir) {
		t.Fatal("it is there before anybody passed it")
	}
	if resp := pass(check, ""); !resp.OK || resp.Installed || resp.Program != "Claude Code 9.9.9" || resp.Release == nil || *resp.Release != release {
		t.Fatalf("asked whether it is installed: %+v", resp)
	}
	for what, c := range map[string][2]string{
		"nothing at all":             {"", "ended after 0 bytes"},
		"a program cut short":        {body[:len(body)-1], fmt.Sprintf("ended after %d bytes, and the pinned release has %d", len(body)-1, len(body))},
		"another program":            {strings.Replace(body, "echo", "evil", 1), "checksum does not match the pinned one"},
		"a program with one byte on": {"x" + body, "checksum does not match the pinned one"},
	} {
		if resp := pass(install, c[0]); resp.OK || !strings.Contains(resp.Error, "installing Claude Code 9.9.9 failed") || !strings.Contains(resp.Error, c[1]) {
			t.Errorf("passed %s: %+v", what, resp)
		}
		if left, _ := os.ReadDir(filepath.Dir(bin)); len(left) != 0 {
			t.Fatalf("passed %s, it kept %v", what, left)
		}
	}
	if resp := pass(Request{Op: "install", Kind: "opencode"}, body); resp.OK {
		t.Fatalf("asked to install something else: %+v", resp)
	}
	if resp := pass(install, body); !resp.OK || !resp.Installed {
		t.Fatalf("passed the pinned release: %+v", resp)
	}
	if fi, err := os.Stat(bin); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("the program: %v %v", fi, err)
	}
	if left, _ := os.ReadDir(filepath.Dir(bin)); len(left) != 1 || !ClaudeInstalled(r.s.StateDir) {
		t.Fatalf("beside the program: %v", left)
	}
	// A second is not needed, and changes nothing, whatever it is.
	if resp := pass(install, "something else"); !resp.OK {
		t.Fatalf("passed again: %+v", resp)
	}
	if b, _ := os.ReadFile(bin); string(b) != body {
		t.Fatalf("the program was replaced by %q", b)
	}
	if resp := pass(check, ""); !resp.OK || !resp.Installed {
		t.Fatalf("asked whether it is installed: %+v", resp)
	}
	// No release pinned, and no size to read to.
	for what, wrong := range map[string]pin.Release{"none": {}, "one with no size": {Version: "9.9.8", SHA256: release.SHA256}} {
		if _, err := InstallClaudeCode(r.s.StateDir, wrong, strings.NewReader(body)); err == nil {
			t.Errorf("with %s pinned, something was installed", what)
		}
	}
}

// The root service makes no connection of its own to any network, so that it
// works where SELinux does not let it, as on Fedora, and so that nothing on
// the network can reach the one program here that runs as root.
func TestTheRootServiceReachesNoNetwork(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 10 {
		t.Fatalf("the service's files: %v %v", files, err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			if p := imp.Path.Value; p == `"net/http"` || p == `"crypto/tls"` {
				t.Errorf("%s uses %s", f, p)
			}
		}
	}
}

// A Claude Code agent's box is given the pinned release read-only, and
// Claude Code's own folder from the agent's record, outside the home
// folder, with a link to it where Claude Code's folder usually is. Claude
// Code is kept to that folder, to its release and to a wrapped shell; its
// login is named as the secret its commands are kept from; and the agent
// is given the grant that lets it keep a login.
func TestAClaudeCodeAgentsBox(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := programRig(t)
	_, release := claudeRelease(t, "#!/bin/sh\nsleep 60\n")
	r.s.ClaudeCode = &release
	args := []string{"--continue"}
	if resp := r.do(t, Request{Op: "new", Agent: "cc", Folder: r.folder, Program: &Program{Kind: ClaudeCode, Args: args}}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if got := r.do(t, Request{Op: "grants", Agent: "cc"}).Grants; !slices.Equal(got, []string{"bind=" + r.folder, "claude-login=true"}) {
		t.Fatalf("its grants: %v", got)
	}
	// Not installed, it does not start, and the start says what to do.
	if resp := r.do(t, Request{Op: "start", Agent: "cc"}); resp.OK || !strings.Contains(resp.Error, "this machine has not got Claude Code 9.9.9") ||
		!strings.Contains(resp.Error, "setup --keep") {
		t.Fatalf("a start without Claude Code: %+v", resp)
	}
	installClaude(t, r, release, "#!/bin/sh\nsleep 60\n")
	if resp := r.do(t, Request{Op: "start", Agent: "cc"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	spec := r.e.running[name.Machine("cc")]
	bin := ClaudeBinary(r.s.StateDir, release)
	state := filepath.Join(r.s.agentDir("cc"), "claude")
	for _, want := range []box.Bind{{Source: bin, ReadOnly: true}, {Source: state, Target: box.Claude}} {
		if !slices.Contains(spec.Binds, want) {
			t.Errorf("the box is not given %+v", want)
		}
	}
	if fi, err := os.Stat(state); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("Claude Code's folder in the record: %v %v", fi, err)
	}
	made, _ := r.s.readAgent("cc")
	owner, _ := r.s.owner(*made)
	if to, err := os.Readlink(filepath.Join(spec.Root, owner.Home, ".claude")); err != nil || to != box.Claude {
		t.Errorf("the link in the home folder leads to %q (%v)", to, err)
	}
	rec := boxRecord(t, r, "cc")
	if rec.What != "Claude Code 9.9.9" || rec.Path != bin || !slices.Equal(rec.Args, append(box.ClaudeOptions(rec.Secrets), args...)) ||
		!slices.Equal(rec.Secrets, box.ClaudeSecrets()) || rec.Plugins != box.Claude || !slices.Equal(rec.SearchPath, []string{filepath.Dir(bin)}) {
		t.Fatalf("the box's record of its program: %+v", rec)
	}
	for _, e := range []string{"CLAUDE_CONFIG_DIR=" + box.Claude, "ANTHROPIC_CONFIG_DIR=" + box.ClaudeProfiles,
		"DISABLE_AUTOUPDATER=1", "DISABLE_UPDATES=1", "CLAUDE_CODE_NO_FLICKER=1"} {
		if !slices.Contains(rec.Env, e) {
			t.Errorf("no %s among %v", e, rec.Env)
		}
	}
	shell := ""
	for _, e := range rec.Env {
		if v, ok := strings.CutPrefix(e, "CLAUDE_CODE_SHELL="); ok {
			shell = v
		}
	}
	if !slices.Contains(rec.Env, "SHELL="+shell) || !slices.Contains(spec.Binds, box.Bind{Source: "/usr/bin/true", Target: shell, ReadOnly: true}) {
		t.Errorf("Claude Code's shell %q is not one the restricting program is mounted over", shell)
	}
	// The record is root's to write and everybody's to read, as the
	// wrapped shells need it.
	if fi, err := os.Stat(filepath.Join(r.s.RunDir, "boxes", "cc", "program", "program.json")); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("the box's record: %v %v", fi, err)
	}
	// The settings that nothing in the box can change are in the box's
	// own root folder, where Claude Code looks for them: its file tools
	// are refused secrets.txt, private/ and its own login, and the shell
	// and the folder of its login are pinned.
	var managed struct {
		Env         map[string]string `json:"env"`
		Permissions struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	b, err := os.ReadFile(filepath.Join(spec.Root, box.ClaudeManagedFile))
	if err != nil || json.Unmarshal(b, &managed) != nil {
		t.Fatalf("Claude Code's settings in the box's root: %v\n%s", err, b)
	}
	for _, want := range []string{"Read(//**/secrets.txt)", "Edit(//**/private/**)",
		"Read(/" + box.ClaudeLogin + ")", "Edit(/" + box.ClaudeLogin + ")", "Read(/" + box.ClaudeProfiles + "/**)"} {
		if !slices.Contains(managed.Permissions.Deny, want) {
			t.Errorf("no rule %s among %v", want, managed.Permissions.Deny)
		}
	}
	if managed.Env["CLAUDE_CODE_SHELL"] != shell || managed.Env["SHELL"] != shell || managed.Env["CLAUDE_CONFIG_DIR"] != box.Claude ||
		managed.Env["ANTHROPIC_CONFIG_DIR"] != box.ClaudeProfiles || managed.Env["DISABLE_UPDATES"] != "1" {
		t.Errorf("the variables pinned in Claude Code's settings: %v", managed.Env)
	}
	if fi, err := os.Stat(filepath.Join(spec.Root, box.ClaudeManagedFile)); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("Claude Code's settings: %v %v", fi, err)
	}
	if st := r.do(t, Request{Op: "status"}).Agents; len(st) != 1 || st[0].Program != "Claude Code 9.9.9 with --continue" {
		t.Fatalf("its status: %+v", st)
	}
	var onDisk struct {
		Program *Program `json:"program"`
		Port    int      `json:"port"`
	}
	b, _ = os.ReadFile(filepath.Join(r.s.agentDir("cc"), "agent.json"))
	if json.Unmarshal(b, &onDisk); onDisk.Program == nil || onDisk.Program.Kind != ClaudeCode || onDisk.Program.Path != "" {
		t.Fatalf("its record on disk: %s", b)
	}
}

// A Claude Code that is joined to Matrix has what an OpenCode agent has to
// speak with its owner there, and in its box the channel, the hooks and the
// token that they show; any other has none of it, whatever its options name.
func TestAClaudeCodeJoinedToMatrix(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, u, made := programRig(t)
	r.s.Config = &config.Config{Homeserver: "https://x.org", Owner: "@me:x.org"}
	u.whoami = `{"logged_in":true,"user_id":"@joined:x.org","owner":"@me:x.org"}`
	_, release := claudeRelease(t, "#!/bin/sh\nsleep 60\n")
	r.s.ClaudeCode = &release
	r.s.Supervisor = "/usr/lib/x/first"
	installClaude(t, r, release, "#!/bin/sh\nsleep 60\n")
	for _, c := range []struct {
		agent  string
		p      Program
		matrix bool
	}{
		{"alone", Program{Kind: ClaudeCode, Args: []string{"--channels", box.ClaudeChannel()}}, false},
		{"joined", Program{Kind: ClaudeCode, Args: []string{"--model", "opus"}, Matrix: true}, true},
	} {
		*made, u.calls = nil, nil
		folder := t.TempDir()
		r.must(t, Request{Op: "new", Agent: c.agent, Folder: folder, Program: &c.p})
		if (len(*made) == 2) != c.matrix {
			t.Errorf("%s: accounts made: %v", c.agent, *made)
		}
		if resp := r.do(t, Request{Op: "grant", Agent: c.agent, Kind: "room", Value: "!r:x.org"}); resp.OK != c.matrix {
			t.Errorf("%s: a room: %+v", c.agent, resp)
		}
		if resp := r.do(t, Request{Op: "grant", Agent: c.agent, Kind: "allow", Value: "shell:make test"}); resp.OK != c.matrix {
			t.Errorf("%s: a standing permission: %+v", c.agent, resp)
		}
		if resp := r.do(t, Request{Op: "model", Agent: c.agent, Value: "x"}); resp.OK {
			t.Errorf("%s has a model of ours", c.agent)
		}
		r.must(t, Request{Op: "start", Agent: c.agent})
		if ran := strings.Contains(fmt.Sprint(u.calls), name.Bridge()+"@"+c.agent); ran != c.matrix {
			t.Errorf("%s: the bridge started: %v", c.agent, u.calls)
		}
		spec := r.e.running[name.Machine(c.agent)]
		for path := range mustFiles(t) {
			if _, err := os.Stat(filepath.Join(spec.Root, path)); (err == nil) != c.matrix {
				t.Errorf("%s: %s: %v", c.agent, path, err)
			}
		}
		record := boxRecord(t, r, c.agent)
		if got := slices.Contains(record.Args, "--channels="+box.ClaudeChannel()); got != c.matrix || (record.Conversations != "") != c.matrix {
			t.Errorf("%s runs %v, and goes on from %q", c.agent, record.Args, record.Conversations)
		}
		token, err := os.ReadFile(filepath.Join(r.s.RunDir, "boxes", c.agent, filepath.Base(box.Program), filepath.Base(box.ChannelToken)))
		if (err == nil && len(token) == 65) != c.matrix {
			t.Errorf("%s: the token: %v, %d bytes", c.agent, err, len(token))
		}
		st := r.must(t, Request{Op: "status"})
		for _, a := range st.Agents {
			if a.Name == c.agent && (a.Matrix != c.matrix || a.Program == "") {
				t.Errorf("the status: %+v", a)
			}
		}
		if !c.matrix {
			continue
		}
		env, err := os.ReadFile(filepath.Join(r.s.agentDir(c.agent), "bridge.env"))
		if err != nil || !strings.Contains(string(env), "BRIDGE_CLAUDE_SOCKET=") || strings.Contains(string(env), "BRIDGE_OPENCODE") {
			t.Errorf("the bridge's settings: %v\n%s", err, env)
		}
		// Changing its options leaves it where it is.
		r.must(t, Request{Op: "program", Agent: c.agent, Program: &Program{Kind: ClaudeCode}})
		if a, _ := r.s.readAgent(c.agent); !a.Program.Matrix {
			t.Error("new options took it out of Matrix")
		}
	}
	// One that was alone can be joined later, and a program of the owner's
	// never.
	r.must(t, Request{Op: "program", Agent: "alone", Program: &Program{Kind: ClaudeCode, Matrix: true}})
	if a, _ := r.s.readAgent("alone"); !a.inMatrix() {
		t.Error("it was not joined")
	}
	if resp := r.do(t, Request{Op: "new", Agent: "own", Folder: t.TempDir(), Program: &Program{Kind: OwnProgram, Path: "/bin/sh", Matrix: true}}); resp.OK {
		t.Error("a program of the owner's was joined")
	}
}

func mustFiles(t *testing.T) map[string][]byte {
	t.Helper()
	files, err := box.ClaudeChannelFiles([]string{"/usr/lib/x/first", "channel"})
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	return files
}

// Claude Code's login is a grant. With it, the login the owner makes in
// the box is kept from start to start, and the box's view says so without
// showing it; revoked, the login is deleted at once, and the owner is told
// that a Claude Code that is running goes on until it is restarted; and
// without the grant a login left in the record does not survive a start.
// The root service opens nothing in the folder, which the box writes.
func TestClaudeCodesLoginIsAGrant(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := programRig(t)
	_, release := claudeRelease(t, "#!/bin/sh\nsleep 60\n")
	r.s.ClaudeCode = &release
	r.do(t, Request{Op: "new", Agent: "cc", Folder: r.folder, Program: &Program{Kind: ClaudeCode}})
	installClaude(t, r, release, "#!/bin/sh\nsleep 60\n")
	state := filepath.Join(r.s.agentDir("cc"), "claude")
	view := filepath.Join(r.s.RunDir, "boxes", "cc", "secrets", ViewFile)
	login := filepath.Join(state, ".credentials.json")
	const secret = "made-up-login-51d2"
	logIn := func() {
		t.Helper()
		if err := os.WriteFile(login, []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Join(state, "anthropic", "credentials"), 0o700)
		os.WriteFile(filepath.Join(state, "anthropic", "credentials", "default.json"), []byte(secret), 0o600)
		os.WriteFile(filepath.Join(state, "settings.json"), []byte("{}"), 0o600)
	}
	restart := func() {
		t.Helper()
		r.do(t, Request{Op: "stop", Agent: "cc"})
		if resp := r.do(t, Request{Op: "start", Agent: "cc"}); !resp.OK {
			t.Fatal(resp.Error)
		}
	}
	shown := func() string { b, _ := os.ReadFile(view); return string(b) }

	restart()
	if v := shown(); !strings.Contains(v, "claude-login=true") || !strings.Contains(v, "missing") || !strings.Contains(v, "no login yet") {
		t.Fatalf("before a login, the box's view:\n%s", v)
	}
	logIn()
	restart()
	if b, _ := os.ReadFile(login); string(b) != secret {
		t.Fatal("with the grant, the login did not survive a start")
	}
	if v := shown(); !strings.Contains(v, "logged in") || strings.Contains(v, secret) {
		t.Fatalf("after a login, the box's view:\n%s", v)
	}
	// Revoked while it runs: deleted at once, and the owner is told the rest.
	resp := r.do(t, Request{Op: "revoke", Agent: "cc", Kind: "claude-login", Value: "true"})
	if !resp.OK || !resp.Changed || resp.Live || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "restart cc") {
		t.Fatalf("revoking it: %+v", resp)
	}
	for _, gone := range []string{login, filepath.Join(state, "anthropic")} {
		if _, err := os.Lstat(gone); err == nil {
			t.Errorf("%s is left after the revoke", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "settings.json")); err != nil {
		t.Error("the revoke took Claude Code's settings too")
	}
	// A login made without the grant does not survive the next start.
	logIn()
	restart()
	if _, err := os.Lstat(login); err == nil {
		t.Fatal("without the grant, a login survived a start")
	}
	if strings.Contains(shown(), "claude-login") {
		t.Fatalf("the box's view still has the grant:\n%s", shown())
	}
	// What the box puts in the login's place is removed as it stands, and
	// never followed: a link there does not lead root to the owner's file.
	precious := filepath.Join(t.TempDir(), "precious")
	os.WriteFile(precious, []byte("keep"), 0o600)
	os.Symlink(precious, login)
	os.Symlink(filepath.Dir(precious), filepath.Join(state, "anthropic"))
	restart()
	if b, err := os.ReadFile(precious); err != nil || string(b) != "keep" {
		t.Fatalf("a link in the login's place was followed: %q %v", b, err)
	}
	if _, err := os.Lstat(login); err == nil {
		t.Error("the link was left in the login's place")
	}
	// Granted again, at once: a login made from now on is kept.
	if resp := r.do(t, Request{Op: "grant", Agent: "cc", Kind: "claude-login", Value: "true"}); !resp.OK || !resp.Live {
		t.Fatalf("granting it again: %+v", resp)
	}
	logIn()
	restart()
	if _, err := os.Lstat(login); err != nil {
		t.Fatal("granted again, the login did not survive a start")
	}
}

// What the root service writes for the box's shells to load, the
// supervisor reads back as it was, so that a program started without a
// shell is given the same variables.
func TestTheSupervisorReadsWhatTheShellsLoad(t *testing.T) {
	values := []string{"plain", "it's", "two\nlines", "'", "''", " spaced ", "ends'", `back\slash`, `$HOME "quoted"`, ""}
	var text strings.Builder
	text.WriteString("# a comment, as the file begins with\n")
	var want []string
	for i, v := range values {
		k := "V" + string(rune('A'+i))
		text.WriteString("export " + k + "=" + shellQuote(v) + "\n")
		want = append(want, k+"="+v)
	}
	got, err := box.ParseEnv(text.String())
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("read back %q (%v), want %q", got, err, want)
	}
}

// An export cannot carry an agent that runs a program of its own: it is
// refused in words that say so, the program goes on running, and the agent
// is not marked as moved.
func TestAnAgentWithAProgramIsNotExported(t *testing.T) {
	r, _, _ := programRig(t)
	_, release := claudeRelease(t, "#!/bin/sh\nsleep 60\n")
	r.s.ClaudeCode = &release
	installClaude(t, r, release, "#!/bin/sh\nsleep 60\n")
	for agent, p := range map[string]*Program{
		"job": {Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"1"}},
		"cc":  {Kind: ClaudeCode},
	} {
		r.do(t, Request{Op: "new", Agent: agent, Folder: r.folder, Program: p})
		if resp := r.do(t, Request{Op: "start", Agent: agent}); !resp.OK {
			t.Fatalf("%s did not start: %+v", agent, resp)
		}
		resp := r.do(t, Request{Op: "export", Kind: "begin", Agent: agent})
		if resp.OK || !strings.Contains(resp.Error, "an export cannot carry such an agent yet") {
			t.Errorf("%s: %+v", agent, resp)
		}
		if a, err := r.s.readAgent(agent); err != nil || a.Moved != nil {
			t.Errorf("%s was marked as moved, or cannot be read: %v", agent, err)
		}
		if running, _ := r.s.Engine.Running(context.Background(), name.Machine(agent)); !running {
			t.Errorf("%s was stopped by an export that was refused", agent)
		}
	}
}
