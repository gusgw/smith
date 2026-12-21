package sshfilter

import (
	"bytes"
	"crypto/ed25519"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"smith/internal/signing"
)

// rig is a real OpenSSH agent holding two keys, "granted" and "other", and
// the filter in front of it with "granted" granted.
type rig struct {
	dir, upstream, socket string
	logs                  *bytes.Buffer
	mu                    sync.Mutex
	grants                []string
	states                map[string]KeyState
	f                     *Filter
}

func need(t *testing.T, programs ...string) {
	for _, p := range programs {
		if _, err := exec.LookPath(p); err != nil {
			t.Skipf("%s is not installed", p)
		}
	}
}

func run(t *testing.T, env []string, argv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func newRig(t *testing.T) *rig {
	t.Helper()
	need(t, "ssh-agent", "ssh-add", "ssh-keygen")
	// Unix socket paths are short; t.TempDir's can be too long.
	dir, err := os.MkdirTemp("", "sshf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	r := &rig{dir: dir, upstream: filepath.Join(dir, "up.sock"), socket: filepath.Join(dir, "f.sock"),
		logs: &bytes.Buffer{}, grants: []string{"granted"}}
	sshDir := filepath.Join(dir, "ssh")
	os.MkdirAll(filepath.Join(sshDir, "work"), 0o700)
	for _, k := range []string{"work/id_ed25519-granted", "id_ed25519-other"} {
		if out, err := run(t, nil, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", filepath.Base(k), "-f", filepath.Join(sshDir, k)); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, out)
		}
	}
	agent := exec.Command("ssh-agent", "-D", "-a", r.upstream)
	agent.Stdout, agent.Stderr = io.Discard, io.Discard
	if err := agent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { agent.Process.Kill(); agent.Wait() })
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(r.upstream); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, k := range []string{"work/id_ed25519-granted", "id_ed25519-other"} {
		if out, err := run(t, []string{"SSH_AUTH_SOCK=" + r.upstream}, "ssh-add", filepath.Join(sshDir, k)); err != nil {
			t.Fatalf("ssh-add: %v %s", err, out)
		}
	}
	f := &Filter{
		Upstream: func() (string, error) { return r.upstream, nil },
		Granted: func() ([]string, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return append([]string(nil), r.grants...), nil
		},
		SSHDir: sshDir,
		KeyStates: func(string) map[string]KeyState {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.states
		},
		Log: log.New(&syncWriter{w: r.logs, mu: &r.mu}, "", 0),
	}
	r.f = f
	l, err := net.Listen("unix", r.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go f.Serve(l)
	return r
}

type syncWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (r *rig) logged() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.logs.String()
}

func (r *rig) through(t *testing.T, argv ...string) (string, error) {
	t.Helper()
	return run(t, []string{"SSH_AUTH_SOCK=" + r.socket}, argv...)
}

// sign signs a file through the filter in a namespace, with the public key
// that names the key.
func (r *rig) sign(t *testing.T, key, namespace string) error {
	t.Helper()
	msg := filepath.Join(r.dir, "message")
	os.WriteFile(msg, []byte("hello\n"), 0o600)
	os.Remove(msg + ".sig")
	// A copy of the public key away from its private key, so that
	// ssh-keygen must sign through the agent.
	b, _ := os.ReadFile(filepath.Join(r.dir, "ssh", key+".pub"))
	pub := filepath.Join(r.dir, "signing.pub")
	os.WriteFile(pub, b, 0o600)
	out, err := r.through(t, "ssh-keygen", "-Y", "sign", "-n", namespace, "-f", pub, msg)
	if err != nil {
		t.Logf("ssh-keygen -Y sign: %s", out)
	}
	return err
}

