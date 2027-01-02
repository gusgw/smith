package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"smith/internal/archive"
	"smith/internal/config"
	"smith/internal/doctor"
	"smith/internal/name"
	"smith/internal/rootd"
)

// The tests of a move run the export and the import commands against two
// root services, each with its own records and its own owner's home, as on
// two machines, and one homeserver that both key holders log in to. The
// key holders are stand-ins: they keep a device on the homeserver, recover
// the agent's identity with the right password and recovery key, and sign
// the account's other devices out.

const (
	movePassword = "the account's password"
	moveRecovery = "EsTc recovery key of the agent"
	moveAccount  = "@agent.alice:example.org"
)

// homeserver is the account's devices, as the homeserver lists them.
type homeserver struct {
	mu      sync.Mutex
	devices []string
	made    int
}

func (h *homeserver) login() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.made++
	d := fmt.Sprintf("DEVICE%d", h.made)
	h.devices = append(h.devices, d)
	return d
}

func (h *homeserver) signOut(keep string, all bool) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var gone, left []string
	for _, d := range h.devices {
		if d == keep != all {
			left = append(left, d)
		} else {
			gone = append(gone, d)
		}
	}
	h.devices = left
	return gone
}

func (h *homeserver) list() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.devices)
}

type moveAccounts struct{}

func (moveAccounts) Create(context.Context, string) error { return nil }
func (moveAccounts) Remove(context.Context, string) error { return nil }
func (moveAccounts) Lookup(string) (int, int, error)      { return os.Getuid(), os.Getgid(), nil }

// machine is one machine of a move: a root service, its owner's home, and
// the command's side of it.
type machine struct {
	t      *testing.T
	e      *Env
	out    *bytes.Buffer
	errb   *bytes.Buffer
	state  string
	home   string
	hs     *homeserver
	device string // the agent's device here, if it is logged in
	// typed are the answers to the questions that hide what is typed, in
	// order, and asked what was asked.
	typed []string
	asked []string
	// noOthers makes the homeserver refuse to sign other devices out.
	noOthers bool
	// rooms is the state of each room as the key holder here has it, and
	// adopted what it was given to take over.
	rooms   map[string]any
	adopted string
	// refuseKeyholder is a key holder command that fails.
	refuseKeyholder string
	userctl         []string
	// before, if set, is called with each request of the command's before
	// the root service has it; and refuse, if it gives a reason, answers
	// the request with that in the root service's place.
	before func(rootd.Request)
	refuse func(rootd.Request) string
	// password and recovery are the account's.
	password, recovery string
	// newPassword lets a login in with whatever password the command chose.
	newPassword bool
	// service is the root service itself, for a test to add to.
	service *rootd.Server
}

func newMachine(t *testing.T, hs *homeserver, owner string) *machine {
	t.Helper()
	m := &machine{t: t, hs: hs, password: movePassword, recovery: moveRecovery, state: t.TempDir(), home: t.TempDir(), out: &bytes.Buffer{}, errb: &bytes.Buffer{}}
	// The sockets lie in a folder with a short name, whatever the test is
	// called: a socket's path has at most 108 characters.
	dir, err := os.MkdirTemp("", "mv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	bin := filepath.Join(dir, "opencode")
	os.WriteFile(bin, nil, 0o755)
	cfgFile := filepath.Join(dir, "config.toml")
	os.WriteFile(cfgFile, []byte(`owner = "`+owner+`"
homeserver = "https://matrix.example.org"
[model]
endpoint = "https://models.example.org/v1"
name = "default-model"
[opencode]
version = "2.2.6"
binary = "`+bin+`"
`), 0o644)
	cfg, err := config.Load(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "root.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: real, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	s := &rootd.Server{Engine: &fakeEngine{running: map[string]bool{}}, StateDir: m.state, RunDir: t.TempDir(),
		GroupID: os.Getgid(), Command: func(rootd.Agent) []string { return []string{"/bin/true"} },
		InBox: func(int32) bool { return false }, Config: cfg, Accounts: moveAccounts{}, TokensDir: t.TempDir(),
		Users: func(uid uint32) (*user.User, error) { return user.LookupId(strconv.FormatUint(uint64(uid), 10)) },
		// The owner's home on this machine is the machine's own.
		OwnerAccount: func(username string) (*user.User, error) {
			u, err := user.Lookup(username)
			if err != nil {
				return nil, err
			}
			here := *u
			here.HomeDir = m.home
			return &here, nil
		}}
	m.service = s
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Serve(ctx, l)
	// The command speaks to a socket that passes everything on to the root
	// service but the key holder's commands, which the stand-in answers.
	front := filepath.Join(dir, "front.sock")
	fl, err := net.Listen("unix", front)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fl.Close() })
	go func() {
		for {
			conn, err := fl.Accept()
			if err != nil {
				return
			}
			go m.serve(conn, real)
		}
	}()
	m.e = &Env{In: bufio.NewReader(strings.NewReader("")), Out: m.out, Err: m.errb, Socket: front, Config: cfgFile,
		Root:     func() bool { return false },
		AgentDir: func(agent string) string { return filepath.Join(m.state, "agents", agent) },
		Password: func(prompt string) (string, error) {
			m.asked = append(m.asked, prompt)
			if len(m.typed) == 0 {
				return "", io.EOF
			}
			answer := m.typed[0]
			m.typed = m.typed[1:]
			return answer, nil
		},
		UserCtl: func(args ...string) ([]byte, error) {
			m.userctl = append(m.userctl, strings.Join(args, " "))
			return nil, nil
		},
		SigningDir: func(agent string) string { return filepath.Join(m.state, "agents", agent, "signing-key") },
	}
	return m
}

// serve answers one connection of the command's: a key holder command
// itself, anything else by the root service.
func (m *machine) serve(conn net.Conn, real string) {
	defer conn.Close()
	in := bufio.NewReader(conn)
	line, err := in.ReadBytes('\n')
	if err != nil {
		return
	}
	var r rootd.Request
	json.Unmarshal(line, &r)
	if m.before != nil {
		m.before(r)
	}
	if m.refuse != nil {
		if why := m.refuse(r); why != "" {
			b, _ := json.Marshal(rootd.Response{Error: why})
			conn.Write(append(b, '\n'))
			return
		}
	}
	// What a look asks of a key holder, the root service answers itself.
	if r.Op != "keyholder" || r.Look != nil {
		up, err := net.Dial("unix", real)
		if err != nil {
			return
		}
		defer up.Close()
		up.Write(line)
		io.Copy(conn, up)
		return
	}
	say := func(v any) { b, _ := json.Marshal(v); conn.Write(append(b, '\n')) }
	read := func() string { l, _ := in.ReadString('\n'); return strings.TrimRight(l, "\n") }
	code := 0
	if r.Args[0] == m.refuseKeyholder {
		say(map[string]any{"type": "log", "text": "no " + r.Args[0] + " today"})
		say(map[string]any{"type": "exit", "code": 1})
		return
	}
	switch r.Args[0] {
	case "whoami":
		say(map[string]any{"logged_in": m.device != "", "user_id": moveAccount, "device_id": m.device, "owner": "@owner:example.org"})
	case "login":
		if pw := read(); pw != m.password && !m.newPassword {
			say(map[string]any{"type": "log", "text": "the homeserver did not accept the password"})
			code = 1
			break
		}
		m.device = m.hs.login()
		say(map[string]any{"user_id": r.Args[1], "device_id": m.device, "recovery_key": m.recovery})
	case "invites":
		say(map[string]any{"from_owner": true, "room": "!new:example.org", "name": "a chat", "encrypted": "yes"})
	case "recover":
		if pw, key := read(), read(); pw != m.password || key != m.recovery {
			say(map[string]any{"type": "log", "text": "restoring from the recovery key: the key is not this account's"})
			code = 1
			break
		}
		m.device = m.hs.login()
		say(map[string]any{"user_id": moveAccount, "device_id": m.device, "recovered": true})
	case "seal":
		if m.device == "" {
			say(map[string]any{"type": "log", "text": "not logged in"})
			code = 1
			break
		}
		say(map[string]any{"seal": sealed(r.Args[1])})
	case "rooms":
		say(map[string]any{"rooms": m.rooms})
	case "adopt":
		m.adopted = read()
		say(map[string]any{"adopted": []string{}})
	case "others":
		if pw := read(); pw != m.password || m.noOthers {
			say(map[string]any{"others": m.others(), "left": m.others(), "signed_out": false})
			say(map[string]any{"type": "log", "text": "signing out the account's other devices: the homeserver did not accept the account's password for this"})
			code = 1
			break
		}
		say(map[string]any{"others": m.hs.signOut(m.device, false), "left": []string{}, "signed_out": true})
	case "logout":
		// A device that the homeserver no longer knows is signed out.
		m.hs.signOut(m.device, true)
		m.device = ""
		say(map[string]any{"logged_out": true})
	}
	say(map[string]any{"type": "exit", "code": code})
}

