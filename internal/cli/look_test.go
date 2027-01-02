package cli

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"smith/internal/config"
	"smith/internal/doctor"
	"smith/internal/name"
	"smith/internal/pin"
	"smith/internal/rootd"
)

// spy stands in for systemd, for the programs that make accounts, and for
// the network, and notes whatever it is asked to change.
type spy struct {
	mu     sync.Mutex
	active map[string]bool
	did    []string
	// let, if set, is what requests go out by after all.
	let http.RoundTripper
}

func (s *spy) note(what string) {
	s.mu.Lock()
	s.did = append(s.did, what)
	s.mu.Unlock()
}

func (s *spy) changes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.did)
}

// Run answers what the root service asks of systemd: how a service stands,
// which changes nothing, and everything else, which it notes.
func (s *spy) Run(_ context.Context, argv ...string) ([]byte, error) {
	if len(argv) > 2 && argv[0] == "systemctl" && (argv[1] == "is-active" || argv[1] == "is-enabled") {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case !s.active[argv[2]]:
			return []byte("inactive\n"), errors.New("exit status 3")
		case argv[1] == "is-enabled":
			return []byte("enabled\n"), nil
		}
		return []byte("active\n"), nil
	}
	s.note(strings.Join(argv, " "))
	if argv[len(argv)-1] == "whoami" {
		if slices.ContainsFunc(argv, func(a string) bool { return strings.HasSuffix(a, "-half-made") }) {
			return []byte(`{"logged_in":false}` + "\n"), nil
		}
		return []byte(`{"logged_in":true,"owner":"@owner:example.org"}` + "\n"), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, unit := range argv[2:] {
		switch argv[1] {
		case "start", "enable":
			s.active[unit] = true
		case "stop", "disable":
			delete(s.active, unit)
		}
	}
	return nil, nil
}

func (s *spy) Create(_ context.Context, u string) error { s.note("made the account " + u); return nil }
func (s *spy) Remove(_ context.Context, u string) error {
	s.note("removed the account " + u)
	return nil
}
func (s *spy) Lookup(string) (int, int, error) { return os.Getuid(), os.Getgid(), nil }

// RoundTrip lets nothing out, and notes that it was tried.
func (s *spy) RoundTrip(r *http.Request) (*http.Response, error) {
	if s.let != nil {
		return s.let.RoundTrip(r)
	}
	s.note("sent " + r.Method + " " + r.URL.String())
	return nil, errors.New("there is no network in this test")
}

// watched is a machine with agents of every kind on it, on which everything
// that a command could change can be seen to have changed or not.
type watched struct {
	*machine
	spy     *spy
	folder  string // alice's
	scratch string
	archive string // of an agent called alice, from another machine
	began   map[string]string
	did     int
	asked   []rootd.Request
}

// programsNoted are the programs that a command could run to change the
// machine: in the test each is a script that notes that it was run.
var programsNoted = []string{"systemctl", "systemd-run", "groupadd", "useradd", "userdel", "usermod", "gpasswd", "journalctl", "loginctl", "machinectl", "curl"}