// With the sign grant the agent's own key is listed, signs git's commits
// and tags, which OpenSSH then verifies, and signs nothing else; without
// the grant it is neither listed nor used.
func TestTheAgentsOwnKeySignsOnlyGit(t *testing.T) {
	r := newRig(t)
	keyDir := filepath.Join(r.dir, "agent-signing")
	line, err := signing.Make(keyDir, "the agent's key")
	if err != nil {
		t.Fatal(err)
	}
	granted := false
	r.f.Signing = func() (ed25519.PrivateKey, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !granted {
			return nil, nil
		}
		return signing.Load(keyDir)
	}
	pub := filepath.Join(r.dir, "own.pub")
	os.WriteFile(pub, []byte(line), 0o600)
	msg := filepath.Join(r.dir, "commit")
	os.WriteFile(msg, []byte("tree 0000\n\na commit\n"), 0o600)
	signWith := func(namespace string) error {
		os.Remove(msg + ".sig")
		out, err := r.through(t, "ssh-keygen", "-Y", "sign", "-n", namespace, "-f", pub, msg)
		if err != nil {
			t.Logf("ssh-keygen -Y sign: %s", out)
		}
		return err
	}
	listed := func() string { out, _ := r.through(t, "ssh-add", "-L"); return out }
	key := strings.Fields(line)[1]

	if strings.Contains(listed(), key) || signWith("git") == nil {
		t.Fatal("the agent's own key was listed or used without the grant")
	}
	r.mu.Lock()
	granted = true
	r.mu.Unlock()
	if !strings.Contains(listed(), key) || !strings.Contains(listed(), "granted") {
		t.Fatalf("with the grant, the agent's own key and the owner's granted key are not both listed:\n%s", listed())
	}
	if err := signWith("git"); err != nil {
		t.Fatalf("the agent's own key did not sign a commit: %v", err)
	}
	signers := filepath.Join(r.dir, "allowed")
	os.WriteFile(signers, []byte("agent@example.org "+line), 0o600)
	cmd := exec.Command("ssh-keygen", "-Y", "verify", "-f", signers, "-I", "agent@example.org", "-n", "git", "-s", msg+".sig")
	cmd.Stdin, _ = os.Open(msg)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "Good") {
		t.Fatalf("OpenSSH does not accept the signature: %v %s", err, out)
	}
	if signWith("file") == nil {
		t.Fatal("the agent's own key signed outside git's namespace")
	}
	for _, want := range []string{"signed a git commit or tag with the agent's own key (SHA256:",
		"refused to sign with the agent's own key (SHA256:"} {
		if !strings.Contains(r.logged(), want) {
			t.Errorf("no %q in the log:\n%s", want, r.logged())
		}
	}
}

// Only granted keys are listed, and a grant or revoke applies at the next
// request.
func TestOnlyGrantedKeysAreListed(t *testing.T) {
	r := newRig(t)
	out, err := r.through(t, "ssh-add", "-l")
	if err != nil || !strings.Contains(out, "id_ed25519-granted") || strings.Contains(out, "other") {
		t.Fatalf("listed: %v\n%s", err, out)
	}
	r.mu.Lock()
	r.grants = nil
	r.mu.Unlock()
	if out, _ := r.through(t, "ssh-add", "-l"); !strings.Contains(out, "no identities") {
		t.Fatalf("listed after the revoke:\n%s", out)
	}
}

// A granted key signs and the signature is logged; an ungranted key and a
// git commit are refused.
func TestSigningIsLimitedAndLogged(t *testing.T) {
	r := newRig(t)
	if err := r.sign(t, "work/id_ed25519-granted", "file"); err != nil {
		t.Fatalf("a granted key did not sign: %v", err)
	}
	if !strings.Contains(r.logged(), "signed with granted (SHA256:") {
		t.Fatalf("not logged:\n%s", r.logged())
	}
	// An ungranted key is not listed, so ssh-keygen does not even ask; a
	// request made anyway is refused.
	if err := r.sign(t, "id_ed25519-other", "file"); err == nil {
		t.Fatal("an ungranted key signed")
	}
	other := (&Filter{SSHDir: filepath.Join(r.dir, "ssh")}).publicBlob("other")
	req := append([]byte{signRequest}, sshString(other)...)
	req = append(append(req, sshString([]byte("data"))...), 0, 0, 0, 0)
	if got := r.f.Handle(req); !bytes.Equal(got, []byte{agentFailure}) {
		t.Fatalf("an ungranted key: %v", got)
	}
	if err := r.sign(t, "work/id_ed25519-granted", "git"); err == nil {
		t.Fatal("a git commit was signed")
	}
	logs := r.logged()
	for _, want := range []string{"it is not granted to this agent", "refused to sign a git commit or tag with granted"} {
		if !strings.Contains(logs, want) {
			t.Errorf("no %q in the log:\n%s", want, logs)
		}
	}
}

// Adding, removing and locking keys are refused.
func TestKeyManagementIsRefused(t *testing.T) {
	r := newRig(t)
	key := filepath.Join(r.dir, "ssh", "id_ed25519-other")
	for _, argv := range [][]string{{"ssh-add", key}, {"ssh-add", "-D"}, {"ssh-add", "-d", key + ".pub"}} {
		if out, err := r.through(t, argv...); err == nil {
			t.Errorf("%v was accepted:\n%s", argv, out)
		}
	}
	if out, _ := run(t, []string{"SSH_AUTH_SOCK=" + r.upstream}, "ssh-add", "-l"); strings.Count(out, "\n") != 2 {
		t.Fatalf("the owner's agent changed:\n%s", out)
	}
	if !strings.Contains(r.logged(), "only listing and signing are allowed") {
		t.Fatalf("not logged:\n%s", r.logged())
	}
}