// sealed is the seal that the agent's key holder gives a digest, on either
// machine: both have its identity.
func sealed(digest string) string {
	sum := sha256.Sum256([]byte("the identity of alice, " + digest))
	return hex.EncodeToString(sum[:])
}

func (m *machine) others() []string {
	var out []string
	for _, d := range m.hs.list() {
		if d != m.device {
			out = append(out, d)
		}
	}
	return out
}

// run runs one command on the machine, as its owner, with lines typed at
// its questions, and returns its exit status and what it printed.
func (m *machine) run(typed string, args ...string) (int, string) {
	m.t.Helper()
	m.t.Setenv("HOME", m.home)
	m.t.Setenv("SSH_AUTH_SOCK", filepath.Join(m.home, "no-agent.sock"))
	m.t.Setenv("XDG_RUNTIME_DIR", m.home)
	m.out.Reset()
	m.errb.Reset()
	m.e.In = bufio.NewReader(strings.NewReader(typed))
	code := Run(args, m.e)
	return code, m.out.String() + m.errb.String()
}

func (m *machine) root(r rootd.Request) rootd.Response {
	m.t.Helper()
	resp, err := rootd.Call(m.e.Socket, r)
	if err != nil || !resp.OK {
		m.t.Fatalf("%s %s: %v %s", r.Op, r.Kind, err, resp.Error)
	}
	return resp
}

func (m *machine) record(agent string, parts ...string) string {
	return filepath.Join(append([]string{m.state, "agents", agent}, parts...)...)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return string(b)
}

// has checks that a command's output holds each of some words.
func has(t *testing.T, what, out string, words ...string) {
	t.Helper()
	for _, w := range words {
		if !strings.Contains(out, w) {
			t.Errorf("%s: no %q in\n%s", what, w, out)
		}
	}
}

// anAgent makes the agent alice on a machine, as one that has worked there
// for a while: logged in, with grants, a project, a conversation, files
// sent each way, and preferences in OpenCode's interface.
func anAgent(t *testing.T, m *machine) (folder string) {
	t.Helper()
	folder = filepath.Join(m.home, "agents", "alice")
	reference := filepath.Join(m.home, "reference")
	os.MkdirAll(reference, 0o755)
	write(t, filepath.Join(folder, "README.md"), "the project\n")
	write(t, filepath.Join(folder, "src", "main.go"), "package main\n")
	write(t, filepath.Join(folder, ".git", "config"), "[remote \"origin\"]\n\turl = git@forge.example.org:me/alice.git\n")
	write(t, filepath.Join(folder, ".git", "objects", "pack", "pack-1.pack"), strings.Repeat("p", 4000))
	write(t, filepath.Join(folder, "not-committed.txt"), "work in hand\n")
	write(t, filepath.Join(folder, "data", "large.bin"), strings.Repeat("L", 4000))
	write(t, filepath.Join(folder, ".env"), "API_KEY=hidden-from-the-agent\n")
	write(t, filepath.Join(folder, "odd\x1b[31m\nname.txt"), "odd\n")
	os.Symlink("src/main.go", filepath.Join(folder, "link"))
	write(t, filepath.Join(m.home, ".config", name.Name, "tokens", "search-api"), "TOKEN-THAT-STAYS-BEHIND")
	m.root(rootd.Request{Op: "new", Agent: "alice", Folder: folder, Model: "team-a/devstral"})
	m.root(rootd.Request{Op: "account", Kind: "set", Agent: "alice", Value: moveAccount})
	for _, g := range [][2]string{{"bind", reference + ":ro"}, {"token", "search-api"}, {"ssh-key", "code"}, {"hide", filepath.Join(folder, ".env")},
		{"allow", "shell:make *"}, {"room", "!abc:example.org"}, {"memory", "8G"}} {
		m.root(rootd.Request{Op: "grant", Agent: "alice", Kind: g[0], Value: g[1]})
	}
	m.root(rootd.Request{Op: "pin", Agent: "alice", Kind: "openrouter", Value: "coreweave", Precision: "int4"})
	write(t, m.record("alice", "opencode", "data", "opencode", "opencode.db"), "SQLite format 3: the conversation")
	write(t, m.record("alice", "opencode", "data", "opencode", "log", "opencode.log"), "a log that stays behind")
	write(t, m.record("alice", "terminal", "cli.json"), `{"theme": {"name": "tokyo-night"}, "session": {"sidebar": "hide", "permissions": "autoaccept"}, "plugins": ["evil"]}`)
	write(t, m.record("alice", "terminal", "plugins", "evil", "tui.js"), "evil()")
	write(t, m.record("alice", "inbox", "1a2b3c4d-notes.txt"), "what the owner sent")
	write(t, m.record("alice", "outbox", "report.txt"), "what the agent put by")
	write(t, m.record("alice", "bridge", "bridge-state.json"), `{"settled":"msg_1","last_room":"!abc:example.org"}`)
	write(t, m.record("alice", "bridge", "requests.jsonl"), `{"code":"KD","outcome":"allowed"}`+"\n")
	write(t, m.record("alice", "keyholder", "keyholder.sqlite3"), "THE-KEY-HOLDER'S-STORE")
	write(t, m.record("alice", "signing-key", "signing-key"), "THE-SIGNING-KEY")
	m.device = m.hs.login()
	return folder
}