func newWatched(t *testing.T, archive string) *watched {
	t.Helper()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	w := &watched{machine: newMachine(t, &homeserver{}, "@owner:example.org"), spy: &spy{active: map[string]bool{}}, scratch: t.TempDir(), archive: archive}
	w.service.Units, w.service.Accounts = w.spy, w.spy
	release := pin.Release{Version: "9.9.9", Size: 1, SHA256: strings.Repeat("0", 64), URL: "http://claude.invalid/claude"}
	w.service.ClaudeCode = &release
	w.service.Config.Judge = config.Judge{Model: "judge-model"}
	write(t, rootd.ClaudeBinary(w.state, release), "#!/bin/sh\n")

	bin := t.TempDir()
	for _, p := range programsNoted {
		if err := os.WriteFile(filepath.Join(bin, p), []byte("#!/bin/sh\necho \"${0##*/} $*\" >> "+bin+"/ran\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	was := http.DefaultTransport
	http.DefaultTransport = w.spy
	t.Cleanup(func() { http.DefaultTransport = was })
	t.Setenv("SUDO_USER", "")
	t.Chdir(w.scratch)

	w.e.Machine = func() []doctor.Finding { return []doctor.Finding{{OK: true, What: "systemd 257"}} }
	w.e.Get = func(string) (int, error) { return 200, nil }
	// Whatever groups the machine has that the test runs on, this one has
	// not got the program's.
	w.e.Group = func(string) (bool, []string) { return false, nil }
	// Nor is anything that the program may have there looked at.
	w.e.StateDir, w.service.Standing = w.state, filepath.Join(w.scratch, "no-standing-instructions")
	w.e.ClaudeDir = func(agent string) string { return w.record(agent, "claude") }
	// The box's terminal is there while alice runs, and notes who comes.
	dir, err := os.MkdirTemp("", "lk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			w.spy.note("somebody came to the box's terminal")
			c.Close()
		}
	}()
	w.e.AttachSocket = func(agent string) string {
		if agent == "alice" {
			return filepath.Join(dir, "a")
		}
		return filepath.Join(dir, "none")
	}
	w.e.UserCtl = func(args ...string) ([]byte, error) {
		if args[0] != "is-active" {
			w.spy.note("systemctl --user " + strings.Join(args, " "))
		}
		return nil, nil
	}

	w.folder = anAgent(t, w.machine)
	w.root(rootd.Request{Op: "new", Agent: "bob", Folder: t.TempDir()})
	w.root(rootd.Request{Op: "account", Kind: "set", Agent: "bob", Value: "@agent.bob:example.org"})
	w.root(rootd.Request{Op: "new", Agent: "half-made", Folder: t.TempDir()})
	w.root(rootd.Request{Op: "new", Agent: "job", Folder: t.TempDir(), Program: &rootd.Program{Kind: rootd.OwnProgram, Path: "/usr/bin/sleep", Args: []string{"60"}}})
	w.root(rootd.Request{Op: "new", Agent: "cc", Folder: t.TempDir(), Program: &rootd.Program{Kind: rootd.ClaudeCode}})
	for _, a := range []string{"alice", "bob"} {
		write(t, w.record(a, "keyholder", "version"), "1\n")
	}
	write(t, w.record("cc", "claude", ".credentials.json"), `{"a":"login"}`)
	config := filepath.Join(w.home, ".config", name.Name)
	write(t, filepath.Join(config, "bundles", "forge"), "# forge: the forge's token\ntoken=forge\nenv=FORGE=token:forge\n")
	write(t, filepath.Join(config, "tokens", "forge"), "a-token-of-the-forge")
	write(t, filepath.Join(config, "profiles", "alice"), "bundle=forge\nbind=~/reference\nhide=~/reference/hidden\nmemory=4G\ncpus=2\n")
	write(t, filepath.Join(w.home, "reference", "hidden"), "hidden")
	write(t, filepath.Join(w.home, ".ssh", "id_ed25519-code.pub"), "ssh-ed25519 AAAA code\n")
	write(t, filepath.Join(config, "registration-secret"), "a-registration-secret")
	os.Chmod(filepath.Join(config, "registration-secret"), 0o600)
	w.before = func(r rootd.Request) {
		w.spy.mu.Lock()
		w.asked = append(w.asked, r)
		w.spy.mu.Unlock()
	}
	return w
}

// begin takes note of how everything stands, and since says what has
// changed from then on.
func (w *watched) begin() {
	w.t.Helper()
	w.began, w.did = w.everything(), len(w.spy.changes())
	w.spy.mu.Lock()
	w.asked = nil
	w.spy.mu.Unlock()
}

func (w *watched) since() []string {
	w.t.Helper()
	now := w.everything()
	var out []string
	for p, was := range w.began {
		if now[p] != was {
			out = append(out, p+" was changed or removed")
		}
	}
	for p := range now {
		if _, ok := w.began[p]; !ok {
			out = append(out, p+" was made")
		}
	}
	slices.Sort(out)
	return append(out, w.spy.changes()[w.did:]...)
}

// everything is every file on the machine that a command could reach, with
// what the kernel notes of it whenever it changes in any way, and the boxes
// that run. What the programs noted is a file among them. The files are
// listed by another program, since Go's tests keep a list of every file
// that they open themselves, which would grow beyond what another test here
// lets a file be.
func (w *watched) everything() map[string]string {
	w.t.Helper()
	out := map[string]string{}
	list := exec.Command("find", w.state, w.service.RunDir, w.home, w.scratch, filepath.Dir(w.e.Config), strings.Split(os.Getenv("PATH"), ":")[0],
		"-printf", `%p\t%i %M %s %C@\0`)
	listed, _ := list.Output() // it fails for a folder that no one may list, and goes on
	for _, line := range strings.Split(string(listed), "\x00") {
		path, how, _ := strings.Cut(line, "\t")
		out[path] = how
	}
	if len(out) < 20 {
		w.t.Fatalf("only %d files were found on the machine", len(out))
	}
	engine := w.service.Engine.(*fakeEngine)
	engine.mu.Lock()
	defer engine.mu.Unlock()
	for m, runs := range engine.running {
		out["the box "+m] = fmt.Sprint(runs)
	}
	return out
}

// ran is the name of the last program that a command ran, of those noted.
func (w *watched) ran() string {
	lines := strings.Split(strings.TrimSpace(read(filepath.Join(strings.Split(os.Getenv("PATH"), ":")[0], "ran"))), "\n")
	program, _, _ := strings.Cut(lines[len(lines)-1], " ")
	return program
}

// looked is a command run as a look, in some scene.
type looked struct {
	scene func(w *watched)
	args  []string
	// says are parts of what it must say.
	says []string
	// root runs it as root, as set-up is.
	root bool
	// undone says why the command is not then run for real here. Without a
	// reason, it is, and must change something.
	undone string
	// answers are what its owner types when it is run for real.
	answers string
}

// needsPeople is why a command that waits for its owner in Element is not
// run for real in these tests; test/install does it on a machine.
const needsPeople = "it waits for its owner in Element"

func lookedAt() map[string][]looked {
	runs := func(agent string) func(*watched) {
		return func(w *watched) { w.root(rootd.Request{Op: "start", Agent: agent}) }
	}
	judged := func(w *watched) { w.root(rootd.Request{Op: "judge", Agent: "alice", Value: rootd.JudgeRecord}) }
	folder := "/usr/share" // any folder that is there
	c := name.Command()
	return map[string][]looked{
		"setup": {
			{args: []string{"setup"}, root: true, undone: "it needs root", says: []string{
				"Would ask: The Matrix homeserver's address (https://…), and offer https://matrix.example.org, which is taken here.",
				"Would create the group " + c + ".", "Would download OpenCode ", "Would write this to ", `owner = "@owner:example.org"`, "Would write in /etc/systemd/system: ",
				"Would have systemd read its units again.", "Would start the root service's socket, now and at every boot.",
				"Would restart the root service if it runs",
				"Would download Claude Code ", "Would remove Claude Code 9.9.9, which "}},
			{args: []string{"setup", "--keep"}, root: true, undone: "it needs root", says: []string{"Would download OpenCode "}},
			{args: []string{"setup", "--owner", "@other:example.org", "--homeserver", "https://other.example.org", "--endpoint", "https://models.example.org/v1"}, root: true,
				undone: "it needs root", says: []string{`owner = "@other:example.org"`, `homeserver = "https://other.example.org"`}},
			{scene: func(w *watched) {
				write(w.t, filepath.Join(w.state, "opencode", pin.OpenCode.Version, "opencode"), "OpenCode, that is there already")
				os.Remove(w.e.Config)
			}, args: []string{"setup"}, root: true, undone: "it needs root", says: []string{
				"Would ask: Your Matrix id (@you:server).", "Would write your answers to "}},
		},
		"new": {
			{args: []string{"new", "carol", "--folder", folder}, undone: needsPeople, says: []string{"1. Making the agent's record and accounts.",
				"   Would make the record of carol, which works in /usr/share with the model default-model.", "   Would grant carol bind=/usr/share.",
				"   Would make the accounts on this machine that the key holder and the bridge of carol run as, and their folders.",
				"   Would ask for the agent's Matrix account.", "Would wait for you to start a direct chat", "Would have you compare emoji with carol in Element.",
				"Would start the box of carol, its key holder and its bridge.", "Would start the ssh filter of carol"}},
			{args: []string{"new", "carol", "--folder", folder, "--account", "@agent.carol:example.org", "--model", "team-a/gemma", "--registration-secret", "CONFIG/registration-secret"},
				undone: needsPeople, says: []string{"Would make @agent.carol:example.org on the homeserver, choose its password and show it once", "show its recovery key once"}},
			{args: []string{"new", "half-made", "--folder", folder, "--account", "@agent.half:example.org"}, undone: needsPeople, says: []string{
				"Already made; carrying on.", "Would ask for the password of @agent.half:example.org.", "Would start the box of half-made"}},
			{args: []string{"new", "alice", "--folder", folder, "--model", "team-a/gemma"}, says: []string{"Already made; carrying on.",
				"Would have alice use the model team-a/gemma from its next start", "Already logged in as " + moveAccount, "A room is already granted", "Already done", "Would start the box of alice"}},
			{scene: runs("alice"), args: []string{"new", "alice", "--folder", folder}, undone: "it finds nothing to do", says: []string{"alice is running already"}},
			{args: []string{"new", "sleeper", "--folder", folder, "--program", "/usr/bin/sleep", "--", "60", lookOption}, says: []string{
				"Would make the record of sleeper, whose box runs the program /usr/bin/sleep with 60 " + lookOption + " in /usr/share.", "Would start the box of sleeper."}},
			{args: []string{"new", "job", "--folder", folder, "--program", "/usr/bin/sleep", "--", "90"}, says: []string{"Would have the box of job run the program /usr/bin/sleep with 90 from its next start."}},
			{args: []string{"new", "coder", "--folder", folder, "--claude"}, says: []string{"Claude Code 9.9.9 is here already", "Would grant coder claude-login=true."}},
			{scene: func(w *watched) { os.RemoveAll(filepath.Join(w.state, "claude-code")) }, args: []string{"new", "coder", "--folder", folder, "--claude"},
				undone: "there is nothing to fetch it from", says: []string{"Would fetch Claude Code 9.9.9, about 0 MB, and check it against its checksum."}},
			{args: []string{"new", "coder", "--folder", folder, "--claude", "--account", "@coder:example.org"}, undone: needsPeople, says: []string{"Would log in as @coder:example.org on a new device"}},
			{args: []string{"new", "cc", "--folder", folder, "--claude", "--account", "@cc:example.org"}, undone: needsPeople, says: []string{"Would have the box of cc run Claude Code 9.9.9 from its next start, joined to Matrix.",
				"Would log in as @cc:example.org on a new device", "Would start the box of cc, its key holder and its bridge."}},
		},
		"start": {{args: []string{"start", "alice"}, says: []string{"Would start the box of alice, made afresh with what it is granted.", "Would start the key holder and the bridge of alice.", "Would start the ssh filter of alice"}},
			{args: []string{lookOption, "start", "job"}, says: []string{"Would start the box of job"}}},
		"stop": {{scene: runs("alice"), args: []string{"stop", "alice"}, says: []string{"Would stop the key holder and the bridge of alice.", "Would stop the box of alice, and every process in it.", "Would stop the ssh filter of alice."}},
			{args: []string{"stop", "bob"}, undone: "it asks systemd to stop what does not run", says: []string{"bob is not running."}}},
		"restart": {{scene: runs("alice"), args: []string{"restart", "alice"}, says: []string{"Would stop the box of alice", "Would start the box of alice"}},
			{args: []string{"restart", "bob"}, says: []string{"bob is not running.", "Would start the box of bob"}}},
		"enable":  {{args: []string{"enable", "alice"}, says: []string{"Would have alice start when this machine does.", "Would have the ssh filter of alice start when you log in."}}},
		"disable": {{args: []string{"disable", "alice"}, says: []string{"Would no longer have alice start when this machine does."}}},
		"remove": {{args: []string{"remove", "alice"}, says: []string{"Would sign the device of alice out of Matrix.", "Would no longer have the ssh filter of alice start when you log in, and stop it now.",
			"Would delete the record of alice, ", "its conversation", "Would remove the accounts on this machine"}},
			{args: []string{"remove", "job"}, says: []string{"Would delete the record of job"}}},
		"export": {
			{scene: runs("alice"), args: []string{"export", "alice", "alice.tar.gz", "--max-file", "2K"}, says: []string{"Would stop the box of alice", "Reading what the archive would hold",
				"/alice.tar.gz, which only you could read, with this in it.", "its project, ", "its conversation, as OpenCode keeps it: 33 bytes",
				"data/large.bin: it is larger than the limit (4 kB)", ".env: it is hidden from the agent", "Would have the key holder of alice seal it.", "Would mark alice as moved"}},
			{scene: func(w *watched) {
				write(w.t, filepath.Join(w.folder, "notes.txt"), "the token is TOKEN-THAT-STAYS-BEHIND")
			}, args: []string{"export", "alice", "alice.tar.gz"},
				says: []string{"Secrets that you granted alice are written in these files", "notes.txt", "first change each secret"}},
			{scene: func(w *watched) {
				if code, out := w.run("", "export", "alice", "alice.tar.gz"); code != 0 {
					w.t.Fatal(out)
				}
			}, args: []string{"export", "alice", "--undo"}, says: []string{"Would take away the mark that alice has moved"}},
			{args: []string{"export", "alice", "--undo"}, undone: "it finds nothing to do", says: []string{"alice is not marked as moved"}},
		},
		"import": {{scene: func(w *watched) { w.root(rootd.Request{Op: "remove", Agent: "alice"}); os.RemoveAll(w.folder) }, args: []string{"import", "ARCHIVE"}, undone: "the tests of a move run it for real",
			says: []string{"Would ask where the project goes on this machine, and offer ", "Its Matrix account " + moveAccount, "Would ask you whether to make alice here with all of this",
				"Would make the folder ", "Would make the record of alice, which works in ", "Would ask for the password and the recovery key of " + moveAccount,
				"try the archive's seal", "Would unpack the project into ", "Would unpack the conversation, 33 bytes.", "Would sign out every other device of " + moveAccount,
				"Would leave alice stopped until you have put back what was hidden from it"}}},
		"grant": {{args: []string{"grant", "alice", "token", "forge"}, says: []string{"Would grant alice token=forge, from its next start."}},
			{scene: runs("alice"), args: []string{"grant", "alice", "token", "forge"}, says: []string{"Would grant alice token=forge, at once."}},
			{args: []string{"grant", "alice", "memory", "4G"}, says: []string{"Would take memory=8G from alice, which memory=4G replaces."}},
			{args: []string{"grant", "alice", "memory", "8G"}, undone: "it finds nothing to do", says: []string{"alice already has memory=8G; nothing changed."}},
			{args: []string{"grant", "alice", "bundle", "forge"}, says: []string{"Would grant alice token=forge", "Would grant alice env=FORGE=token:forge"}}},
		"revoke": {{args: []string{"revoke", "alice", "token", "search-api"}, says: []string{"Would take token=search-api from alice, from its next start."}},
			{scene: func(w *watched) { w.root(rootd.Request{Op: "grant", Agent: "alice", Kind: "token", Value: "forge"}) }, args: []string{"revoke", "alice", "bundle", "forge"}, says: []string{"Would take token=forge from alice"}},
			{args: []string{"revoke", "cc", "claude-login", "true"}, says: []string{"Would delete the login that the Claude Code of cc has kept, at once."}}},
		"profile": {{args: []string{"profile", "alice"}, says: []string{"Would grant alice token=forge", "Would grant alice hide="}},
			{args: []string{"profile", "alice", "--replace"}, says: []string{"Would take token=search-api from alice", "Would take memory=8G from alice, which memory=4G replaces."}}},
		"model": {{args: []string{"model", "alice", "team-a/gemma"}, says: []string{"Would have alice use the model team-a/gemma from its next start, where it uses team-a/devstral now."}},
			{args: []string{"model", "alice"}, undone: "it only asks", says: []string{"alice uses team-a/devstral.", "Nothing was changed, and nothing would be."}}},
		"pin": {{args: []string{"pin", "alice", "off"}, says: []string{"Would end the pin of the model of alice from its next start."}},
			{args: []string{"pin", "bob", "vercel", "novita"}, says: []string{"Would pin the model of bob to novita, through Vercel, from its next start.", "pinning through Vercel is alpha"}}},
		"share": {{scene: func(w *watched) {
			for _, a := range []string{"alice", "bob"} {
				write(w.t, w.record(a, "keyholder", "invited.json"), `[{"room": "!shared:example.org", "name": "The workshop"}]`)
			}
		}, args: []string{"share", "alice", "bob"}, answers: "yes\n", says: []string{`You have invited alice, bob to the room "The workshop" (!shared:example.org).`, "Would ask you whether to share it between them",
			"Would grant alice shared-room=!shared:example.org", "Would grant bob shared-room=!shared:example.org"}}},
		"judge": {{args: []string{"judge", "alice", "record"}, says: []string{"Would have a judge record what it would have decided about each request of alice, from its next start."}},
			{scene: judged, args: []string{"judge", "alice", "off"}, says: []string{"Would have no judge record the requests of alice, from its next start."}},
			{args: []string{"judge", "alice"}, undone: "it only asks", says: []string{"alice has no judge.", "Nothing was changed, and nothing would be."}},
			{scene: judged, args: []string{"judge", "alice", lookOption}, undone: "it only asks", says: []string{"alice: a judge records what it would have decided, and decides nothing.", "Nothing is recorded yet."}}},
		"verify": {{scene: func(w *watched) {
			runs("alice")(w)
			w.root(rootd.Request{Op: "remove", Agent: "half-made"})
		}, args: []string{"verify", "alice"}, undone: needsPeople, says: []string{"Would stop the box of alice", "Would have you compare emoji with alice in Element.",
			"Would start the box of alice", "Would have bob take your identity from alice"}},
			{scene: func(w *watched) { w.root(rootd.Request{Op: "remove", Agent: "half-made"}) }, args: []string{"verify", "--from", "alice"}, undone: "it asks each key holder", says: []string{"Would have bob take your identity from alice, unless it trusts that one already."}}},
		"accept": {{scene: func(w *watched) {
			write(w.t, w.record("alice", "keyholder", "suspended.json"), `{"!abc:example.org":{"changes":"somebody joined","digest":"abc"}}`)
		}, args: []string{"accept", "alice"}, undone: "it asks its owner", says: []string{"has changed: somebody joined.", "Would ask you whether to accept it", "Would accept the change to the room"}}},
		"attach": {{scene: runs("alice"), args: []string{"attach", "alice"}, undone: "it needs a terminal", says: []string{"Would join this terminal to what alice runs."}}},
		"shell": {{scene: runs("alice"), args: []string{"shell", "alice"}, undone: "it needs a terminal", says: []string{"Would open a shell in the box of alice."}},
			{scene: runs("alice"), args: []string{"shell", "alice", lookOption, "--", "make", lookOption}, says: []string{"Would run make in the box of alice, and what it does there is its own affair."}}},
		"status": {{args: []string{"status"}, says: []string{"alice"}}}, "requests": {{args: []string{"requests"}, says: []string{"alice: "}}, {args: []string{"requests", "alice"}}},
		"grants":  {{args: []string{"grants", "alice"}, says: []string{"token=search-api"}}},
		"creds":   {{args: []string{"creds"}}, {args: []string{"creds", "alice"}, says: []string{"what it may use"}}},
		"bundles": {{args: []string{"bundles"}, says: []string{"forge"}}}, "doctor": {{args: []string{"doctor"}, says: []string{"The machine"}}},
		"logs": {{args: []string{"logs", "alice"}}}, "keys": {{args: []string{"keys"}}},
		"version": {{args: []string{"version"}, says: []string{c}}}, "--version": {{args: []string{"--version"}}},
		"help": {{args: []string{"help"}, says: []string{lookOption}}}, "--help": {{args: []string{"--help"}}}, "-h": {{args: []string{"-h"}}},
	}
}

// Each command that changes something, run to see only what it would do,
// changes nothing: no file, no box, no account, nothing of systemd's, the
// root service's or the owner's own, and nothing at the homeserver; it asks
// for no password and reads no answer; and it says what it would do. Run
// then without the option, it does change something, so that what was
// compared could have shown it. Every command there is, and every one
// added later, has its place here.
func TestEveryCommandCanBeLookedAt(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	archive := anArchive(t)
	all := lookedAt()
	for _, cmd := range commandsRun(t) {
		cases, tried := all[cmd]
		changes, known := commands[cmd]
		if !tried || !known {
			t.Errorf("the command %s is not among those that can be looked at, or is not tried here", cmd)
			continue
		}
		for _, c := range cases {
			t.Run(strings.ReplaceAll(strings.Join(c.args, " "), "/", "_"), func(t *testing.T) {
				w := newWatched(t, archive)
				if c.scene != nil {
					c.scene(w)
				}
				args := slices.Clone(c.args)
				for i, a := range args {
					args[i] = strings.Replace(strings.Replace(a, "ARCHIVE", archive, 1), "CONFIG", filepath.Join(w.home, ".config", name.Name), 1)
				}
				look := args
				if i := slices.Index(args, "--"); !slices.Contains(args[:max(i, 0)], lookOption) && args[0] != lookOption {
					if i < 0 {
						i = len(args)
					}
					look = slices.Insert(slices.Clone(args), i, lookOption)
				}
				w.e.Root = func() bool { return c.root }
				w.begin()
				const typed = "yes\nyes\nyes\nyes\nyes\n"
				code, out := w.run(typed, look...)
				changed := w.since()
				if cmd == "logs" && w.ran() == "journalctl" {
					changed = nil // it reads the journal, by the one program that can
				}
				if code != 0 || len(changed) > 0 {
					t.Fatalf("exit status %d, and it changed %q:\n%s", code, changed, out)
				}
				if left, _ := io.ReadAll(w.e.In); string(left) != typed {
					t.Errorf("it read answers, and left %q", left)
				}
				if len(w.machine.asked) > 0 {
					t.Errorf("it asked for a password: %q", w.machine.asked)
				}
				has(t, "the look", out, c.says...)
				if ended := strings.Contains(out, "\nNothing was changed"); ended != changes {
					t.Errorf("it does not end as it should:\n%s", out)
				}
				for _, r := range w.asked {
					if changes && r.Look == nil && !slices.Contains([]string{"status", "grants", "version"}, r.Op) {
						t.Errorf("the root service was asked to do %+v", r)
					}
				}
				if testing.Verbose() {
					t.Log("\n" + out)
				}
				if !changes || c.undone != "" {
					return
				}
				w.begin()
				code, out = w.run(c.answers, slices.DeleteFunc(slices.Clone(c.args), func(a string) bool { return a == lookOption })...)
				if changed := w.since(); len(changed) == 0 {
					t.Errorf("run for real, it changed nothing (exit status %d):\n%s", code, out)
				}
			})
		}
	}
}

// anArchive is an archive of the agent alice, from a machine of its own.
func anArchive(t *testing.T) string {
	t.Helper()
	from := newMachine(t, &homeserver{}, "@owner:example.org")
	anAgent(t, from)
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatal(out)
	}
	return file
}

// commandsRun are the commands that Run takes, read from its own code.
func commandsRun(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "cli.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		if fn, ok := n.(*ast.FuncDecl); ok {
			return fn.Name.Name == "Run"
		}
		sw, ok := n.(*ast.SwitchStmt)
		if !ok {
			return true
		}
		for _, s := range sw.Body.List {
			for _, e := range s.(*ast.CaseClause).List {
				if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					cmd, _ := strconv.Unquote(lit.Value)
					out = append(out, cmd)
				}
			}
		}
		return true
	})
	if len(out) < 30 {
		t.Fatalf("only %d commands were found in the code: %q", len(out), out)
	}
	return out
}

