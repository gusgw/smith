package rootd

import (
	"bufio"
	"context"
	"encoding/json"
	"maps"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"smith/internal/config"
	"smith/internal/name"
)

const sum = "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"

// moveRig is a rig with an agent that has logged in to Matrix, as one that
// can move has.
func moveRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.s.Config = &config.Config{Owner: "@owner:example.org", Model: config.Model{Name: "default-model"}}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if resp := r.do(t, Request{Op: "account", Kind: "set", Agent: "alice", Value: "@agent.alice:example.org"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	return r
}

// export runs an export of alice to its end, and returns what its
// beginning gave.
func (r *rig) export(t *testing.T, file string) *Export {
	t.Helper()
	begin := r.do(t, Request{Op: "export", Kind: "begin", Agent: "alice", Move: &Move{File: file}})
	if !begin.OK || begin.Export == nil {
		t.Fatalf("the export did not begin: %+v", begin)
	}
	end := r.do(t, Request{Op: "export", Kind: "finish", Agent: "alice", Move: &Move{File: file, Sum: sum, Pass: begin.Export.Pass}})
	if !end.OK || !end.Changed {
		t.Fatalf("the export did not finish: %+v", end)
	}
	return begin.Export
}

// An export gives the agent's record, its grants and the bridge's record,
// and marks the agent as moved once the archive is written. The mark holds
// against a start, against a start at boot, which is the same request from
// root, and against making an agent of the same name; each says what to
// do. Undone, the agent starts again.
func TestAnExportedAgentIsNotStartedAgain(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := moveRig(t)
	r.s.Now = func() time.Time { return time.Date(2026, 12, 25, 14, 2, 0, 0, time.Local) }
	r.do(t, Request{Op: "grant", Agent: "alice", Kind: "token", Value: "search-api"})
	r.do(t, Request{Op: "model", Agent: "alice", Value: "team-a/devstral"})
	bridge := filepath.Join(r.s.agentDir("alice"), "bridge")
	os.MkdirAll(bridge, 0o700)
	os.WriteFile(filepath.Join(bridge, "bridge-state.json"), []byte(`{"settled":"msg_1"}`), 0o600)
	os.WriteFile(filepath.Join(bridge, "requests.jsonl"), []byte(`{"code":"KD"}`+"\n"), 0o600)
	file := filepath.Join(t.TempDir(), "alice.tar.gz")

	// A running agent is not exported.
	r.do(t, Request{Op: "start", Agent: "alice"})
	if resp := r.do(t, Request{Op: "export", Kind: "begin", Agent: "alice"}); resp.OK || !strings.Contains(resp.Error, "is running; stop it first") {
		t.Fatalf("a running agent: %+v", resp)
	}
	r.do(t, Request{Op: "stop", Agent: "alice"})

	ex := r.export(t, file)
	if ex.Agent.Name != "alice" || ex.Agent.Folder != r.folder || ex.Agent.Account != "@agent.alice:example.org" ||
		ex.Owner != "@owner:example.org" || ex.Model != "team-a/devstral" || ex.Home == "" {
		t.Errorf("the export gave %+v", ex)
	}
	if !slices.Equal(ex.Grants, []string{"bind=" + r.folder, "token=search-api"}) {
		t.Errorf("the export gave the grants %v", ex.Grants)
	}
	if string(ex.BridgeState) != `{"settled":"msg_1"}` || string(ex.BridgeRequests) != `{"code":"KD"}`+"\n" {
		t.Errorf("the export gave the bridge's record as %q and %q", ex.BridgeState, ex.BridgeRequests)
	}
	st := r.do(t, Request{Op: "status"})
	if m := st.Agents[0].Moved; m == nil || m.File != file || m.SHA256 != sum {
		t.Fatalf("status does not show the mark: %+v", st.Agents[0])
	}

	for what, req := range map[string]Request{
		"a start":              {Op: "start", Agent: "alice"},
		"making it again":      {Op: "new", Agent: "alice", Folder: r.folder},
		"making it again, new": {Op: "import", Kind: "begin", Agent: "alice", Folder: r.folder, Move: &Move{Sum: sum}},
	} {
		resp := r.do(t, req)
		if what == "making it again, new" {
			// An import finds an agent of that name.
			if resp.OK || !strings.Contains(resp.Error, "there is already an agent called alice") {
				t.Errorf("%s: %+v", what, resp)
			}
			continue
		}
		for _, want := range []string{"alice was exported on 25 December 2026 at 14:02 to", file, "to move to another machine",
			name.Command() + " remove alice", name.Command() + " export alice --undo"} {
			if resp.OK || !strings.Contains(resp.Error, want) {
				t.Errorf("%s: %q lacks %q", what, resp.Error, want)
			}
		}
		if strings.Contains(resp.Error, "already an agent called") {
			t.Errorf("%s is answered as for an agent half made, which the new command would carry on with: %q", what, resp.Error)
		}
	}
	if len(r.e.running) != 0 {
		t.Fatal("a moved agent was started")
	}
	// Its Matrix device is used no more, but to sign it out.
	a, _ := r.s.readAgent("alice")
	for _, args := range [][]string{{"login", "@a:x", "d"}, {"recover", "@a:x", "d", "@o:x"}, {"verify", "@o:x"}, {"invites", "@o:x"}, {"devices"}, {"others"}, nil} {
		if why := noDevice(a, args); !strings.Contains(why, "was exported") {
			t.Errorf("the key holder command %v is run for a moved agent", args)
		}
	}
	for _, args := range [][]string{{"whoami"}, {"logout"}} {
		if why := noDevice(a, args); why != "" {
			t.Errorf("the key holder command %v is refused for a moved agent: %s", args, why)
		}
	}

	// Exported again, as when the archive was lost, and then kept after all.
	again := filepath.Join(t.TempDir(), "again.tar.gz")
	r.export(t, again)
	if st := r.do(t, Request{Op: "status"}); st.Agents[0].Moved.File != again {
		t.Errorf("a second export did not move the mark: %+v", st.Agents[0].Moved)
	}
	if resp := r.do(t, Request{Op: "export", Kind: "undo", Agent: "alice"}); !resp.OK || !resp.Changed {
		t.Fatalf("undoing the export: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "export", Kind: "undo", Agent: "alice"}); !resp.OK || resp.Changed {
		t.Fatalf("undoing it twice: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatalf("after the undoing: %s", resp.Error)
	}
	if noDevice(&Agent{Name: "alice"}, []string{"login", "@a:x", "d"}) != "" {
		t.Error("a key holder command is refused for an agent that has not moved")
	}
}

// An agent is marked as moved only if it stood still from the beginning of
// its export to the end: a start in between, by its owner or at boot,
// takes the export's word away, and so does another export. An export that
// never ends leaves an agent that starts as before.
func TestAnExportEndsOnlyIfTheAgentStoodStill(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := moveRig(t)
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	begin := func() string {
		t.Helper()
		resp := r.do(t, Request{Op: "export", Kind: "begin", Agent: "alice", Move: &Move{File: file}})
		if !resp.OK {
			t.Fatal(resp.Error)
		}
		return resp.Export.Pass
	}
	finish := func(pass string) Response {
		return r.do(t, Request{Op: "export", Kind: "finish", Agent: "alice", Move: &Move{File: file, Sum: sum, Pass: pass}})
	}
	// Started and stopped again while the archive was being written.
	pass := begin()
	r.do(t, Request{Op: "start", Agent: "alice"})
	r.do(t, Request{Op: "stop", Agent: "alice"})
	if resp := finish(pass); resp.OK || !strings.Contains(resp.Error, "was started") || !strings.Contains(resp.Error, "run the export again") {
		t.Fatalf("after a start in between: %+v", resp)
	}
	// Still running at the end.
	pass = begin()
	r.do(t, Request{Op: "start", Agent: "alice"})
	if resp := finish(pass); resp.OK {
		t.Fatal("a running agent was marked as moved")
	}
	r.do(t, Request{Op: "stop", Agent: "alice"})
	// Two exports at once: only the later can end.
	first, second := begin(), begin()
	if resp := finish(first); resp.OK {
		t.Fatal("the earlier of two exports ended")
	}
	// A word that is not the export's, and none.
	for _, word := range []string{"", "not-the-word", second + "x"} {
		if resp := finish(word); resp.OK {
			t.Fatalf("an export ended with the word %q", word)
		}
	}
	// An end that names no archive.
	if resp := r.do(t, Request{Op: "export", Kind: "finish", Agent: "alice", Move: &Move{File: "relative", Sum: sum, Pass: second}}); resp.OK {
		t.Fatal("an export ended without the archive's whole path")
	}
	if resp := r.do(t, Request{Op: "export", Kind: "finish", Agent: "alice", Move: &Move{File: file, Sum: "abc", Pass: second}}); resp.OK {
		t.Fatal("an export ended without the archive's sum")
	}
	if a, _ := r.s.readAgent("alice"); a.Moved != nil {
		t.Fatal("the agent was marked as moved by an export that did not end")
	}
	// Left there, as when the export was cut short: the agent starts.
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); !resp.OK {
		t.Fatalf("after an export cut short: %s", resp.Error)
	}
	if _, err := os.Stat(r.s.passFile("alice")); err == nil {
		t.Error("the start left the export's word")
	}
	r.do(t, Request{Op: "stop", Agent: "alice"})
	if resp := finish(begin()); !resp.OK {
		t.Fatalf("an export of an agent that stood still: %s", resp.Error)
	}
}

// An archive is not written into the agent's own folder, where it would be
// made from itself, and the owner is warned of one written where any agent
// can read it. An agent that never logged in to Matrix has nothing to
// move.
func TestWhereAnArchiveMayBeWritten(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := moveRig(t)
	other, shared := t.TempDir(), t.TempDir()
	r.do(t, Request{Op: "new", Agent: "bob", Folder: other})
	r.do(t, Request{Op: "grant", Agent: "bob", Kind: "bind", Value: shared + ":ro"})
	begin := func(file string) Response {
		return r.do(t, Request{Op: "export", Kind: "begin", Agent: "alice", Move: &Move{File: file}})
	}
	if resp := begin(filepath.Join(r.folder, "sub", "alice.tar.gz")); resp.OK || !strings.Contains(resp.Error, "lies in alice's own folder") {
		t.Errorf("an archive in the agent's own folder: %+v", resp)
	}
	// Through a link, too.
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(r.folder, link)
	if resp := begin(filepath.Join(link, "alice.tar.gz")); resp.OK {
		t.Errorf("an archive in the agent's own folder, named through a link: %+v", resp)
	}
	if resp := begin("alice.tar.gz"); resp.OK {
		t.Error("an archive with no whole path was taken")
	}
	resp := begin(filepath.Join(other, "alice.tar.gz"))
	if !resp.OK || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "a folder of the agent bob, which can read the archive there and change it") {
		t.Errorf("an archive in another agent's folder: %+v", resp)
	}
	resp = begin(filepath.Join(shared, "alice.tar.gz"))
	if !resp.OK || len(resp.Warnings) != 1 || !strings.HasSuffix(resp.Warnings[0], "which can read the archive there; keep it where no agent can reach it") {
		t.Errorf("an archive in a folder another agent can read: %+v", resp)
	}
	if resp := begin(filepath.Join(t.TempDir(), "alice.tar.gz")); !resp.OK || len(resp.Warnings) != 0 {
		t.Errorf("an archive where no agent can reach it: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "export", Kind: "begin", Agent: "bob"}); resp.OK || !strings.Contains(resp.Error, "has not been logged in to Matrix") {
		t.Errorf("an agent that never logged in: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "export", Kind: "elsewhere", Agent: "alice"}); resp.OK {
		t.Error("an export of an unknown kind was taken")
	}
	// The bridge's record is read only as a plain file.
	bridge := filepath.Join(r.s.agentDir("alice"), "bridge")
	os.MkdirAll(bridge, 0o700)
	secret := filepath.Join(t.TempDir(), "root-only")
	os.WriteFile(secret, []byte("ROOT-ONLY"), 0o600)
	os.Symlink(secret, filepath.Join(bridge, "bridge-state.json"))
	if resp := begin(""); resp.OK && strings.Contains(string(resp.Export.BridgeState), "ROOT-ONLY") {
		t.Error("the bridge's record was read through a link that its account could have made")
	}
}

// imported is the request that begins an import of alice.
func (r *rig) imported(folder string, grants ...string) Request {
	return Request{Op: "import", Kind: "begin", Agent: "alice", Folder: folder, Model: "team-a/devstral",
		Move: &Move{Sum: sum, Grants: grants, BridgeState: []byte(`{"settled":"msg_1"}`), BridgeRequests: []byte(`{"code":"KD"}` + "\n")}}
}

// An import makes the agent's record from what the archive said: its
// grants, those among them that this machine cannot give, its model and
// its pin, the bridge's record, and folders of the owner's for what the
// owner unpacks. The agent cannot be started until the import is finished;
// cut short, the same import is taken up again, and no other.
func TestAnImportMakesTheAgentAndHoldsItUntilItIsWhole(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Config = &config.Config{Owner: "@owner:example.org", Model: config.Model{Name: "default-model"}}
	r.s.Accounts = fakeAccounts{}
	r.s.OwnerAccount = nil
	missing := filepath.Join(t.TempDir(), "not-on-this-machine")
	req := r.imported(r.folder, "bind=/home/old/helper", "bind="+missing+":ro", "token=search-api", "ssh-key=code", "aws=work",
		"room=!abc:example.org", "allow=shell:make *", "memory=8G", "sign=yes", "hide="+filepath.Join(r.folder, ".env"), "token=search-api")
	req.Move.Pin = &Pin{Service: OpenRouter, Hosts: []string{"coreweave"}, Precision: "int4"}
	resp := r.do(t, req)
	if !resp.OK || !resp.Changed {
		t.Fatalf("the import did not begin: %+v", resp)
	}
	a, err := r.s.readAgent("alice")
	if err != nil {
		t.Fatal(err)
	}
	if a.Folder != r.folder || a.Model != "team-a/devstral" || a.Importing != sum || a.Port == 0 || a.Pin == nil || a.Pin.Precision != "int4" || a.Moved != nil {
		t.Errorf("the record made is %+v", a)
	}
	got := r.do(t, Request{Op: "grants", Agent: "alice"}).Grants
	want := []string{"bind=" + r.folder, "bind=/home/old/helper", "bind=" + missing + ":ro", "token=search-api", "ssh-key=code", "aws=work",
		"room=!abc:example.org", "allow=shell:make *", "memory=8G", "sign=yes", "hide=" + filepath.Join(r.folder, ".env")}
	if !slices.Equal(got, want) {
		t.Errorf("the grants recorded are\n%v, want\n%v", got, want)
	}
	dir := r.s.agentDir("alice")
	if b, _ := os.ReadFile(filepath.Join(dir, "bridge", "bridge-state.json")); string(b) != `{"settled":"msg_1"}` {
		t.Errorf("the bridge's record is %q", b)
	}
	if _, err := os.Lstat(filepath.Join(dir, beingMade)); err == nil {
		t.Error("a whole record is still marked as being made")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "rooms")); string(b) != "!abc:example.org\n" {
		t.Errorf("the room list is %q", b)
	}
	for _, d := range []string{"opencode", "terminal", "inbox", "outbox", "bridge", "keyholder"} {
		if fi, err := os.Stat(filepath.Join(dir, d)); err != nil || !fi.IsDir() {
			t.Errorf("no folder %s in the record", d)
		}
	}
	if log, _ := os.ReadFile(filepath.Join(dir, "grants.log")); !strings.Contains(string(log), "+token=search-api by import by uid") {
		t.Errorf("the grants' log does not say where they came from: %s", log)
	}
	if st := r.do(t, Request{Op: "status"}); st.Agents[0].Importing != sum {
		t.Errorf("status does not show an import under way: %+v", st.Agents[0])
	}

	// Not yet whole: it is neither started nor made again.
	for what, req := range map[string]Request{"a start": {Op: "start", Agent: "alice"}, "making it again": {Op: "new", Agent: "alice", Folder: r.folder}} {
		resp := r.do(t, req)
		if resp.OK || !strings.Contains(resp.Error, "alice is still being imported") || !strings.Contains(resp.Error, name.Command()+" import") ||
			strings.Contains(resp.Error, "already an agent called") {
			t.Errorf("%s of an agent not yet whole: %+v", what, resp)
		}
	}
	if resp := r.do(t, Request{Op: "export", Kind: "begin", Agent: "alice"}); resp.OK {
		t.Error("an agent not yet whole was exported")
	}
	// The same import is taken up again; another archive, or another
	// folder, is not.
	if resp := r.do(t, req); !resp.OK || resp.Changed {
		t.Errorf("the same import again: %+v", resp)
	}
	// Taken up again, it changes nothing that was settled when it began,
	// and says so if it is asked to.
	for what, change := range map[string]func(*Request){
		`for its owner, and this one names "@other:example.org"`:                                func(q *Request) { q.Owner = "@other:example.org" },
		`began with "team-a/devstral" for its model, and this one names the installation's own`: func(q *Request) { q.Model = "" },
		`for its model token, and this one names "other"`:                                       func(q *Request) { q.Token = "other" },
	} {
		again := r.imported(r.folder)
		change(&again)
		if resp := r.do(t, again); resp.OK || !strings.Contains(resp.Error, what) || !strings.Contains(resp.Error, "give what was given then") {
			t.Errorf("an import taken up again: %+v, want a refusal with %q", resp, what)
		}
	}
	if b, _ := r.s.readAgent("alice"); b.Owner != "" || b.Model != "team-a/devstral" || b.ModelToken != "" {
		t.Errorf("an import taken up again changed the record: %+v", b)
	}
	other := r.imported(r.folder)
	other.Move.Sum = strings.Repeat("0", 64)
	if resp := r.do(t, other); resp.OK || !strings.Contains(resp.Error, "is being imported from another archive, or into another folder") {
		t.Errorf("another archive under the same name: %+v", resp)
	}
	if resp := r.do(t, r.imported(t.TempDir())); resp.OK {
		t.Errorf("the same archive into another folder: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "import", Kind: "finish", Agent: "alice", Move: &Move{Sum: other.Move.Sum}}); resp.OK {
		t.Error("an import was finished by another archive's name")
	}
	if resp := r.do(t, Request{Op: "import", Kind: "finish", Agent: "alice", Move: &Move{Sum: sum}}); !resp.OK || !resp.Changed {
		t.Fatalf("the import did not finish: %+v", resp)
	}
	// What was hidden from the agent does not travel, and the agent is not
	// started without it: its owner puts it back first.
	if resp := r.do(t, Request{Op: "start", Agent: "alice"}); resp.OK || !strings.Contains(resp.Error, ".env is hidden from it") {
		t.Fatalf("an agent whose hidden file is not here was started: %+v", resp)
	}
	os.WriteFile(filepath.Join(r.folder, ".env"), []byte("TOKEN=x\n"), 0o600)
	started := r.do(t, Request{Op: "start", Agent: "alice"})
	if !started.OK {
		t.Fatalf("a whole agent does not start: %s", started.Error)
	}
	// What this machine cannot give is said at the start, and stays in the
	// record.
	for _, want := range []string{missing + " is not given", "/home/old/helper is not given", "token=search-api is not given"} {
		if !slices.ContainsFunc(started.Warnings, func(w string) bool { return strings.Contains(w, want) }) {
			t.Errorf("the start does not warn that %s: %v", want, started.Warnings)
		}
	}
	if resp := r.do(t, req); resp.OK || !strings.Contains(resp.Error, "there is already an agent called alice") {
		t.Errorf("an import over a whole agent: %+v", resp)
	}
}

// What an archive says is checked as if a stranger had typed it: an import
// makes nothing from a name, a folder, an owner, a model, a token, a pin, a
// grant or a record of the bridge that the service would not take from its
// owner, and leaves nothing behind when it refuses.
func TestAnImportChecksWhatTheArchiveSays(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := newRig(t)
	r.s.Config = &config.Config{Owner: "@owner:example.org"}
	r.s.TokensDir = t.TempDir()
	for what, edit := range map[string]func(*Request){
		"a name that is none":           func(q *Request) { q.Agent = "../evil" },
		"a name with capitals":          func(q *Request) { q.Agent = "Alice" },
		"a folder that is not there":    func(q *Request) { q.Folder = "/nonexistent/folder" },
		"a folder that is not whole":    func(q *Request) { q.Folder = "relative" },
		"an owner that is no Matrix id": func(q *Request) { q.Owner = "mallory" },
		"a model that is no name":       func(q *Request) { q.Model = "a model; rm -rf /" },
		"no model, and no default":      func(q *Request) { q.Model = "" },
		"a token that is not here":      func(q *Request) { q.Token = "not-here" },
		"a token that is a path":        func(q *Request) { q.Token = "../../etc/shadow" },
		"a pin for no service":          func(q *Request) { q.Move.Pin = &Pin{Service: "elsewhere", Hosts: []string{"x"}} },
		"a pin with a host that is none": func(q *Request) {
			q.Move.Pin = &Pin{Service: OpenRouter, Hosts: []string{"x y"}}
		},
		"a grant of an unknown kind":      func(q *Request) { q.Move.Grants = []string{"root=true"} },
		"a grant of the whole machine":    func(q *Request) { q.Move.Grants = []string{"bind=/"} },
		"a grant on two lines":            func(q *Request) { q.Move.Grants = []string{"token=a\nbind=/etc"} },
		"a grant with no value":           func(q *Request) { q.Move.Grants = []string{"token"} },
		"a grant that colours the screen": func(q *Request) { q.Move.Grants = []string{"allow=shell:ls \x1b[2J"} },
		"a grant that is not text":        func(q *Request) { q.Move.Grants = []string{"bind=/srv/\xff"} },
		"a grant read backwards":          func(q *Request) { q.Move.Grants = []string{"bind=/srv/txt.\u202egnp"} },
		"a room that is none":             func(q *Request) { q.Move.Grants = []string{"room=not-a-room"} },
		"two limits on memory":            func(q *Request) { q.Move.Grants = []string{"memory=1G", "memory=2G"} },
		"more grants than any agent has":  func(q *Request) { q.Move.Grants = slices.Repeat([]string{"token=a"}, maxImportedGrants+1) },
		"a record that is not JSON":       func(q *Request) { q.Move.BridgeState = []byte("{not json") },
		"requests that are not JSON":      func(q *Request) { q.Move.BridgeRequests = []byte("{}\nnot json\n") },
		"a record too large":              func(q *Request) { q.Move.BridgeState = []byte(`"` + strings.Repeat("x", maxBridgeRecord) + `"`) },
		"no sum":                          func(q *Request) { q.Move.Sum = "" },
		"a sum that is none":              func(q *Request) { q.Move.Sum = strings.Repeat("Z", 64) },
	} {
		req := r.imported(r.folder)
		edit(&req)
		if resp := r.do(t, req); resp.OK {
			t.Errorf("%s was taken: %+v", what, resp)
		}
		if entries, _ := os.ReadDir(filepath.Join(r.s.StateDir, "agents")); len(entries) != 0 {
			t.Fatalf("%s left something behind: %v", what, entries)
		}
	}
	// As root, an agent would run as root.
	root := Caller{UID: 0, PID: r.me.PID}
	if resp := r.s.Handle(context.Background(), root, r.imported(r.folder)); resp.OK || !strings.Contains(resp.Error, "not as root") {
		t.Errorf("an import by root: %+v", resp)
	}
	if resp := r.do(t, Request{Op: "import", Kind: "elsewhere", Agent: "alice", Move: &Move{Sum: sum}}); resp.OK {
		t.Error("an import of an unknown kind was taken")
	}
}

// The requests of a move go over the socket as any other, with the
// bridge's record in them.
func TestAMoveOverTheSocket(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := moveRig(t)
	sock := filepath.Join(t.TempDir(), "s")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.s.Serve(ctx, l)
	bridge := filepath.Join(r.s.agentDir("alice"), "bridge")
	os.MkdirAll(bridge, 0o700)
	big := `{"held":"` + strings.Repeat("x", 3<<20) + `"}`
	os.WriteFile(filepath.Join(bridge, "bridge-state.json"), []byte(big), 0o600)
	resp, err := Call(sock, Request{Op: "export", Kind: "begin", Agent: "alice"})
	if err != nil || !resp.OK || string(resp.Export.BridgeState) != big {
		t.Fatalf("the export over the socket: %v %s (%d bytes of the bridge's record)", err, resp.Error, len(resp.Export.BridgeState))
	}
	// A moved agent's key holder is not used, whoever asks.
	if resp, err := Call(sock, Request{Op: "export", Kind: "finish", Agent: "alice", Move: &Move{File: "/x/alice.tar.gz", Sum: sum, Pass: resp.Export.Pass}}); err != nil || !resp.OK {
		t.Fatalf("%v %s", err, resp.Error)
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	b, _ := json.Marshal(Request{Op: "keyholder", Agent: "alice", Args: []string{"login", "@agent.alice:example.org", "device"}})
	conn.Write(append(b, '\n'))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	if !strings.Contains(line, `"type":"exit"`) || !strings.Contains(line, "was exported") {
		t.Errorf("a login for a moved agent was answered %q", line)
	}
}

// cutAccounts stands for useradd, at one call of which the machine loses its
// power: the request goes no further, and nothing after it is written.
type cutAccounts struct {
	fakeAccounts
	left int
}

func (c *cutAccounts) Create(context.Context, string) error {
	if c.left--; c.left == 0 {
		panic("the power goes")
	}
	return nil
}

// An import is cut short by a power cut while the root service makes the
// agent's record, whose slowest part is the accounts. What there is of the
// record then passes for none: the same import makes it afresh and whole,
// with every grant and with the bridge's record; or, if the owner makes an
// agent of that name instead, it has nothing of the import's.
func TestARecordCutShortIsMadeAfresh(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	for cut := 1; cut <= 2; cut++ {
		r := newRig(t)
		r.s.Config = &config.Config{Owner: "@owner:example.org", Model: config.Model{Name: "default-model"}}
		r.s.Accounts = &cutAccounts{left: cut}
		req := r.imported(r.folder, "token=search-api", "room=!abc:example.org")
		func() {
			defer func() { recover() }()
			r.do(t, req)
			t.Fatalf("the request was not cut short at account %d", cut)
		}()
		whole := func(t *testing.T, s *Server) {
			t.Helper()
			bridge := filepath.Join(s.agentDir("alice"), "bridge")
			if b, _ := os.ReadFile(filepath.Join(bridge, "bridge-state.json")); string(b) != `{"settled":"msg_1"}` {
				t.Errorf("cut at account %d: the bridge's record is %q", cut, b)
			}
			if b, _ := os.ReadFile(filepath.Join(bridge, "requests.jsonl")); string(b) != `{"code":"KD"}`+"\n" {
				t.Errorf("cut at account %d: the record of requests is %q", cut, b)
			}
		}

		// The machine starts again, with another root service on the same
		// records, and the owner runs the same import again.
		again := newRig(t)
		again.s.StateDir, again.folder = r.s.StateDir, r.folder
		again.s.Config, again.s.Accounts = r.s.Config, fakeAccounts{}
		if resp := again.do(t, req); !resp.OK {
			t.Fatalf("cut at account %d: the import was not taken up again: %s", cut, resp.Error)
		}
		whole(t, again.s)
		if got := again.do(t, Request{Op: "grants", Agent: "alice"}).Grants; !slices.Equal(got, []string{"bind=" + r.folder, "token=search-api", "room=!abc:example.org"}) {
			t.Errorf("cut at account %d: the grants are %v", cut, got)
		}
	}
	// Another agent under the name, made in place of the import.
	r := newRig(t)
	r.s.Config = &config.Config{Owner: "@owner:example.org", Model: config.Model{Name: "default-model"}}
	r.s.Accounts = &cutAccounts{left: 1}
	func() {
		defer func() { recover() }()
		r.do(t, r.imported(r.folder, "token=search-api"))
	}()
	r.s.Accounts = fakeAccounts{}
	if resp := r.do(t, Request{Op: "new", Agent: "alice", Folder: r.folder}); !resp.OK {
		t.Fatalf("no agent can be made under the name of an import cut short: %s", resp.Error)
	}
	if got := r.do(t, Request{Op: "grants", Agent: "alice"}).Grants; !slices.Equal(got, []string{"bind=" + r.folder}) {
		t.Errorf("a new agent has the grants of an import cut short: %v", got)
	}
}

// liveUnits remembers which units run, and stops those it is told to stop.
type liveUnits struct {
	mu     sync.Mutex
	active map[string]string
}

func (u *liveUnits) Run(_ context.Context, argv ...string) ([]byte, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(argv) < 3 || argv[0] != "systemctl" {
		return nil, nil
	}
	switch argv[1] {
	case "stop":
		for _, unit := range argv[2:] {
			delete(u.active, unit)
		}
	case "is-active":
		if state := u.active[argv[2]]; state != "" {
			return []byte(state + "\n"), nil
		}
		return []byte("inactive\n"), nil
	}
	return nil, nil
}

// An export stops the agent, and not its box alone. A box can stop by
// itself, as when the machine runs out of memory, and its key holder and
// bridge then go on; one of them may be between two starts. Such an agent
// still counts as running: it is not exported, nor marked as moved, until
// all of it has been stopped.
func TestAnExportStopsTheKeyHolderAndTheBridgeToo(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	kh, bridge := name.KeyHolder()+"@alice.service", name.Bridge()+"@alice.service"
	for _, active := range []map[string]string{{kh: "active", bridge: "active"}, {kh: "activating"}, {bridge: "active"}} {
		r := moveRig(t)
		units := &liveUnits{active: maps.Clone(active)}
		r.s.Units = units // and no box runs
		file := filepath.Join(t.TempDir(), "alice.tar.gz")
		begin := Request{Op: "export", Kind: "begin", Agent: "alice", Move: &Move{File: file}}
		if resp := r.do(t, begin); resp.OK || !strings.Contains(resp.Error, "is running; stop it first") {
			t.Fatalf("with %v, an export began: %+v", active, resp)
		}
		if resp := r.do(t, Request{Op: "stop", Agent: "alice"}); !resp.OK {
			t.Fatal(resp.Error)
		}
		began := r.do(t, begin)
		if !began.OK || len(units.active) != 0 {
			t.Fatalf("after a stop, an export did not begin, or %v still runs: %+v", units.active, began)
		}
		// Something starts one again while the archive is written.
		units.active = maps.Clone(active)
		finish := Request{Op: "export", Kind: "finish", Agent: "alice", Move: &Move{File: file, Sum: sum, Pass: began.Export.Pass}}
		if resp := r.do(t, finish); resp.OK || !strings.Contains(resp.Error, "is running") {
			t.Errorf("with %v, the agent was marked as moved: %+v", active, resp)
		}
	}
}

// What the box covers in the agent's folder is named to an export, so that
// it is left out: the owner's ~/.ssh, in place of which the box has a folder
// with public keys alone.
func TestAnExportIsToldWhatTheBoxCovers(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r := moveRig(t)
	if ex := r.export(t, filepath.Join(t.TempDir(), "a.tar.gz")); len(ex.Covered) != 0 || ex.Real != ex.Agent.Folder {
		t.Errorf("for a folder with nothing covered: %v, and its real place %s", ex.Covered, ex.Real)
	}
	account := r.s.OwnerAccount
	home := func(dir string) {
		r.s.OwnerAccount = func(username string) (*user.User, error) {
			u, err := user.Lookup(username)
			if err != nil {
				return nil, err
			}
			here := *u
			here.HomeDir = dir
			return &here, nil
		}
	}
	defer func() { r.s.OwnerAccount = account }()
	home(r.folder)
	if ex := r.export(t, filepath.Join(t.TempDir(), "b.tar.gz")); !slices.Equal(ex.Covered, []string{".ssh"}) {
		t.Errorf("for the owner's home: %v", ex.Covered)
	}
	home(filepath.Join(r.folder, "me"))
	if ex := r.export(t, filepath.Join(t.TempDir(), "c.tar.gz")); !slices.Equal(ex.Covered, []string{"me/.ssh"}) {
		t.Errorf("for a folder that holds the owner's home: %v", ex.Covered)
	}
}