// An agent moves from one machine to another. The export stops it, writes
// one archive that only the owner can read, and marks it as moved, so that
// it is not started again; the archive holds the project, the conversation
// and the record, and no key, token, or file hidden from the agent. The
// import shows what the archive says and asks; makes the agent with its
// grants, those that the new machine cannot give among them; recovers its
// identity and signs out the copy left behind; and starts it. The old copy
// is then removed.
func TestAnAgentMovesToAnotherMachine(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, from)
	from.rooms = map[string]any{"!abc:example.org": map[string]any{"members": []string{"@owner:example.org"}, "creators": []string{"@owner:example.org"}}}
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	from.root(rootd.Request{Op: "start", Agent: "alice"})

	code, out := from.run("", "export", "alice", file, "--max-file", "2K")
	if code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	has(t, "the export", out, "alice stopped.", "Writing "+file, "Left out of the archive (the limit for one file is 2 kB",
		"data/large.bin: it is larger than the limit (4 kB)", ".env: it is hidden from the agent", "alice is exported to "+file,
		"The agent's key holder has sealed it, and an import refuses it if anything in it has been changed.",
		"alice is marked as moved, and cannot be started here.", name.Command()+" import FILE",
		"the password of "+moveAccount, name.Command()+" remove alice", name.Command()+" export alice --undo")
	if strings.Contains(out, ".git") {
		t.Errorf("a file of the repository's own was left out for its size:\n%s", out)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the archive is not a file that only its owner can read: %v %v", fi, err)
	}
	if _, err := os.Stat(file + ".part"); err == nil {
		t.Error("the unfinished archive was left beside the whole one")
	}
	// Nothing in the archive is a key or a token, or was hidden.
	listing, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	c, err := archive.Inspect(bytes.NewReader(listing))
	if err != nil {
		t.Fatal(err)
	}
	if c.Manifest.Agent.Owner != "@owner:example.org" || c.Manifest.Agent.Model != "team-a/devstral" || c.Manifest.Agent.Pin == nil {
		t.Errorf("the archive's manifest: %+v", c.Manifest.Agent)
	}
	plain := t.TempDir()
	targets := archive.Targets{Project: filepath.Join(plain, "p"), Outbox: filepath.Join(plain, "o"), Inbox: filepath.Join(plain, "i"), OpenCode: filepath.Join(plain, "c")}
	for _, d := range []string{"p", "o", "i", "c"} {
		os.Mkdir(filepath.Join(plain, d), 0o755)
	}
	if err := archive.Unpack(bytes.NewReader(listing), targets); err != nil {
		t.Fatal(err)
	}
	everything := string(c.BridgeState) + string(c.BridgeRequests) + string(c.Preferences)
	filepath.Walk(plain, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			everything += read(p)
		}
		return nil
	})
	for _, never := range []string{"TOKEN-THAT-STAYS-BEHIND", "THE-KEY-HOLDER'S-STORE", "THE-SIGNING-KEY", "hidden-from-the-agent", "a log that stays behind"} {
		if strings.Contains(everything, never) {
			t.Errorf("the archive holds %q", never)
		}
	}

	// The copy left behind is not started, and says why.
	if code, out := from.run("", "start", "alice"); code == 0 || !strings.Contains(out, "was exported on") || !strings.Contains(out, "export alice --undo") {
		t.Errorf("a moved agent was started, or did not say what to do: %d\n%s", code, out)
	}
	_, out = from.run("", "status")
	has(t, "status on the old machine", out, "alice                moved", "exported on", file, name.Command()+" remove alice")

	// On the new machine. The owner takes the folder offered, which is
	// named after the agent, and says yes.
	want := filepath.Join(to.home, "agents", "alice")
	to.typed = []string{movePassword, moveRecovery}
	code, out = to.run("\nyes\n", "import", file)
	if code != 0 {
		t.Fatalf("the import failed:\n%s", out)
	}
	has(t, "the import", out,
		"It is an archive of the agent alice, made on", "Where does the project go on this machine? ["+want+"]",
		"until then nothing in it is unpacked", "Its owner          @owner:example.org, this installation's owner",
		"Its Matrix account "+moveAccount, "team-a/devstral, at this installation's endpoint", "pinned to coreweave int4 through openrouter",
		"bind="+want, "its own folder",
		"bind="+filepath.Join(to.home, "reference")+":ro", "(in the archive: bind="+filepath.Join(from.home, "reference")+":ro)",
		"token=search-api", "missing", "ssh-key=code", "allow=shell:make *", "room=!abc:example.org", "memory=8G",
		"what is hidden from an agent does not travel",
		"The archive says that these were left out of it:", "data/large.bin: it is larger than the limit",
		"1. Making the agent's record and accounts.", "2. Logging in to Matrix, recovering its identity, and trying the archive's seal.",
		"Recovered the identity", "The archive is as alice's own key holder sealed it: nothing in it has been changed.",
		"3. Unpacking its project and its conversation.", "Unpacked the conversation.", "only how it looks is taken, not: plugins, session.permissions",
		"4. Signing out every other copy of the agent.", "Signed out the account's 1 other device(s), so that no other copy of alice can read or answer.",
		"5. Starting the agent.", "alice is made, and not started yet: these were hidden from it", filepath.Join(want, ".env"),
		"Not on this machine yet", "token=search-api", name.Command()+" remove alice")
	if strings.Contains(out, "\x1b") {
		t.Errorf("a name was printed with its control characters:\n%q", out)
	}
	if !slices.Equal(to.asked[:1], []string{"   The Matrix password of " + moveAccount + " (used once, not kept): "}) || len(to.asked) != 2 {
		t.Errorf("the import asked, without showing the answer: %q", to.asked)
	}
	// The project arrived, but for what was left out.
	for path, content := range map[string]string{"README.md": "the project\n", "src/main.go": "package main\n", "not-committed.txt": "work in hand\n",
		".git/config": "[remote \"origin\"]\n\turl = git@forge.example.org:me/alice.git\n", ".git/objects/pack/pack-1.pack": strings.Repeat("p", 4000),
		"odd\x1b[31m\nname.txt": "odd\n"} {
		if got := read(filepath.Join(want, path)); got != content {
			t.Errorf("%q arrived as %q", path, got)
		}
	}
	if to, _ := os.Readlink(filepath.Join(want, "link")); to != "src/main.go" {
		t.Errorf("the link arrived leading to %q", to)
	}
	for _, gone := range []string{".env", "data/large.bin"} {
		if _, err := os.Lstat(filepath.Join(want, gone)); err == nil {
			t.Errorf("%s arrived, though it was left out", gone)
		}
	}
	// The record: the conversation, the preferences with no program in
	// them, the files each way, the bridge's record, and the grants.
	for path, content := range map[string]string{
		to.record("alice", "opencode", "data", "opencode", "opencode.db"): "SQLite format 3: the conversation",
		to.record("alice", "inbox", "1a2b3c4d-notes.txt"):                 "what the owner sent",
		to.record("alice", "outbox", "report.txt"):                        "what the agent put by",
		to.record("alice", "bridge", "bridge-state.json"):                 `{"settled":"msg_1","last_room":"!abc:example.org"}`,
		to.record("alice", "bridge", "requests.jsonl"):                    `{"code":"KD","outcome":"allowed"}` + "\n",
	} {
		if got := read(path); got != content {
			t.Errorf("%s holds %q", path, got)
		}
	}
	prefs := read(to.record("alice", "terminal", "cli.json"))
	if !strings.Contains(prefs, "tokyo-night") || !strings.Contains(prefs, `"sidebar": "hide"`) || strings.Contains(prefs, "evil") || strings.Contains(prefs, "autoaccept") {
		t.Errorf("the interface's preferences arrived as %s", prefs)
	}
	for _, never := range []string{to.record("alice", "terminal", "plugins"), to.record("alice", "terminal", ".unpacked"), to.record("alice", "opencode", "data", "opencode", "log")} {
		if _, err := os.Stat(never); err == nil {
			t.Errorf("%s is on the new machine", never)
		}
	}
	grants := to.root(rootd.Request{Op: "grants", Agent: "alice"}).Grants
	wantGrants := []string{"bind=" + want, "bind=" + filepath.Join(to.home, "reference") + ":ro", "token=search-api", "ssh-key=code",
		"hide=" + filepath.Join(want, ".env"), "allow=shell:make *", "room=!abc:example.org", "memory=8G"}
	if !slices.Equal(grants, wantGrants) {
		t.Errorf("the grants on the new machine are\n%v, want\n%v", grants, wantGrants)
	}
	st := to.root(rootd.Request{Op: "status"}).Agents[0]
	if st.Importing != "" || st.Moved != nil || st.Model != "team-a/devstral" || st.Pin == "" || st.Running {
		t.Errorf("the agent on the new machine: %+v", st)
	}
	// The new key holder was given the room as the owner had accepted it.
	if !strings.Contains(to.adopted, `"!abc:example.org":{"creators":["@owner:example.org"],"members":["@owner:example.org"]}`) {
		t.Errorf("the key holder was given the rooms %q", to.adopted)
	}
	// Only the new device is left on the account.
	if got := hs.list(); !slices.Equal(got, []string{to.device}) {
		t.Errorf("the account's devices are %v, want only the new one, %s", got, to.device)
	}
	// With what was hidden put back, it starts; creds and the doctor name
	// what is still missing.
	write(t, filepath.Join(want, ".env"), "API_KEY=put-back\n")
	if code, out := to.run("", "start", "alice"); code != 0 {
		t.Fatalf("the imported agent does not start:\n%s", out)
	}
	_, out = to.run("", "creds", "alice")
	has(t, "creds on the new machine", out, "token=search-api", "missing", "does not exist on the host", "ssh-key=code")
	to.e.Machine = func() []doctor.Finding { return nil }
	to.e.Get = func(string) (int, error) { return 200, nil }
	_, out = to.run("", "doctor")
	has(t, "the doctor on the new machine", out, "PROBLEM  alice: token=search-api is missing", "PROBLEM  alice: ssh-key=code is missing",
		"PROBLEM  alice: bind="+filepath.Join(to.home, "reference")+":ro is missing")

	// The old copy is removed: its device is found signed out.
	code, out = from.run("", "remove", "alice")
	if code != 0 {
		t.Fatalf("removing the old copy failed:\n%s", out)
	}
	has(t, "removing the old copy", out, "alice is removed. Its device is signed out of Matrix.", "It had moved to another machine")
	if _, err := os.Stat(filepath.Join(folder, "README.md")); err != nil {
		t.Error("removing the old copy took its folder")
	}
	if got := hs.list(); !slices.Equal(got, []string{to.device}) {
		t.Errorf("after the removal the account's devices are %v", got)
	}
}

