package rootd

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"smith/internal/config"
	"smith/internal/grants"
	"smith/internal/pin"
)

// lookRig is a machine with three agents, ready to start: alice, which runs
// OpenCode and has logged in; cc, which runs Claude Code and has kept a
// login; and job, which runs a program of the owner's.
func lookRig(t *testing.T) (r *rig, u *fakeUnits, accounts *[]string) {
	t.Helper()
	r, u, accounts = programRig(t)
	r.s.Accounts = watchedAccounts{asked: accounts}
	withHome(t, r)
	u.whoami = `{"logged_in":true,"owner":"@o:example.org"}`
	r.s.DevDir, r.s.Standing = t.TempDir(), filepath.Join(t.TempDir(), "no-standing-instructions")
	for _, n := range []string{"nvidiactl", "nvidia0"} {
		os.WriteFile(filepath.Join(r.s.DevDir, n), nil, 0o666)
	}
	release := pin.Release{Version: "9.9.9", Size: 1, SHA256: strings.Repeat("0", 64)}
	r.s.ClaudeCode = &release
	r.s.Config.Judge = config.Judge{Endpoint: "http://192.0.2.7:4000/v1", Model: "small"}
	bin := ClaudeBinary(r.s.StateDir, release)
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	r.must(t, Request{Op: "new", Agent: "alice", Folder: r.folder})
	r.must(t, Request{Op: "account", Kind: "set", Agent: "alice", Value: "@agent.alice:example.org"})
	r.must(t, Request{Op: "new", Agent: "cc", Folder: t.TempDir(), Program: &Program{Kind: ClaudeCode}})
	r.must(t, Request{Op: "new", Agent: "job", Folder: t.TempDir(), Program: &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"60"}}})
	for path, text := range map[string]string{
		filepath.Join(r.s.agentDir("alice"), "keyholder", "version"):             "1\n",
		filepath.Join(r.s.agentDir("alice"), "opencode", "data", "opencode.db"):  "the conversation",
		filepath.Join(r.s.claudeDir("cc"), ".credentials.json"):                  `{"a":"login"}`,
		filepath.Join(r.folder, "secret.env"):                                    "KEY=1\n",
		filepath.Join(r.folder, "within", "notes"):                               "notes\n",
		filepath.Join(r.s.agentDir("alice"), "bridge", "bridge-state.json"):      "{}",
		filepath.Join(r.s.agentDir("alice"), "keyholder", "suspended.json"):      `{"!r:example.org":{"changes":"somebody joined","digest":"abc"}}`,
		filepath.Join(r.s.StateDir, "agents", "cut-short", beingMade):            "",
		filepath.Join(r.s.StateDir, "agents", "cut-short", "grants"):             "",
		filepath.Join(r.s.StateDir, "claude-code", "8.8.8", "of-no-consequence"): "",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return r, u, accounts
}

