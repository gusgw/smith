package creds

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"smith/internal/sshfilter"
)

// Each kind of grant is ok when what it names is there, missing when it is
// not, and an ssh key is ok, locked or missing as the owner's ssh agent says;
// no value ever appears.
func TestEachGrantIsCheckedWithoutItsValue(t *testing.T) {
	home := t.TempDir()
	write := func(p, text string) {
		t.Helper()
		os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(Config(home), "tokens", "search"), "SECRET-TOKEN")
	write(filepath.Join(Config(home), "gcp", "build.json"), `{"private_key": "SECRET-KEY"}`)
	write(filepath.Join(home, ".aws", "config"), "[profile work]\nregion = x\n")
	write(filepath.Join(home, ".config", "gh", "hosts.yml"), "token: SECRET-GH\n")
	os.MkdirAll(filepath.Join(home, "project"), 0o700)
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen is not installed")
	}
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	for _, k := range []string{"id_ed25519-forge", "id_ed25519-locked", "id_ed25519-absent"} {
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(home, ".ssh", k)).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, out)
		}
	}
	fp := func(k string) string {
		blob, err := sshfilter.PublicKeyBlob(filepath.Join(home, ".ssh", k+".pub"))
		if err != nil {
			t.Fatal(err)
		}
		return sshfilter.Fingerprint(blob)
	}
	agent := map[string]Key{fp("id_ed25519-forge"): KeyUnlocked, fp("id_ed25519-locked"): KeyLocked}
	e := Local(home, func(f string) Key {
		if k, ok := agent[f]; ok {
			return k
		}
		return KeyAbsent
	})
	for _, c := range []struct{ kind, value, state, detail string }{
		{"bind", filepath.Join(home, "project") + ":ro", OK, "read-only"},
		{"bind", filepath.Join(home, "gone"), Missing, "does not exist"},
		{"token", "search", OK, "tokens/search, read-only"},
		{"token", "other", Missing, "does not exist"},
		{"env", "API_KEY=token:search", OK, "API_KEY set from token search (value not shown)"},
		{"env", "API_KEY=token:other", Missing, "does not exist"},
		{"gcp", "build", OK, "service account key"},
		{"gcp", "other", Missing, "does not exist"},
		{"aws", "work", OK, "profile work only"},
		{"aws", "play", Missing, "no profile play"},
		{"gh", "true", OK, "~/.config/gh"},
		{"glab", "true", Missing, "does not exist"},
		{"ssh-key", "forge", OK, "in your ssh agent"},
		{"ssh-key", "locked", Locked, "locked"},
		{"ssh-key", "absent", Missing, "add it on the host with ssh-add"},
		{"ssh-key", "nokey", Missing, "no ~/.ssh/id_ed25519-nokey"},
		{"room", "!r:x", OK, "Matrix room"},
		{"allow", "shell:make *", OK, "standing permission"},
	} {
		s := Check(c.kind, c.value, e)
		if s.State != c.state || !strings.Contains(s.Detail, c.detail) {
			t.Errorf("%s=%s: %s %q", c.kind, c.value, s.State, s.Detail)
		}
		if strings.Contains(s.Line(), "SECRET") {
			t.Errorf("%s=%s shows a value: %q", c.kind, c.value, s.Line())
		}
	}
	// The root service cannot ask the owner's ssh agent.
	e.Key = nil
	if s := Check("ssh-key", "forge", e); s.State != OK || !strings.Contains(s.Detail, "asked at each use") {
		t.Errorf("without the agent: %s %q", s.State, s.Detail)
	}
}