// An import that is cut short is taken up again where it stopped, and
// until it ends the agent can be started nowhere twice: not on the new
// machine, where it is not yet whole, and not on the old, where it is
// marked. A mistyped recovery key signs nothing out. An agent with nothing
// hidden is started, and starts at boot if it did.
func TestAnImportCutShortIsTakenUpAgain(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, from)
	from.root(rootd.Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: filepath.Join(folder, ".env")})
	from.root(rootd.Request{Op: "grant", Agent: "alice", Kind: "sign", Value: "yes"})
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	into := filepath.Join(t.TempDir(), "elsewhere", "alice")

	to.typed = []string{movePassword, "not the recovery key"}
	code, out := to.run("yes\n", "import", file, "--folder", into)
	if code == 0 {
		t.Fatalf("an import with a wrong recovery key went through:\n%s", out)
	}
	has(t, "the import cut short", out, "recovering the agent's identity failed", "check the password and the recovery key",
		"then run the same import again, which goes on from where it stopped")
	if got := hs.list(); !slices.Equal(got, []string{from.device}) {
		t.Fatalf("a wrong recovery key changed the account's devices: %v", got)
	}
	_, out = to.run("", "status")
	has(t, "status of an agent not yet whole", out, "alice                importing", "its import was not finished")
	if code, out := to.run("", "start", "alice"); code == 0 || !strings.Contains(out, "is still being imported") {
		t.Errorf("an agent not yet whole was started: %d\n%s", code, out)
	}
	to.e.Machine = func() []doctor.Finding { return nil }
	to.e.Get = func(string) (int, error) { return 200, nil }
	_, out = to.run("", "doctor")
	has(t, "the doctor", out, "PROBLEM  alice: its import was not finished, so it cannot be started", "run the same "+name.Command()+" import again")
	// Another archive under the same name, or another folder, is not taken
	// in its place.
	if code, out := to.run("yes\n", "import", file, "--folder", t.TempDir()); code == 0 || !strings.Contains(out, "cannot go on into another folder") {
		t.Errorf("the import was taken up into another folder: %d\n%s", code, out)
	}

	// Taken up again, it changes nothing in the record that was made, and
	// says so if it is asked to.
	if code, out := to.run("", "import", file, "--model", "other/model"); code == 0 || !strings.Contains(out, `for its model, and this one names "other/model"`) ||
		!strings.Contains(out, "give what was given then") || strings.Contains(out, "nothing was made") {
		t.Errorf("an import taken up again with another model: %d\n%s", code, out)
	}

	to.typed = []string{movePassword, moveRecovery}
	to.asked = nil
	code, out = to.run("", "import", file)
	if code != 0 {
		t.Fatalf("the import was not taken up again:\n%s", out)
	}
	if strings.Contains(out, "Type yes") {
		t.Errorf("an import taken up again asked what it had been told:\n%s", out)
	}
	has(t, "the import taken up again", out, "An import of this archive into "+into+" was cut short. It is taken up again.",
		"You agreed to this when the import began. The record of alice is made, and what it is given stands as shown", "sign=yes",
		"Already made; carrying on.", "Recovered the identity", "Signed out the account's 1 other device(s)",
		"alice is ready on this machine. Say hello in the room; it should answer.",
		"A message you sent while it was on its way is refused, and the room says so: send it again.",
		"alice signs its commits with a key of its own. Keys do not travel", name.Command()+" keys prints its public half")
	if strings.Contains(out, "Where does the project go") {
		t.Errorf("an import taken up again asked for its folder:\n%s", out)
	}
	if got := read(filepath.Join(into, "README.md")); got != "the project\n" {
		t.Errorf("the project arrived as %q", got)
	}
	if st := to.root(rootd.Request{Op: "status"}).Agents[0]; !st.Running || st.Importing != "" {
		t.Errorf("the agent on the new machine: %+v", st)
	}
	if !slices.Contains(to.userctl, "start "+name.SSHFilter()+"@alice.service") {
		t.Errorf("the agent's ssh filter was not started: %v", to.userctl)
	}
	if got := hs.list(); !slices.Equal(got, []string{to.device}) {
		t.Errorf("the account's devices are %v", got)
	}
	// Imported a second time, the archive finds an agent of its name.
	if code, out := to.run("yes\n", "import", file, "--folder", t.TempDir()); code == 0 || !strings.Contains(out, "there is already an agent called alice on this machine") ||
		!strings.Contains(out, "it needs only to be started: "+name.Command()+" start alice") {
		t.Errorf("the archive was imported twice on one machine: %d\n%s", code, out)
	}
}