// A word that is nearly the option, or an option that a command does not
// take, is refused before anything is done: passed over, it would have the
// command do what its owner meant only to look at. After a --, every word
// is another program's. A command that has not been taught to look is
// refused with the option.
func TestAMistypedLookDoesNothing(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	w := newWatched(t, "")
	w.root(rootd.Request{Op: "start", Agent: "alice"})
	w.begin()
	for _, args := range [][]string{{"stop", "alice", "--dryrun"}, {"stop", "alice", "-dry-run"}, {"--dry-run=true", "stop", "alice"}, {"stop", "alice", "--dry"},
		{"stop", "alice", "-n"}, {"remove", "bob", "--simulate"}, {"revoke", "alice", "token", "search-api", "-n"}, {"verify", "alice", "-n"}, {"grant", "-n", "alice", "token", "forge"},
		{"new", "carol", "--folder", "/usr/share", "--program", "/usr/bin/sleep", "--Dry-Run"}} {
		if code, out := w.run("yes\n", args...); code == 0 || !strings.Contains(out, "nothing was done") {
			t.Errorf("%q: exit status %d\n%s", args, code, out)
		}
	}
	delete(commands, "stop")
	defer func() { commands["stop"] = true }()
	if code, out := w.run("", "stop", "alice", lookOption); code == 0 || !strings.Contains(out, "stop cannot be run with "+lookOption+"; nothing was done") {
		t.Errorf("a command that is not known to look: exit status %d\n%s", code, out)
	}
	if changed := w.since(); len(changed) > 0 {
		t.Errorf("something was done: %q", changed)
	}
}

