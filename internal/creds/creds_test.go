package creds

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"smith/internal/signing"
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
		// What is missing says what would make it, as when an agent has
		// come from another machine with grants that this one cannot give.
		{"bind", filepath.Join(home, "gone"), Missing, "does not exist on the host; make the folder, or revoke the grant"},
		{"token", "search", OK, "tokens/search, read-only"},
		{"token", "other", Missing, "tokens/other does not exist on the host; put the token in that file, readable only by you"},
		{"env", "API_KEY=token:search", OK, "API_KEY set from token search (value not shown)"},
		{"env", "API_KEY=token:other", Missing, "tokens/other does not exist on the host; put the token in that file"},
		{"gcp", "build", OK, "service account key"},
		{"gcp", "other", Missing, "gcp/other.json does not exist on the host; put the service account's key in that file"},
		{"aws", "work", OK, "profile work only"},
		{"aws", "play", Missing, "no profile play in ~/.aws; make it on the host with aws configure --profile play"},
		{"gh", "true", OK, "~/.config/gh"},
		{"glab", "true", Missing, "~/.config/glab-cli does not exist on the host; log in on the host with glab auth login"},
		{"ssh-key", "forge", OK, "in your ssh agent"},
		{"ssh-key", "locked", Locked, "locked"},
		{"ssh-key", "absent", Missing, "add it on the host with ssh-add"},
		{"ssh-key", "nokey", Missing, "no ~/.ssh/id_ed25519-nokey (or id_rsa-, id_, plain) .pub on the host; copy the key's public half there, or make a key with ssh-keygen, and load the key with ssh-add"},
		{"room", "!r:x", OK, "Matrix room"},
		{"hide", filepath.Join(home, "project"), OK, "covered in the box"},
		{"hide", filepath.Join(home, "gone"), Missing, "does not exist on the host; put it back, or revoke the grant"},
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
	// The sign grant names the agent's own key once it is made, and says
	// whether git signs when asked or always.
	if s := Check("sign", "yes", e); s.State != OK || !strings.Contains(s.Detail, "made at its next start") ||
		!strings.Contains(s.Detail, "git signs when asked") {
		t.Errorf("sign before the key is made: %s %q", s.State, s.Detail)
	}
	keyDir := filepath.Join(home, "signing-key")
	line, err := signing.Make(keyDir, "agent")
	if err != nil {
		t.Fatal(err)
	}
	e.SigningPublic = func() (string, error) { return signing.PublicLine(keyDir) }
	blob, _ := base64.StdEncoding.DecodeString(strings.Fields(line)[1])
	if s := Check("sign", "always", e); s.State != OK || !strings.Contains(s.Detail, "its own key "+sshfilter.Fingerprint(blob)) ||
		!strings.Contains(s.Detail, "git signs every commit") {
		t.Errorf("sign with the key: %s %q", s.State, s.Detail)
	}
	// The card, the display and perf.
	DevDir, PerfParanoidFile = t.TempDir(), filepath.Join(t.TempDir(), "paranoid")
	defer func() { DevDir, PerfParanoidFile = "/dev", "/proc/sys/kernel/perf_event_paranoid" }()
	if s := Check("gpu", "true", e); s.State != Missing || !strings.Contains(s.Detail, "no NVIDIA device files") {
		t.Errorf("gpu with no card: %s %q", s.State, s.Detail)
	}
	// A control file with no card is no card.
	os.WriteFile(filepath.Join(DevDir, "nvidiactl"), nil, 0o666)
	if s := Check("gpu", "true", e); s.State != Missing {
		t.Errorf("gpu with a control file and no card: %s %q", s.State, s.Detail)
	}
	os.WriteFile(filepath.Join(DevDir, "nvidia0"), nil, 0o666)
	if s := Check("gpu", "true", e); s.State != OK || !strings.Contains(s.Detail, "NVIDIA card(s), 1") {
		t.Errorf("gpu with a card: %s %q", s.State, s.Detail)
	}
	// A setting that cannot be read is no refusal.
	if s := Check("perf", "true", e); s.State != OK {
		t.Errorf("perf with no setting to read: %s %q", s.State, s.Detail)
	}
	os.WriteFile(PerfParanoidFile, []byte("3\n"), 0o644)
	if s := Check("perf", "true", e); s.State != Missing || !strings.Contains(s.Detail, "paranoid is 3") {
		t.Errorf("perf refused by the kernel: %s %q", s.State, s.Detail)
	}
	os.WriteFile(PerfParanoidFile, []byte("2\n"), 0o644)
	if s := Check("perf", "true", e); s.State != OK {
		t.Errorf("perf allowed: %s %q", s.State, s.Detail)
	}
	e.Display = ""
	if s := Check("wayland", "true", e); s.State != Missing || !strings.Contains(s.Detail, "no Wayland socket in this session") {
		t.Errorf("wayland without a display: %s %q", s.State, s.Detail)
	}
	e.Display = "/run/user/1000/wayland-0"
	if s := Check("wayland", "true", e); s.State != OK || !strings.Contains(s.Detail, "wayland-0") {
		t.Errorf("wayland with a display: %s %q", s.State, s.Detail)
	}
	// The root service has no session: it cannot judge the display.
	e.Session = false
	if s := Check("wayland", "true", e); s.State != OK || !strings.Contains(s.Detail, "the session that starts the agent") {
		t.Errorf("wayland seen by the root service: %s %q", s.State, s.Detail)
	}
	// The root service cannot ask the owner's ssh agent.
	e.Key = nil
	if s := Check("ssh-key", "forge", e); s.State != OK || !strings.Contains(s.Detail, "asked at each use") {
		t.Errorf("without the agent: %s %q", s.State, s.Detail)
	}
}