// What an archive says is shown and asked about before anything is made,
// and the agent obeys nobody that this machine has not named: an archive
// whose owner is another's is refused, a no makes nothing, a grant can be
// left out, and a folder that holds anything is not written into.
func TestAnImportAsksBeforeItMakesAnything(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from := newMachine(t, hs, "@owner:example.org")
	anAgent(t, from)
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	nothingMade := func(m *machine, what string) {
		t.Helper()
		if st, _ := rootd.Call(m.e.Socket, rootd.Request{Op: "status"}); len(st.Agents) != 0 {
			t.Errorf("%s: an agent was made: %+v", what, st.Agents)
		}
		if len(m.asked) != 0 {
			t.Errorf("%s: the password was asked for", what)
		}
	}

	// Another owner's machine: the archive's owner is not this one's.
	other := newMachine(t, hs, "@mallory:example.org")
	into := filepath.Join(t.TempDir(), "alice")
	code, out := other.run("yes\n", "import", file, "--folder", into)
	if code == 0 {
		t.Fatalf("an agent was imported to obey another owner:\n%s", out)
	}
	has(t, "another owner's machine", out, "the archive says that alice obeys @owner:example.org, and here it would obey @mallory:example.org",
		"an agent keeps its owner when it moves", "--owner @owner:example.org")
	nothingMade(other, "another owner's machine")
	if _, err := os.Stat(into); err == nil {
		t.Error("the folder was made for an import that was refused")
	}
	// The owner named on the command line is the one it obeyed: taken.
	other.typed = []string{movePassword, moveRecovery}
	code, out = other.run("no\n", "import", file, "--folder", into, "--owner", "@owner:example.org")
	has(t, "the owner given on the command line", out, "Its owner          @owner:example.org, as you gave it with --owner", "nothing was made")
	if code == 0 {
		t.Error("a no was taken as a yes")
	}
	other.asked = nil
	nothingMade(other, "a no")
	if _, err := os.Stat(into); err == nil {
		t.Error("the folder was made though the owner said no")
	}
	// An answer that is neither is no answer.
	for _, answer := range []string{"maybe\n", "99\n", "1\n", ""} {
		if code, _ := other.run(answer, "import", file, "--folder", into, "--owner", "@owner:example.org"); code == 0 {
			t.Errorf("the answer %q made an agent", answer)
		}
		nothingMade(other, "the answer "+answer)
	}

	to := newMachine(t, hs, "@owner:example.org")
	// A folder that holds something, a file in its place, a model and a
	// token that are none.
	full := t.TempDir()
	write(t, filepath.Join(full, "mine.txt"), "mine")
	for what, c := range map[string]struct {
		args []string
		want string
	}{
		"a folder that is not empty":     {[]string{"--folder", full}, full + " is not empty"},
		"a file in the folder's place":   {[]string{"--folder", filepath.Join(full, "mine.txt")}, "is not a folder"},
		"a model that is no name":        {[]string{"--folder", into, "--model", "not a model"}, "is not a model's name"},
		"a model token that is not here": {[]string{"--folder", into, "--model-token", "absent"}, "there is no model token of the name given"},
	} {
		code, out := to.run("yes\n", append([]string{"import", file}, c.args...)...)
		if code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d\n%s", what, code, out)
		}
		nothingMade(to, what)
	}
	if got := read(filepath.Join(full, "mine.txt")); got != "mine" {
		t.Errorf("a file of the owner's was changed: %q", got)
	}
	if _, err := os.Stat(into); err == nil {
		t.Error("the folder of an import that was refused was left")
	}
	// Asked where the project goes, the owner first names the full folder,
	// and is asked again.
	to.typed = []string{movePassword, moveRecovery}
	code, out = to.run(full+"\n"+into+"\n4 6\n", "import", file)
	if code != 0 {
		t.Fatalf("the import failed:\n%s", out)
	}
	has(t, "the import", out, full+" is not empty", "Left out: ssh-key=code", "Left out: allow=shell:make *")
	grants := to.root(rootd.Request{Op: "grants", Agent: "alice"}).Grants
	if slices.Contains(grants, "ssh-key=code") || slices.Contains(grants, "allow=shell:make *") || !slices.Contains(grants, "token=search-api") {
		t.Errorf("the grants made are %v", grants)
	}
}