// tree is everything beneath some folders: each path with its kind, its
// mode, when it was last changed, and what is in it.
func tree(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
			if os.IsPermission(err) {
				return nil // a folder that no one may list
			}
			if err != nil {
				return err
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			what := fmt.Sprintf("%v %v", fi.Mode(), fi.ModTime())
			if fi.Mode().IsRegular() {
				b, err := os.ReadFile(path)
				if err != nil && !os.IsPermission(err) {
					return err
				}
				sum := sha256.Sum256(b)
				what += " " + hex.EncodeToString(sum[:])
			}
			out[path] = what
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// changedIn names what differs between two readings of the same folders.
func changedIn(before, after map[string]string) []string {
	var out []string
	for p, was := range before {
		if now, ok := after[p]; !ok {
			out = append(out, p+" is gone")
		} else if now != was {
			out = append(out, p+" was changed")
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			out = append(out, p+" was made")
		}
	}
	slices.Sort(out)
	return out
}

// everything is what a request could change on the rig's machine: the
// files, the boxes, the accounts, and what systemd was asked beyond how
// things stand.
func (r *rig) everything(t *testing.T, u *fakeUnits, accounts *[]string) func() []string {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	o, err := r.s.OwnerAccount(me.Username)
	if err != nil {
		t.Fatal(err)
	}
	dirs := []string{r.s.StateDir, r.s.RunDir, r.folder, o.HomeDir, r.s.DevDir}
	files := tree(t, dirs...)
	r.e.mu.Lock()
	boxes, binds := len(r.e.running), len(r.e.binds)
	r.e.mu.Unlock()
	u.mu.Lock()
	calls := len(u.calls)
	u.mu.Unlock()
	made := len(*accounts)
	return func() []string {
		out := changedIn(files, tree(t, dirs...))
		if n := len(r.e.running); n != boxes {
			out = append(out, fmt.Sprintf("%d boxes run, where %d did", n, boxes))
		}
		for _, b := range r.e.binds[binds:] {
			out = append(out, "a box was given or lost "+b)
		}
		for _, a := range (*accounts)[made:] {
			out = append(out, "an account: "+a)
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		for _, c := range u.calls[calls:] {
			if !strings.HasPrefix(c, "systemctl is-active ") && !strings.HasPrefix(c, "systemctl is-enabled ") {
				out = append(out, "a program was run: "+c)
			}
		}
		return out
	}
}

// watchedAccounts makes and removes no accounts, and notes what it is asked.
type watchedAccounts struct {
	fakeAccounts
	asked *[]string
}

func (w watchedAccounts) Create(_ context.Context, u string) error {
	*w.asked = append(*w.asked, "made "+u)
	return nil
}

func (w watchedAccounts) Remove(_ context.Context, u string) error {
	*w.asked = append(*w.asked, "removed "+u)
	return nil
}

// keyholderSays sends a key holder request as a command does, and returns
// all that comes back.
func (r *rig) keyholderSays(t *testing.T, q Request) string {
	t.Helper()
	here, there := net.Pipe()
	go func() {
		r.s.streamKeyholder(context.Background(), there, bufio.NewReader(strings.NewReader("")), q)
		there.Close()
	}()
	b, err := io.ReadAll(here)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// lookCase is a request that is looked at, and then made.
type lookCase struct {
	name  string
	first []Request // made before, to set the scene
	q     Request
	// after is what the command has looked at before this request, which for
	// the request itself is made.
	after []Request
	look  Look
	// same says that the request changes nothing when it is made, either.
	same bool
	// says is a part of what the look answers.
	says string
}

func lookCases(r *rig) []lookCase {
	start := Request{Op: "start", Agent: "alice"}
	grant := func(agent, kind, value string) Request {
		return Request{Op: "grant", Agent: agent, Kind: kind, Value: value}
	}
	revoke := func(agent, kind, value string) Request {
		return Request{Op: "revoke", Agent: agent, Kind: kind, Value: value}
	}
	judged := Request{Op: "judge", Agent: "alice", Value: JudgeRecord}
	archive := strings.Repeat("ab", 32)
	cases := []lookCase{
		{name: "version", q: Request{Op: "version"}, same: true},
		{name: "status", q: Request{Op: "status"}, same: true},
		{name: "requests", q: Request{Op: "requests"}, same: true},
		{name: "invited", q: Request{Op: "invited", Agent: "alice"}, same: true},
		{name: "changes", q: Request{Op: "changes", Agent: "alice"}, same: true},
		{name: "grants", q: Request{Op: "grants", Agent: "alice"}, same: true},
		{name: "new, OpenCode", q: Request{Op: "new", Agent: "bob", Folder: r.folder, Model: "team-a/devstral"}, says: "make the record of bob, which works in " + r.folder + " with the model team-a/devstral"},
		{name: "new, Claude Code", q: Request{Op: "new", Agent: "bob", Folder: r.folder, Program: &Program{Kind: ClaudeCode}}, says: "grant bob claude-login=true"},
		{name: "new, after an import cut short", q: Request{Op: "new", Agent: "cut-short", Folder: r.folder}, says: "clear away what an import of cut-short that was cut short has left"},
		{name: "start", q: start, says: "start the key holder and the bridge of alice"},
		{name: "start, Claude Code", q: Request{Op: "start", Agent: "cc"}, says: "start the box of cc"},
		{name: "start, Claude Code without its grant", first: []Request{revoke("cc", "claude-login", "true")}, q: Request{Op: "start", Agent: "cc"}},
		{name: "start, with an export under way", first: []Request{{Op: "export", Kind: "begin", Agent: "alice"}}, q: start, says: "end an export of alice that is under way"},
		{name: "start, half of a restart", first: []Request{start}, after: []Request{{Op: "stop", Agent: "alice"}}, look: Look{Stopped: true}, q: start, says: "start the box of alice"},
		{name: "stop", first: []Request{start}, q: Request{Op: "stop", Agent: "alice"}, says: "stop the box of alice, and every process in it"},
		{name: "model", q: Request{Op: "model", Agent: "alice", Value: "team-a/gemma"}, says: "have alice use the model team-a/gemma from its next start, where it uses m now"},
		{name: "model, asked", q: Request{Op: "model", Agent: "alice"}, same: true},
		{name: "pin", q: Request{Op: "pin", Agent: "alice", Kind: OpenRouter, Value: "coreweave"}, says: "pin the model of alice to coreweave, through OpenRouter"},
		{name: "pin off", first: []Request{{Op: "pin", Agent: "alice", Kind: OpenRouter, Value: "coreweave"}}, q: Request{Op: "pin", Agent: "alice", Kind: "off"}, says: "end the pin of the model of alice"},
		{name: "program", q: Request{Op: "program", Agent: "job", Program: &Program{Kind: OwnProgram, Path: "/usr/bin/sleep", Args: []string{"90"}}}, says: "have the box of job run the program /usr/bin/sleep with 90 from its next start"},
		{name: "judge", q: judged, says: "have a judge record what it would have decided about each request of alice, from its next start"},
		{name: "judge, asked", first: []Request{judged}, q: Request{Op: "judge", Agent: "alice"}, same: true},
		{name: "judge, again", first: []Request{judged}, q: judged, same: true},
		{name: "judge off", first: []Request{judged}, q: Request{Op: "judge", Agent: "alice", Value: "off"}, says: "have no judge record the requests of alice, from its next start"},
		{name: "start, with a judge", first: []Request{judged}, q: start, says: "start the judge of alice, which records what it would have decided"},
		{name: "stop, with a judge", first: []Request{judged, start}, q: Request{Op: "stop", Agent: "alice"}, says: "stop the box of alice"},
		{name: "remove, with a judge", first: []Request{judged, start, {Op: "stop", Agent: "alice"}}, q: Request{Op: "remove", Agent: "alice"}, says: "the bridge and the judge of alice run as"},
		{name: "start, with a shared room", first: []Request{grant("alice", "shared-room", "!shared:example.org")}, q: start, says: "start the box of alice"},
		{name: "remove, with a shared room", first: []Request{grant("alice", "shared-room", "!shared:example.org")}, q: Request{Op: "remove", Agent: "alice"}, says: "take alice off the lists of the agents that it shares a room with"},
		{name: "enable", q: Request{Op: "enable", Agent: "alice"}, says: "have alice start when this machine does"},
		{name: "disable", q: Request{Op: "disable", Agent: "alice"}, says: "no longer have alice start when this machine does"},
		{name: "remove", q: Request{Op: "remove", Agent: "alice"}, says: "delete the record of alice"},
		{name: "account", q: Request{Op: "account", Kind: "set", Agent: "alice", Value: "@other:example.org"}, says: "record that the Matrix account of alice is @other:example.org"},
		{name: "account, asked", q: Request{Op: "account", Kind: "check", Agent: "alice", Value: "@other:example.org"}, same: true},
		{name: "accept", q: Request{Op: "accept", Agent: "alice", Value: "abc"}, says: "accept the change to the room \"!r:example.org\", so that alice acts there again"},
		{name: "export, its beginning", q: Request{Op: "export", Kind: "begin", Agent: "alice", Move: &Move{File: "/nowhere/alice.tar.gz"}}},
		{name: "export, undone", first: []Request{{Op: "export", Kind: "begin", Agent: "alice"}}, q: Request{Op: "export", Kind: "undo", Agent: "alice"}, same: true},
		{name: "import", q: Request{Op: "import", Kind: "begin", Agent: "bob", Folder: r.folder, Model: "m", Move: &Move{Sum: archive, Grants: []string{"token=forge"}}}, says: "make the record of bob"},
		{name: "import, its end", first: []Request{{Op: "import", Kind: "begin", Agent: "bob", Folder: r.folder, Model: "m", Move: &Move{Sum: archive}}},
			q: Request{Op: "import", Kind: "finish", Agent: "bob", Move: &Move{Sum: archive}}, says: "mark the import of bob as finished"},
	}
	// Every kind of grant, given to a running agent and to a stopped one,
	// and taken from each.
	values := map[string]string{"bind": r.s.DevDir + ":ro", "shared-room": "!shared:example.org", "token": "forge", "env": "API=token:forge", "ssh-key": "forge",
		"room": "!new:example.org", "allow": "shell:make *", "aws": "work", "gcp": "deploy", "gh": "true", "glab": "true", "memory": "4G", "cpus": "2", "sign": "yes",
		"hide": filepath.Join(r.folder, "secret.env"), "gpu": "true", "wayland": "true", "perf": "true", "claude-login": "true"}
	for _, kind := range grants.Kinds {
		agent, value := "alice", values[kind]
		var scene []Request
		if kind == "claude-login" {
			agent, scene = "cc", []Request{revoke("cc", kind, value)}
		}
		up := Request{Op: "start", Agent: agent}
		give, take := grant(agent, kind, value), revoke(agent, kind, value)
		cases = append(cases,
			lookCase{name: "grant " + kind, first: scene, q: give, says: "grant " + agent + " " + kind + "="},
			lookCase{name: "grant " + kind + ", running", first: append(slices.Clone(scene), up), q: give, says: "grant " + agent + " " + kind + "="},
			lookCase{name: "grant " + kind + ", again", first: append(slices.Clone(scene), give), q: give, same: true},
			lookCase{name: "revoke " + kind, first: append(slices.Clone(scene), give), q: take, says: "take " + kind + "="},
			lookCase{name: "revoke " + kind + ", running", first: append(slices.Clone(scene), give, up), q: take, says: "take " + kind + "="})
	}
	return append(cases,
		lookCase{name: "grant a limit in place of another", first: []Request{grant("alice", "memory", "8G")}, q: grant("alice", "memory", "4G"),
			says: "take memory=8G from alice, which memory=4G replaces"},
		lookCase{name: "grant env, a Claude Code that runs", first: []Request{{Op: "start", Agent: "cc"}}, q: grant("cc", "env", "API=token:forge")},
		lookCase{name: "grant a token that is not there, running", first: []Request{start}, q: grant("alice", "token", "nowhere")},
		lookCase{name: "hide a file of a folder granted before it", after: []Request{grant("alice", "bind", r.s.DevDir)},
			look: Look{Changes: []string{"+bind=" + r.s.DevDir}}, q: grant("alice", "hide", filepath.Join(r.s.DevDir, "nvidia0"))},
		lookCase{name: "the grants after changes", after: []Request{grant("alice", "memory", "4G"), revoke("alice", "bind", r.folder)},
			look: Look{Changes: []string{"+memory=8G", "+memory=4G", "-bind=" + r.folder}}, q: Request{Op: "grants", Agent: "alice"}, same: true})
}

// A request that is only looked at changes nothing: no file, no box, no
// account, and nothing of systemd's. It is refused, warned of and answered
// as the same request is when it is then made, which for all but the
// requests that only ask does change something.
func TestALookChangesNothingAndForetellsTheDeed(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	seen := map[string]bool{"install": true, "pass-on": true} // each has a test of its own
	scene, _, _ := lookRig(t)
	for i, c := range lookCases(scene) {
		seen[c.q.Op] = true
		t.Run(c.name, func(t *testing.T) {
			r, u, accounts := lookRig(t)
			c := lookCases(r)[i]
			for _, q := range c.first {
				r.must(t, q)
			}
			// Written read-only for the bridge, it can be written again only
			// by root, as the root service is outside tests.
			os.Remove(r.s.BridgePassword("alice"))
			changes := r.everything(t, u, accounts)
			look := c.look
			q := c.q
			q.Look = &look
			foretold := r.must(t, q)
			if got := changes(); len(got) > 0 {
				t.Fatalf("a look changed the machine:\n%s", strings.Join(got, "\n"))
			}
			if !c.same && c.q.Kind != "begin" && len(foretold.Would) == 0 || c.same && len(foretold.Would) > 0 {
				t.Errorf("it would do %q", foretold.Would)
			}
			if c.says != "" && !strings.Contains(strings.Join(foretold.Would, "\n"), c.says) {
				t.Errorf("it does not say %q, but %q", c.says, foretold.Would)
			}
			for _, q := range c.after {
				r.must(t, q)
			}
			os.Remove(r.s.BridgePassword("alice"))
			changes = r.everything(t, u, accounts)
			made := r.must(t, c.q)
			if got := changes(); len(got) == 0 != c.same {
				t.Errorf("made, the request changed %q", got)
			}
			if made.Changed != foretold.Changed || made.Live != foretold.Live || !slices.Equal(made.Warnings, foretold.Warnings) || !slices.Equal(made.Grants, foretold.Grants) {
				t.Errorf("the look answered\n%+v\nand the deed\n%+v", foretold, made)
			}
			if len(made.Would) > 0 {
				t.Errorf("a request that was made says what it would do: %q", made.Would)
			}
		})
	}
	for _, op := range requestsHandled(t) {
		if !seen[op] {
			t.Errorf("no look at the request %q is tested here", op)
		}
		if !slices.Contains(looked, op) {
			t.Errorf("the request %q cannot be asked only what it would do", op)
		}
	}
}

// requestsHandled are the requests that the root service answers, read from
// its own code.
func requestsHandled(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "rootd.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	ast.Inspect(f, func(n ast.Node) bool {
		if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name != "handle" {
			return false
		}
		sw, ok := n.(*ast.SwitchStmt)
		if !ok || sw.Tag == nil {
			return true
		}
		if sel, ok := sw.Tag.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Op" {
			return true
		}
		for _, s := range sw.Body.List {
			for _, e := range s.(*ast.CaseClause).List {
				if lit, ok := e.(*ast.BasicLit); ok {
					op, _ := strconv.Unquote(lit.Value)
					ops = append(ops, op)
				}
			}
		}
		return true
	})
	if len(ops) < 20 {
		t.Fatalf("only %d requests were found in the code: %q", len(ops), ops)
	}
	return ops
}

// A look is refused for what the request would be refused for, in the same
// words; a request that the service has not been taught to look at is
// refused, and not made.
func TestALookIsRefusedAsTheDeedIs(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, u, accounts := lookRig(t)
	r.must(t, Request{Op: "new", Agent: "half-made", Folder: r.folder})
	u.whoami = `{"logged_in":false}`
	for _, q := range []Request{
		{Op: "new", Agent: "alice", Folder: r.folder},
		{Op: "new", Agent: "Bad Name", Folder: r.folder},
		{Op: "new", Agent: "bob", Folder: "/nowhere-at-all"},
		{Op: "start", Agent: "nobody"},
		{Op: "start", Agent: "half-made"},
		{Op: "model", Agent: "alice", Value: "not a model"},
		{Op: "model", Agent: "job", Value: "m"},
		{Op: "pin", Agent: "alice", Kind: "nobody", Value: "x"},
		{Op: "grant", Agent: "alice", Kind: "bind", Value: "/nowhere-at-all"},
		{Op: "grant", Agent: "alice", Kind: "hide", Value: "/etc/passwd"},
		{Op: "grant", Agent: "job", Kind: "room", Value: "!r:example.org"},
		{Op: "export", Kind: "begin", Agent: "job"},
		{Op: "import", Kind: "begin", Agent: "alice", Folder: r.folder, Move: &Move{Sum: strings.Repeat("ab", 32)}},
		{Op: "accept", Agent: "alice", Value: "another"},
	} {
		changes := r.everything(t, u, accounts)
		look := q
		look.Look = &Look{}
		foretold := r.do(t, look)
		if got := changes(); len(got) > 0 {
			t.Errorf("%+v: a look changed the machine: %q", q, got)
		}
		if made := r.do(t, q); made.OK || foretold.OK || made.Error != foretold.Error {
			t.Errorf("%+v: the look answered %q and the deed %q", q, foretold.Error, made.Error)
		}
	}
	changes := r.everything(t, u, accounts)
	if resp := r.do(t, Request{Op: "something-new", Agent: "alice", Look: &Look{}}); resp.OK || !strings.Contains(resp.Error, "cannot be asked only what it would do; nothing was done") {
		t.Errorf("a request that is not known: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "install", Kind: ClaudeCode, Look: &Look{}}); resp.OK || !strings.Contains(resp.Error, "nothing was done") {
		t.Errorf("an install: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "install", Kind: ClaudeCode, Value: "check", Look: &Look{}}); !resp.OK || !resp.Installed {
		t.Errorf("what is installed: %+v", resp)
	}
	if got := changes(); len(got) > 0 {
		t.Errorf("a look changed the machine: %q", got)
	}
	for _, g := range grants.Kinds {
		if !slices.ContainsFunc(lookCases(r), func(c lookCase) bool { return c.name == "grant "+g }) {
			t.Errorf("no look at a grant of the kind %s is tested", g)
		}
	}
}

// What a start would do of its own accord is said before it does it: an
// agent whose port another program has taken gets another; one with the
// grant sign gets a key; a login of Claude Code's whose grant is gone is
// deleted; and what the grants name and is not there is warned of.
func TestALookAtAStartSaysWhatElseItDoes(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, u, accounts := lookRig(t)
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "sign", Value: "yes"})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "token", Value: "nowhere"})
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "ssh-key", Value: "nowhere"})
	a, _ := r.s.readAgent("alice")
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(a.Port))
	if err != nil {
		t.Skipf("the agent's port is taken already: %v", err)
	}
	defer l.Close()
	rec := r.s.record("cc")
	rec.Change(false, grants.Grant{Kind: "claude-login", Value: "true"}, "the test, which leaves the login")
	changes := r.everything(t, u, accounts)
	alice := r.must(t, Request{Op: "start", Agent: "alice", Look: &Look{}})
	cc := r.must(t, Request{Op: "start", Agent: "cc", Look: &Look{}})
	if got := changes(); len(got) > 0 {
		t.Fatalf("a look changed the machine: %q", got)
	}
	said := strings.Join(slices.Concat(alice.Would, alice.Warnings, cc.Would, cc.Warnings), "\n")
	for _, want := range []string{"give alice another port, since another program on this machine listens on port " + strconv.Itoa(a.Port),
		"make alice a key of its own for signing commits", "token=nowhere is not given", "the ssh key nowhere has no public key file",
		"delete the login that the Claude Code of cc has kept, since the grant claude-login is gone"} {
		if !strings.Contains(said, want) {
			t.Errorf("it does not say %q:\n%s", want, said)
		}
	}
	// Of an agent that has logged in and never run, it is not known whether
	// it has compared emoji, and that is said.
	os.Remove(filepath.Join(r.s.agentDir("alice"), "keyholder", "version"))
	if resp := r.must(t, Request{Op: "start", Agent: "alice", Look: &Look{}}); !strings.Contains(strings.Join(resp.Warnings, "\n"), "knows whether it has compared emoji with you") {
		t.Errorf("an agent that has never run: %+v", resp)
	}
	if resp := r.must(t, Request{Op: "start", Agent: "alice", Look: &Look{Ready: true}}); strings.Contains(strings.Join(resp.Warnings, "\n"), "compared emoji") {
		t.Errorf("an agent taken as ready: %+v", resp)
	}
}

