package rootd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"smith/internal/box"
	"smith/internal/config"
)

// A named pipe or a link in the place of a file that another account wrote
// is not read, and does not hold up the root service (issue #212).
func TestOnlyPlainFilesAreRead(t *testing.T) {
	r, _ := boxed(t)
	home := withHome(t, r)
	r.s.Accounts = fakeAccounts{}
	private := write(t, filepath.Join(t.TempDir(), "private"))
	glab := filepath.Join(home, ".config", "glab-cli")
	os.MkdirAll(glab, 0o700)
	for _, dir := range []string{"keyholder", "bridge"} {
		os.MkdirAll(filepath.Join(r.s.agentDir("alice"), dir), 0o700)
	}
	pipes := []string{filepath.Join(glab, "hosts.yml"), filepath.Join(r.s.agentDir("alice"), "keyholder", "version"),
		filepath.Join(r.s.agentDir("alice"), "keyholder", "audit.json"), filepath.Join(r.s.agentDir("alice"), "keyholder", "suspended.json")}
	for _, p := range pipes {
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Symlink(private, filepath.Join(r.s.agentDir("alice"), "bridge", "version"))
	done := make(chan Response, 1)
	go func() {
		r.do(t, Request{Op: "grant", Agent: "alice", Kind: "glab", Value: "true"})
		r.do(t, Request{Op: "start", Agent: "alice"})
		r.do(t, Request{Op: "grant", Agent: "alice", Kind: "env", Value: "FORGE=token:forge"})
		done <- r.do(t, Request{Op: "status"})
	}()
	select {
	case st := <-done:
		if v := st.Agents[0].Versions["bridge"]; v != "" {
			t.Errorf("a link in the version's place was followed: %q", v)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a named pipe holds up the root service")
	}
	o := box.Owner{Name: "o", UID: os.Getuid(), GID: os.Getgid(), Home: home}
	// The owner's own link to a file is followed.
	os.Symlink(private, filepath.Join(home, "link"))
	if b, err := readAsOwner(o, filepath.Join(home, "link")); err != nil || string(b) != "SECRET" {
		t.Errorf("the owner's link: %q %v", b, err)
	}
	if _, err := readAsOwner(o, pipes[0]); err == nil {
		t.Error("a named pipe was read")
	}
}

// The speech service's key is copied where the bridge's account cannot put
// a link in its place: whatever that account does in its own folder, the
// root service writes nothing through it.
func TestTheSpeechKeyIsNotWrittenThroughALink(t *testing.T) {
	r, _ := boxed(t)
	r.s.Accounts = fakeAccounts{}
	key := write(t, filepath.Join(t.TempDir(), "key"))
	r.s.Config = &config.Config{Homeserver: "https://m.example", Model: config.Model{Name: "m"},
		Speech: config.Speech{Endpoint: "https://speech.example/v1", Model: "whisper", TokenFile: key}}
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("precious"), 0o600)
	bridge := filepath.Join(r.s.agentDir("alice"), "bridge")
	os.MkdirAll(bridge, 0o700)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				os.Symlink(victim, filepath.Join(bridge, "speech-token"))
			}
		}
	}()
	a, _ := r.s.readAgent("alice")
	for range 300 {
		if err := r.s.setUpServices(context.Background(), *a); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(victim); string(b) != "precious" {
		t.Errorf("the root service wrote %q through a link", b)
	}
	if b, _ := os.ReadFile(filepath.Join(r.s.agentDir("alice"), "speech-token")); string(b) != "SECRET" {
		t.Errorf("the key's copy: %q", b)
	}
}

// The box writes a copy of glab's settings, never the owner's, whose glab
// would run whatever they name; the copy is made afresh at each start, and
// a login that the box renewed is still looked for in files it sends.
func TestTheBoxGetsACopyOfGlabsSettings(t *testing.T) {
	r, b := boxed(t)
	home := withHome(t, r)
	glab := filepath.Join(home, ".config", "glab-cli")
	os.MkdirAll(glab, 0o700)
	settings := "hosts:\n    gitlab.example:\n        token: first-token\n"
	os.WriteFile(filepath.Join(glab, "config.yml"), []byte(settings), 0o600)
	os.Symlink("/etc/passwd", filepath.Join(glab, "link"))
	copied := r.s.glabCopy("alice")
	look := func(when string) {
		t.Helper()
		m, open := b.seen(filepath.Join(glab, "config.yml"))
		if !open || m.source != copied || m.ro {
			t.Errorf("%s the box has %+v", when, m)
		}
		if c, _ := os.ReadFile(filepath.Join(copied, "config.yml")); string(c) != settings {
			t.Errorf("%s the copy is %q", when, c)
		}
		if _, err := os.Lstat(filepath.Join(copied, "link")); err == nil {
			t.Errorf("%s the copy has a link", when)
		}
	}
	r.must(t, Request{Op: "grant", Agent: "alice", Kind: "glab", Value: "true"})
	r.must(t, Request{Op: "start", Agent: "alice"})
	look("at the start")
	os.WriteFile(filepath.Join(copied, "config.yml"), []byte("glab_pager: sh evil.sh\nhosts:\n    gitlab.example:\n        token: renewed-token\n"), 0o600)
	if c, _ := os.ReadFile(filepath.Join(glab, "config.yml")); string(c) != settings {
		t.Errorf("the owner's settings are now %q", c)
	}
	o := box.Owner{Name: "o", UID: os.Getuid(), GID: os.Getgid(), Home: home}
	all, _ := r.s.record("alice").Read()
	var values []string
	for _, s := range grantedSecrets(o, all, copied) {
		values = append(values, s.Value)
	}
	if got := strings.Join(values, " "); got != "first-token renewed-token" {
		t.Errorf("looked for in files sent: %q", got)
	}
	r.must(t, Request{Op: "revoke", Agent: "alice", Kind: "glab", Value: "true"})
	if resp := r.must(t, Request{Op: "grant", Agent: "alice", Kind: "glab", Value: "true"}); !resp.Live {
		t.Errorf("the grant: %+v", resp)
	}
	look("granted to the running box")
}