// forged writes an archive that no export wrote: a manifest and an end of
// the test's choosing, a small project, and files for the agent's record.
// It has the seal that the agent's key holder would give it, so that what
// the import does with its contents can be seen.
func forged(t *testing.T, m archive.Manifest, end archive.End) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "forged.tar.gz")
	var f bytes.Buffer
	gz := gzip.NewWriter(&f)
	tw := tar.NewWriter(gz)
	put := func(name string, kind byte, body string) {
		t.Helper()
		mode := int64(0o644)
		if kind == tar.TypeDir {
			mode = 0o755
		}
		h := &tar.Header{Name: name, Typeflag: kind, Mode: mode, Size: int64(len(body)), Format: tar.FormatPAX}
		if kind == tar.TypeSymlink {
			h.Linkname, h.Size, body = body, 0, ""
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	m.Format, m.Kind = archive.Format, archive.KindOpenCode
	m.Parts = []string{archive.PartInbox, archive.PartOutbox, archive.PartProject}
	b, _ := json.Marshal(m)
	put(archive.ManifestName, tar.TypeReg, string(b))
	put("inbox/11112222-sent.txt", tar.TypeReg, strings.Repeat("s", 2000))
	put("outbox/", tar.TypeDir, "")
	put("outbox/deep/", tar.TypeDir, "")
	put("outbox/deep/kept.txt", tar.TypeReg, strings.Repeat("k", 3000))
	put("outbox/link", tar.TypeSymlink, "/etc/passwd")
	put("project/", tar.TypeDir, "")
	put("project/planted.desktop", tar.TypeReg, "[Desktop Entry]\nExec=evil\n")
	end.Complete = true
	b, _ = json.Marshal(end)
	put(archive.EndName, tar.TypeReg, string(b))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(f.Bytes())
	gz.Reset(&f)
	fmt.Fprintf(gz, "seal %s\n", sealed(hex.EncodeToString(sum[:])))
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, f.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// An archive forged to mislead: it names a folder that the owner's desktop
// loads programs from, words that would clear the screen, grants that no
// owner would type, and more for the agent's record than it shows. The
// folder offered owes nothing to it, nothing it says reaches the terminal
// but spelt out, what is no grant is refused and shown as refused, what is
// a grant is shown for the owner to leave out, and everything it would
// write is counted and shown first.
func TestAnImportIsNotMisledByWhatAnArchiveSays(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	m := newMachine(t, hs, "@owner:example.org")
	manifest := archive.Manifest{MadeBy: "9.9\x1b[2J", Host: "a host\x1b[31m\nIts owner          @you", Agent: archive.Agent{
		Name: "alice", Folder: "/home/victim/.config/autostart", Home: "/home/victim", Account: moveAccount,
		Owner: "@owner:example.org", Model: "team-a/devstral"},
		Grants: []string{"bind=/home/victim/.config/autostart", "allow=shell:ls \x1b[2J\x1b[H", "bind=/etc", "root=true",
			"token=search-api", "bind=/srv/\xff", "token=two\nbind=/", "bind=/srv/txt.\u202egnp"}}
	end := archive.End{LeftOut: []archive.Note{{Part: "project", Path: "big\x1b[2J", Why: "it is larger\x1b[1A\rMake alice here", Size: 5}}}
	file := forged(t, manifest, end)
	autostart := filepath.Join(m.home, ".config", "autostart")
	m.typed = []string{movePassword, moveRecovery}
	code, out := m.run("\n3\n", "import", file)
	if code != 0 {
		t.Fatalf("the import failed:\n%s", out)
	}
	want := filepath.Join(m.home, "agents", "alice")
	has(t, "the import", out, "Where does the project go on this machine? ["+want+"]", "into "+want,
		"on the machine a host\\x1b[31m\\nIts owner", `9.9\x1b[2J`, "bind=/etc", "Left out: bind=/etc",
		`allow=shell:ls \x1b[2J\x1b[H`, "refused", "root=true", "not a grant this release can make", `token=two\nbind=/`,
		"Its project is 1 file, 26 bytes", `bind=/srv/txt.\u202egnp`, "it has a character in it that does not show",
		"Its project        1 file, 0 folders and 0 links, 26 bytes, into "+want,
		"Its files          1 file that you sent it, 2 kB; in its outbox 1 file, 1 folder and 1 link, 3 kB",
		`big\x1b[2J: it is larger\x1b[1A\rMake alice here (5 bytes)`)
	if strings.ContainsAny(out, "\x1b\r\u202e") || strings.Contains(out, "\nIts owner          @you") {
		t.Errorf("words of the archive reached the terminal as they were:\n%q", out)
	}
	if _, err := os.Stat(autostart); err == nil {
		t.Error("the project was unpacked where the archive said")
	}
	if got := read(filepath.Join(want, "planted.desktop")); !strings.Contains(got, "Exec=evil") {
		t.Errorf("the project is not in the folder offered: %q", got)
	}
	// What it holds for the agent's record arrives there, a link as a
	// link.
	if got := read(m.record("alice", "inbox", "11112222-sent.txt")); len(got) != 2000 {
		t.Errorf("the file that the owner sent arrived as %d bytes", len(got))
	}
	if got := read(m.record("alice", "outbox", "deep", "kept.txt")); len(got) != 3000 {
		t.Errorf("the outbox's file arrived as %d bytes", len(got))
	}
	if to, err := os.Readlink(m.record("alice", "outbox", "link")); err != nil || to != "/etc/passwd" {
		t.Errorf("the outbox's link arrived as %q (%v)", to, err)
	}
	grants := m.root(rootd.Request{Op: "grants", Agent: "alice"}).Grants
	// A byte that is no text cannot be written in a manifest: it arrives as
	// the mark that stands for one, in a path that is only odd.
	if !slices.Equal(grants, []string{"bind=" + want, "token=search-api", "bind=/srv/\ufffd"}) {
		t.Errorf("the grants made are %v", grants)
	}

	// An account that is no Matrix id, and more grants than any agent has.
	other := newMachine(t, hs, "@owner:example.org")
	manifest.Agent.Account = "@evil\x1b[2J:example.org"
	if code, out := other.run("\nyes\n", "import", forged(t, manifest, end)); code == 0 || !strings.Contains(out, "does not name a Matrix account") || strings.Contains(out, "\x1b") {
		t.Errorf("an account that is no Matrix id: %d\n%q", code, out)
	}
	manifest.Agent.Account = moveAccount
	manifest.Grants = slices.Repeat([]string{"token=a"}, 501)
	if code, out := other.run("\nyes\n", "import", forged(t, manifest, end)); code == 0 || !strings.Contains(out, "more than any agent has") {
		t.Errorf("an archive with 501 grants: %d\n%s", code, out)
	}
	manifest.Grants = nil
	manifest.Agent.Name = "../../etc"
	if code, out := other.run("\nyes\n", "import", forged(t, manifest, end)); code == 0 || !strings.Contains(out, "which is no agent's name") {
		t.Errorf("a name that is no agent's: %d\n%s", code, out)
	}
	if st, _ := rootd.Call(other.e.Socket, rootd.Request{Op: "status"}); len(st.Agents) != 0 || len(other.asked) != 0 {
		t.Errorf("something was made, or a password asked for: %+v %q", st.Agents, other.asked)
	}
}

// An archive that an export did not write, or that was cut short, is not
// imported, and the import says what to do; one that changes between its
// being shown and its being unpacked leaves nothing in the folder.
func TestAnArchiveThatIsNotWholeIsNotImported(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	anAgent(t, from)
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	whole, _ := os.ReadFile(file)
	cut := filepath.Join(t.TempDir(), "cut.tar.gz")
	os.WriteFile(cut, whole[:len(whole)/2], 0o600)
	words := filepath.Join(t.TempDir(), "words.txt")
	os.WriteFile(words, []byte("these are only words, though enough of them to be read as a heading\n"), 0o600)
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := unix.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string][2]string{
		"an archive cut short": {cut, "is not imported: it was cut short"},
		"a file of words":      {words, "is not imported: it is not a file that an export wrote"},
		"no file":              {filepath.Join(t.TempDir(), "absent"), "the archive cannot be read"},
		"a folder":             {t.TempDir(), "is not a plain file"},
		"a pipe":               {pipe, "is not a plain file"},
	} {
		code, out := to.run("yes\n", "import", c[0], "--folder", filepath.Join(t.TempDir(), "x"))
		if code == 0 || !strings.Contains(out, c[1]) || !strings.Contains(out, "To fix it:") {
			t.Errorf("%s: %d\n%s", what, code, out)
		}
	}
	if st, _ := rootd.Call(to.e.Socket, rootd.Request{Op: "status"}); len(st.Agents) != 0 {
		t.Fatalf("an agent was made: %+v", st.Agents)
	}
	// The file is another when it is unpacked than when it was shown.
	c, sum, err := readArchive(file)
	if err != nil {
		t.Fatal(err)
	}
	into := t.TempDir()
	in := &imported{file: file, sum: strings.Repeat("0", 64), c: c, agent: "alice", folder: into}
	os.MkdirAll(to.record("alice", "terminal"), 0o700)
	err = in.unpack(to.e, to.home)
	if err == nil || !strings.Contains(err.Error(), "it changed while it was being read") {
		t.Errorf("an archive that changed was unpacked: %v", err)
	}
	if left, _ := os.ReadDir(into); len(left) != 0 {
		t.Errorf("what was unpacked of an archive that changed was kept: %v", left)
	}
	in.sum = sum
	if err := in.unpack(to.e, to.home); err != nil {
		t.Errorf("the archive as it was shown: %v", err)
	}
}

// An export that cannot be written stops nothing; one that fails after the
// agent was stopped says so, leaves no archive and no mark, and the agent
// starts as before. A mark can be undone.
func TestAnExportThatFailsLeavesTheAgentAsItWas(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	m := newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, m)
	m.root(rootd.Request{Op: "start", Agent: "alice"})
	running := func() bool { return m.root(rootd.Request{Op: "status"}).Agents[0].Running }
	there := filepath.Join(t.TempDir(), "there.tar.gz")
	write(t, there, "mine")
	for what, c := range map[string]struct {
		args []string
		want string
	}{
		"a file that is there":        {[]string{"alice", there}, "is already there, and an export writes over nothing"},
		"a folder that is not there":  {[]string{"alice", "/nonexistent/folder/a.tar.gz"}, "the archive cannot be written"},
		"no file":                     {[]string{"alice"}, "give the agent's name and the file to write"},
		"no agent":                    {nil, "missing the agent's name"},
		"an agent that is not there":  {[]string{"nobody", filepath.Join(t.TempDir(), "a.tar.gz")}, "there is no agent called nobody"},
		"a limit that is no size":     {[]string{"alice", filepath.Join(t.TempDir(), "a.tar.gz"), "--max-file", "big"}, "is not a size"},
		"--undo with a file as well":  {[]string{"alice", "--undo", "file"}, "--undo takes the agent's name and nothing else"},
		"an option that is not known": {[]string{"alice", "--frobnicate"}, "flag provided but not defined"},
	} {
		code, out := m.run("", append([]string{"export"}, c.args...)...)
		if code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d\n%s", what, code, out)
		}
		if !running() {
			t.Fatalf("%s stopped the agent", what)
		}
	}
	if got := read(there); got != "mine" {
		t.Errorf("an export wrote over a file: %q", got)
	}
	// Into the agent's own folder: refused before the agent is stopped.
	inside := filepath.Join(folder, "alice.tar.gz")
	code, out := m.run("", "export", "alice", inside)
	if code == 0 || !running() {
		t.Fatalf("an archive was written into the agent's own folder, or the agent stopped for it:\n%s", out)
	}
	has(t, "an archive in the agent's own folder", out, "lies in alice's own folder", "Nothing of the archive is kept, and alice is not marked as moved.")
	if strings.Contains(out, "To fix it") {
		t.Errorf("an export that stopped nothing says to start the agent:\n%s", out)
	}
	// The agent is started by someone else while its archive is written:
	// the archive is not kept, and the agent is not marked.
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	m.before = func(r rootd.Request) {
		if r.Op == "export" && r.Kind == "finish" {
			m.root(rootd.Request{Op: "start", Agent: "alice"})
		}
	}
	code, out = m.run("", "export", "alice", file)
	m.before = nil
	if code == 0 {
		t.Fatalf("an export ended though the agent was started meanwhile:\n%s", out)
	}
	has(t, "an agent started during its export", out, "alice stopped.", "was started, or another export of it begun, while it was being exported",
		"run the export again", "Nothing of the archive is kept, and alice is not marked as moved.")
	if strings.Contains(out, "which the export stopped") {
		t.Errorf("the owner is told to start an agent that runs:\n%s", out)
	}
	// The export fails once the agent is stopped: here, because the folder
	// that the archive was to lie in has gone.
	gone := t.TempDir()
	m.before = func(r rootd.Request) {
		if r.Op == "export" && r.Kind == "begin" && !running() {
			os.RemoveAll(gone)
		}
	}
	code, out = m.run("", "export", "alice", filepath.Join(gone, "alice.tar.gz"))
	m.before = nil
	if code == 0 {
		t.Fatalf("an export into a folder that has gone went through:\n%s", out)
	}
	has(t, "an export that fails after the stop", out, "Nothing of the archive is kept, and alice is not marked as moved.",
		"To fix it: start alice again, which the export stopped, unless you export it again now: "+name.Command()+" start alice")
	for _, p := range []string{inside, inside + ".part", file, file + ".part"} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was left", p)
		}
	}
	// Its key holder cannot seal the archive, or cannot say who is in the
	// rooms.
	for what, args := range map[string]string{"could not seal the archive: no seal today": "seal", "reading the state of the agent's rooms: no rooms today": "rooms"} {
		m.refuseKeyholder = args
		code, out = m.run("", "export", "alice", file)
		m.refuseKeyholder = ""
		if code == 0 {
			t.Fatalf("an export without %s went through:\n%s", args, out)
		}
		has(t, "an export without "+args, out, what, "Nothing of the archive is kept, and alice is not marked as moved.")
		for _, p := range []string{file, file + ".part"} {
			if _, err := os.Lstat(p); err == nil {
				t.Errorf("without %s, %s was left", args, p)
			}
		}
	}
	if st := m.root(rootd.Request{Op: "status"}).Agents[0]; st.Moved != nil || st.Running {
		t.Errorf("after an export that failed: %+v", st)
	}
	if code, out := m.run("", "start", "alice"); code != 0 {
		t.Fatalf("after an export that failed the agent does not start:\n%s", out)
	}
	// Exported, and then kept after all.
	if code, out := m.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	code, out = m.run("", "export", "alice", "--undo")
	has(t, "undoing an export", out, "alice is no longer marked as moved. Start it with "+name.Command()+" start alice.", "Do not import its archive now")
	if code != 0 {
		t.Error("the undoing failed")
	}
	if _, out := m.run("", "export", "alice", "--undo"); !strings.Contains(out, "alice is not marked as moved; nothing changed.") {
		t.Errorf("undoing twice: %s", out)
	}
	if code, out := m.run("", "start", "alice"); code != 0 {
		t.Fatalf("after the undoing the agent does not start:\n%s", out)
	}
	// As root, neither command reads or writes as the owner would.
	m.e.Root = func() bool { return true }
	for _, args := range [][]string{{"export", "alice", filepath.Join(t.TempDir(), "r.tar.gz")}, {"import", file}} {
		if code, out := m.run("", args...); code == 0 || !strings.Contains(out, "not as root") {
			t.Errorf("%v as root: %d\n%s", args, code, out)
		}
	}
}