// Handing the owner's identity on, and asking a key holder who it is, run
// no key holder in a look: even to answer, it writes in its store.
func TestALookRunsNoKeyHolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, u, accounts := lookRig(t)
	r.must(t, Request{Op: "new", Agent: "bob", Folder: r.folder})
	look := Request{Op: "pass-on", Agent: "bob", Value: "alice", Look: &Look{}}
	if resp := r.do(t, look); resp.OK || !strings.Contains(resp.Error, "bob is not logged in to Matrix yet") {
		t.Errorf("an agent that has not logged in: %+v", resp)
	}
	r.must(t, Request{Op: "account", Kind: "set", Agent: "bob", Value: "@agent.bob:example.org"})
	changes := r.everything(t, u, accounts)
	if resp := r.must(t, look); !slices.Equal(resp.Would, []string{"have bob take your identity from alice, unless it trusts that one already"}) {
		t.Errorf("handing on: %+v", resp)
	}
	for agent, want := range map[string]string{
		"alice": `"logged_in":true,"owner":"@o:example.org","user_id":"@agent.alice:example.org"`,
		"bob":   `"logged_in":true,"user_id":"@agent.bob:example.org"`,
	} {
		got := r.keyholderSays(t, Request{Op: "keyholder", Agent: agent, Args: []string{"whoami"}, Look: &Look{}})
		if !strings.Contains(got, want) || !strings.Contains(got, `"code":0`) {
			t.Errorf("who %s is: %s", agent, got)
		}
	}
	for _, args := range [][]string{{"logout"}, {"login", "@a:example.org", "a device"}, {}} {
		if got := r.keyholderSays(t, Request{Op: "keyholder", Agent: "alice", Args: args, Look: &Look{}}); !strings.Contains(got, "nothing was done") {
			t.Errorf("%v: %s", args, got)
		}
	}
	if got := changes(); len(got) > 0 {
		t.Errorf("a look changed the machine: %q", got)
	}
}