// With gpg-agent in front, a locked key is refused without asking, and a
// key gpg-agent does not hold is refused with what to do.
func TestLockedKeysAreRefused(t *testing.T) {
	r := newRig(t)
	pub, _ := os.ReadFile(filepath.Join(r.dir, "ssh", "work", "id_ed25519-granted.pub"))
	f := &Filter{}
	f.SSHDir = filepath.Join(r.dir, "ssh")
	fpr := Fingerprint(f.publicBlob("granted"))
	if !strings.Contains(string(pub), "ssh-ed25519") || !strings.HasPrefix(fpr, "SHA256:") {
		t.Fatalf("fingerprint %q", fpr)
	}
	for _, c := range []struct {
		states map[string]KeyState
		ok     bool
		log    string
	}{
		{map[string]KeyState{fpr: {}}, false, "it is locked"},
		{map[string]KeyState{}, false, "gpg-agent does not hold it"},
		{map[string]KeyState{fpr: {Cached: true}}, true, "signed with granted"},
		{map[string]KeyState{fpr: {Unprotected: true}}, true, "signed with granted"},
	} {
		r.mu.Lock()
		r.states = c.states
		r.logs.Reset()
		r.mu.Unlock()
		if err := r.sign(t, "work/id_ed25519-granted", "file"); (err == nil) != c.ok {
			t.Errorf("%+v: signed %v", c.states, err == nil)
		}
		if !strings.Contains(r.logged(), c.log) {
			t.Errorf("%+v: no %q in the log:\n%s", c.states, c.log, r.logged())
		}
	}
}

func TestParseKeyInfo(t *testing.T) {
	out := "S KEYINFO 0A1B D - - - P SHA256:locked - S\nS KEYINFO 2C3D D - - 1 P SHA256:cached - S\nS KEYINFO 4E5F D - - - C SHA256:clear - S\nOK\n"
	got := parseKeyInfo(out)
	if got["SHA256:locked"] != (KeyState{}) || !got["SHA256:cached"].Cached || !got["SHA256:clear"].Unprotected {
		t.Fatalf("%+v", got)
	}
}

// With no ssh agent of the owner's, nothing is listed or signed, and the
// filter says why.
func TestNoOwnerAgent(t *testing.T) {
	var logs bytes.Buffer
	f := &Filter{Upstream: func() (string, error) { return "", os.ErrNotExist },
		Granted: func() ([]string, error) { return []string{"x"}, nil }, SSHDir: t.TempDir(), Log: log.New(&logs, "", 0)}
	if got := f.Handle([]byte{requestIdentities}); !bytes.Equal(got, []byte{identitiesAnswer, 0, 0, 0, 0}) {
		t.Fatalf("%v", got)
	}
}

// The credentials check lists the keys an agent offers by fingerprint: the
// owner's agent offers both, the filter only the granted one.
func TestAgentFingerprints(t *testing.T) {
	r := newRig(t)
	blob, err := PublicKeyBlob(PublicKeyFile(r.f.SSHDir, "granted"))
	if err != nil {
		t.Fatal(err)
	}
	want := Fingerprint(blob)
	up, err := AgentFingerprints(r.upstream)
	if err != nil || len(up) != 2 || !slices.Contains(up, want) {
		t.Fatalf("the owner's agent: %v, %v", up, err)
	}
	through, err := AgentFingerprints(r.socket)
	if err != nil || len(through) != 1 || through[0] != want {
		t.Fatalf("through the filter: %v, %v", through, err)
	}
	if _, err := AgentFingerprints(filepath.Join(r.dir, "none.sock")); err == nil {
		t.Fatal("no error for a missing agent")
	}
}

// A malformed request closes its own connection and nothing else: the
// filter goes on answering.
func TestTheFilterSurvivesAMalformedRequest(t *testing.T) {
	r := newRig(t)
	for _, junk := range [][]byte{{0xff, 0xff, 0xff, 0xff, 1}, {0, 0, 0, 0}, {0, 0, 0, 3, signRequest, 0, 0}} {
		c, err := net.Dial("unix", r.socket)
		if err != nil {
			t.Fatal(err)
		}
		c.Write(junk)
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		io.ReadAll(c)
		c.Close()
	}
	if out, err := r.through(t, "ssh-add", "-l"); err != nil || !strings.Contains(out, "granted") {
		t.Fatalf("after malformed requests: %v %s", err, out)
	}
}