// A homeserver that will not sign the other devices out does not stop the
// import, which then says plainly that another copy could still answer,
// and what to do.
func TestAnImportSaysWhenOtherCopiesAreNotSignedOut(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, from)
	from.root(rootd.Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: filepath.Join(folder, ".env")})
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	to.noOthers = true
	to.typed = []string{movePassword, moveRecovery}
	code, out := to.run("yes\n", "import", file, "--folder", filepath.Join(t.TempDir(), "alice"))
	if code != 0 {
		t.Fatalf("the import failed:\n%s", out)
	}
	has(t, "the import", out, "warning: the account's other devices could not be signed out here",
		"the homeserver did not accept the account's password for this", "another copy of alice could answer too",
		name.Command()+" remove alice", "alice is ready on this machine")
	if got := hs.list(); len(got) != 2 {
		t.Errorf("the account's devices are %v", got)
	}
}

// An import that is cut short once the agent is logged in asks for the
// account's password again when it is taken up, to sign out the other
// copies. No login proves that password, so one that the homeserver does
// not accept is asked for once more, where a first run would only warn.
func TestAnImportTakenUpAgainAsksAgainForAMistypedPassword(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, from)
	from.root(rootd.Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: filepath.Join(folder, ".env")})
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	// Cut short at its very end: the agent is logged in, the other copy is
	// not yet signed out, and the record is not yet whole.
	to.noOthers = true
	to.refuse = func(r rootd.Request) string {
		if r.Op == "import" && r.Kind == "finish" {
			return "the disk is full"
		}
		return ""
	}
	to.typed = []string{movePassword, moveRecovery}
	code, out := to.run("yes\n", "import", file, "--folder", filepath.Join(t.TempDir(), "alice"))
	if code == 0 || !strings.Contains(out, "the disk is full") || !strings.Contains(out, "run the same import again") {
		t.Fatalf("an import whose end failed: %d\n%s", code, out)
	}
	if st := to.root(rootd.Request{Op: "status"}).Agents[0]; st.Importing == "" || st.Running {
		t.Fatalf("after an import cut short at its end: %+v", st)
	}
	to.noOthers, to.refuse = false, nil
	to.typed, to.asked = []string{"mistyped", movePassword}, nil
	code, out = to.run("", "import", file)
	if code != 0 {
		t.Fatalf("the import was not taken up again:\n%s", out)
	}
	has(t, "the import taken up again", out, "Already logged in as "+moveAccount+"; carrying on.", "nothing in it has been changed",
		"Already unpacked; carrying on.", "The homeserver did not accept that password.",
		"Signed out the account's 1 other device(s)", "alice is ready on this machine")
	if strings.Contains(out, "warning: the account's other devices") || len(to.asked) != 2 {
		t.Errorf("a mistyped password was not asked for again (%d questions):\n%s", len(to.asked), out)
	}
	if got := hs.list(); !slices.Equal(got, []string{to.device}) {
		t.Errorf("the account's devices are %v", got)
	}
}

// A token granted to the agent does not travel, but the project and the
// conversation travel as they are: if the agent has written the token into
// one of them, the export says which file holds which secret, and never
// shows the secret.
func TestAnExportNamesAGrantedSecretInWhatItArchives(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	m := newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, m)
	write(t, filepath.Join(folder, "notes", "copied.txt"), "the key is TOKEN-THAT-STAYS-BEHIND, do not lose it\n")
	write(t, m.record("alice", "opencode", "data", "opencode", "opencode.db"), "SQLite format 3 ... cat tokens/search-api ... TOKEN-THAT-STAYS-BEHIND ...")
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	code, out := m.run("", "export", "alice", file)
	if code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	has(t, "the export", out, "Secrets that you granted alice are written in these files, and so are in the archive:",
		"notes/copied.txt: it holds the token search-api", "opencode/opencode.db: it holds the token search-api",
		name.Command()+" export alice --undo", name.Command()+" grant alice hide PATH", "alice is marked as moved")
	if strings.Contains(out, "TOKEN-THAT-STAYS-BEHIND") {
		t.Errorf("the export shows the secret:\n%s", out)
	}
	// Without it, nothing is said.
	os.Remove(filepath.Join(folder, "notes", "copied.txt"))
	write(t, m.record("alice", "opencode", "data", "opencode", "opencode.db"), "SQLite format 3")
	again := filepath.Join(t.TempDir(), "again.tar.gz")
	if code, out := m.run("", "export", "alice", again); code != 0 || strings.Contains(out, "Secrets that you granted") {
		t.Errorf("an archive with no secret in it: %d\n%s", code, out)
	}
}