// On a machine that has the program's group already, set-up makes none. Where
// it has never been set up there, whoever else is in the group would have
// full use of the root service: set-up refuses, and so does a look at it, in
// the same words, and neither makes anything. The account that runs set-up
// may be in the group, and so may anybody once the machine is set up.
func TestSetUpAndAGroupThatIsThereAlready(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	w := newWatched(t, "")
	w.e.Root = func() bool { return true }
	t.Setenv("SUDO_USER", "the-owner")
	configured := read(w.e.Config)
	for _, c := range []struct {
		in      []string
		set     bool // the machine has been set up
		refused bool
	}{{in: nil}, {in: []string{"the-owner"}}, {in: []string{"the-owner", "mallory"}, refused: true}, {in: []string{"mallory"}, set: true}} {
		os.Remove(w.e.Config)
		if c.set {
			write(t, w.e.Config, configured)
		}
		w.e.Group = func(string) (bool, []string) { return true, slices.Clone(c.in) }
		w.begin()
		code, out := w.run("", "setup", lookOption)
		const why = "and its members would have full use of"
		if (code != 0) != c.refused || strings.Contains(out, why) != c.refused || strings.Contains(out, "Would create the group") {
			t.Errorf("with %q in the group, set up %v: exit status %d\n%s", c.in, c.set, code, out)
		}
		if !c.refused {
			if changed := w.since(); len(changed) > 0 {
				t.Errorf("the look changed %q", changed)
			}
			continue
		}
		real, said := w.run("\n\n\n\n\n", "setup")
		if changed := w.since(); real != 1 || !strings.Contains(said, why) || !strings.Contains(said, ": mallory\n") || !strings.Contains(out, ": mallory\n") || len(changed) > 0 {
			t.Errorf("set-up: exit status %d, changed %q\n%s", real, changed, said)
		}
	}
}