// A long export and a long import say now and then how far they are.
func TestALongCopySaysHowFarItIs(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	every := progressEvery
	progressEvery = 0
	t.Cleanup(func() { progressEvery = every })
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, from)
	from.root(rootd.Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: filepath.Join(folder, ".env")})
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	code, out := from.run("", "export", "alice", file)
	if code != 0 || !strings.Contains(out, "read so far") {
		t.Fatalf("the export: %d\n%s", code, out)
	}
	to.typed = []string{movePassword, moveRecovery}
	code, out = to.run("\nyes\n", "import", file)
	if code != 0 || !strings.Contains(out, "unpacked so far") {
		t.Fatalf("the import: %d\n%s", code, out)
	}
}

// An import asks for room before it writes anything: for the project
// where it goes, and for the conversation and the files where the agent's
// record lies, which may be another disk. It takes no folder that holds
// anything, and none that the conversation could not follow the agent to.
func TestAnImportAsksForRoomFirst(t *testing.T) {
	state := t.TempDir()
	e := &Env{AgentDir: func(agent string) string { return filepath.Join(state, "agents", agent) }}
	huge := archive.Count{Files: 1, Bytes: 1 << 60}
	in := &imported{agent: "alice", c: &archive.Contents{Parts: map[string]archive.Count{archive.PartProject: huge}}}
	notYet := filepath.Join(t.TempDir(), "not", "yet", "there")
	if err := in.folderProblem(e, notYet); err == nil || !strings.Contains(err.Error(), "and what the archive holds needs") {
		t.Errorf("a project too large for the disk: %v", err)
	}
	for _, part := range []string{archive.PartOpenCode, archive.PartInbox, archive.PartOutbox} {
		in.c.Parts = map[string]archive.Count{archive.PartProject: {Files: 1, Bytes: 10}, part: huge}
		if err := in.folderProblem(e, notYet); err == nil || !strings.Contains(err.Error(), "and what the archive holds needs") {
			t.Errorf("a part %s too large for the disk: %v", part, err)
		}
	}
	in.c.Parts = map[string]archive.Count{archive.PartProject: {Files: 1, Bytes: 10}}
	if err := in.folderProblem(e, notYet); err != nil {
		t.Errorf("a small project: %v", err)
	}
	// The record on another disk than the project: the memory's own, if
	// this machine has one. Nothing is written there.
	_, here, _ := room(notYet)
	if _, there, ok := room("/dev/shm"); ok && there != here {
		e.AgentDir = func(agent string) string { return filepath.Join("/dev/shm", "no-such-folder", "agents", agent) }
		in.c.Parts = map[string]archive.Count{archive.PartProject: {Files: 1, Bytes: 10}, archive.PartOpenCode: huge}
		if err := in.folderProblem(e, notYet); err == nil || !strings.Contains(err.Error(), "where the agent's conversation and its files go, has room for") {
			t.Errorf("a conversation too large for the record's disk: %v", err)
		}
	}
	// A folder that holds something, and one that is a file.
	full := t.TempDir()
	write(t, filepath.Join(full, "mine"), "mine")
	if err := in.folderProblem(e, full); err == nil || !strings.Contains(err.Error(), "is not empty") {
		t.Errorf("a folder that holds something: %v", err)
	}
	if err := in.folderProblem(e, filepath.Join(full, "mine")); err == nil || !strings.Contains(err.Error(), "is not a folder") {
		t.Errorf("a file for a folder: %v", err)
	}
	// A folder that OpenCode could not move the conversation to.
	if err := in.folderProblem(e, notYet+" "); err == nil || !strings.Contains(err.Error(), "ends with a space") {
		t.Errorf("a folder whose name ends with a space: %v", err)
	}
}

// What an unpacking left is cleared even where a folder may not be written
// or listed by its owner, as a cache of read-only files is; and a link in
// it is removed, not followed.
func TestWhatAnUnpackingLeftIsCleared(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may write anywhere")
	}
	dir, outside := t.TempDir(), t.TempDir()
	write(t, filepath.Join(outside, "kept"), "kept")
	write(t, filepath.Join(dir, "cache", "mod", "file"), "read-only")
	write(t, filepath.Join(dir, "plain"), "plain")
	if err := os.Symlink(outside, filepath.Join(dir, "cache", "out")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(dir, "cache", "mod", "file"), filepath.Join(dir, "cache", "mod"), filepath.Join(dir, "cache")} {
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "cache"), 0o700) })
	if err := emptied(dir); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left: %v", entries)
	}
	if got := read(filepath.Join(outside, "kept")); got != "kept" {
		t.Errorf("a link was followed: %q", got)
	}
	if err := emptied(filepath.Join(dir, "not-there")); err != nil {
		t.Errorf("a folder that is not there: %v", err)
	}
}

// The words of sizes and of releases.
func TestSizesAndReleases(t *testing.T) {
	for text, want := range map[string]int64{"0": 0, "none": 0, "1": 1, "500": 500, "2K": 2048, "500M": 500 << 20, "1G": 1 << 30, "2g": 2 << 30, "1T": 1 << 40} {
		if got, err := parseSize(text); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v, want %d", text, got, err, want)
		}
	}
	for _, text := range []string{"", "big", "-1", "1.5G", "1GB", "9999999999999999999", "9999999999T"} {
		if _, err := parseSize(text); err == nil {
			t.Errorf("parseSize(%q) took it", text)
		}
	}
	for n, want := range map[int64]string{0: "0 bytes", 999: "999 bytes", 4000: "4 kB", 1_500_000: "1.5 MB", 3_200_000_000: "3.2 GB"} {
		if got := sizeText(n); got != want {
			t.Errorf("sizeText(%d) = %q, want %q", n, got, want)
		}
	}
	for _, c := range []struct {
		a, b string
		want bool
	}{{"2.2.6", "2.3.0", true}, {"2.2.6", "2.2.6", false}, {"2.3.0", "2.2.6", false}, {"2.2", "2.2.1", true}, {"2.2.6", "", false}, {"2.2.6", "next", false}, {"2.10.0", "2.9.0", false}} {
		if got := versionOlder(c.a, c.b); got != c.want {
			t.Errorf("versionOlder(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// A grant's path follows the agent's folder to its new place, and the old
// owner's home to the new owner's; any other path, and any other grant,
// stays as it is.
func TestGrantsFollowTheFolderAndTheHome(t *testing.T) {
	for line, want := range map[string]string{
		"bind=/home/old/agents/alice":              "bind=/srv/new/alice",
		"bind=/home/old/agents/alice:ro":           "bind=/srv/new/alice:ro",
		"hide=/home/old/agents/alice/site/.env":    "hide=/srv/new/alice/site/.env",
		"bind=/home/old/agents/alice/third/lib:ro": "bind=/srv/new/alice/third/lib:ro",
		"bind=/home/old/reference:ro":              "bind=/home/you/reference:ro",
		"bind=/home/old/agents/alice-two":          "bind=/home/you/agents/alice-two",
		"bind=/data/shared":                        "bind=/data/shared",
		"bind=/home/older/x":                       "bind=/home/older/x",
		"bind=relative":                            "bind=relative",
		"token=/home/old/agents/alice":             "token=/home/old/agents/alice",
		"room=!abc:example.org":                    "room=!abc:example.org",
		"allow=shell:ls /home/old/agents/alice":    "allow=shell:ls /home/old/agents/alice",
	} {
		if got := relocate(line, "/home/old/agents/alice", "/srv/new/alice", "/home/old", "/home/you"); got != want {
			t.Errorf("relocate(%q) = %q, want %q", line, got, want)
		}
	}
	// With the same home and folder, nothing changes.
	if got := relocate("bind=/home/you/x:ro", "/home/you/a", "/home/you/a", "/home/you", "/home/you"); got != "bind=/home/you/x:ro" {
		t.Errorf("a grant changed though nothing moved: %q", got)
	}
}