// A look that the command would stop at says why, as the command would,
// ends as it would, and says that nothing was changed.
func TestALookStopsWhereTheCommandWould(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	w := newWatched(t, anArchive(t))
	w.root(rootd.Request{Op: "start", Agent: "alice"})
	write(t, filepath.Join(w.home, "bad.profile"), "token=forge\nhide=/etc/passwd\n")
	w.begin()
	for _, args := range [][]string{{"start", "alice"}, {"start", "nobody"}, {"start", "half-made"}, {"stop", "nobody"}, {"remove", "alice"}, {"remove", "nobody"},
		{"grant", "alice", "token", "not a name"}, {"grant", "alice", "bind", "/nowhere-at-all"}, {"model", "job", "m"}, {"pin", "alice", "nobody", "x"},
		{"profile", "alice", filepath.Join(w.home, "bad.profile")}, {"profile", "nobody"}, {"export", "job", "x.tar.gz"}, {"export", "alice", "/nowhere-at-all/x.tar.gz"},
		{"export", "nobody", "x.tar.gz"}, {"import", w.archive}, {"import", "no-such-file"}, {"verify", "job"}, {"new", "Bad", "--folder", "/usr/share"},
		{"new", "carol", "--folder", "/nowhere-at-all", "--account", "@c:example.org"}, {"setup"}, {"attach", "bob"}, {"shell", "bob", "--", "true"}} {
		code, out := w.run("", append([]string{lookOption}, args...)...)
		if code != 1 || !strings.Contains(out, "Nothing was changed. Without "+lookOption+", the command would stop here too.") {
			t.Errorf("%q: exit status %d\n%s", args, code, out)
			continue
		}
		if changed := w.since(); len(changed) > 0 {
			t.Fatalf("%q changed %q", args, changed)
		}
		real, said := w.run("", args...)
		w.begin()
		// The reason is the same, to the letter, but for what the command
		// says of what it had done by then, and how it tried a file.
		why := ""
		for _, line := range strings.Split(said, "\n") {
			if strings.HasPrefix(line, name.Command()+": ") {
				why = line
			}
		}
		for _, more := range []string{"; the lines granted before it", ". Nothing of the archive is kept", ": open /nowhere", " (dial unix "} {
			why, _, _ = strings.Cut(why, more)
		}
		if real != 1 || why == "" || !strings.Contains(out, why) {
			t.Errorf("%q: the command stops with %q, and the look said\n%s", args, why, out)
		}
	}
	// A box that has stopped may leave the socket of its terminal behind.
	w.root(rootd.Request{Op: "stop", Agent: "alice"})
	if code, out := w.run("", "attach", "alice", lookOption); code != 1 || !strings.Contains(out, "alice is not running") {
		t.Errorf("a box that has stopped: %d\n%s", code, out)
	}
}
