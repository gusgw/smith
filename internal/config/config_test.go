package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "settings.toml")
	os.WriteFile(p, []byte(text), 0o644)
	return p
}

func TestAGoodConfiguration(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode")
	tok := filepath.Join(dir, "token")
	os.WriteFile(bin, nil, 0o755)
	os.WriteFile(tok, []byte("x"), 0o600)
	c, err := Load(write(t, `owner = "@alice:example.org"
homeserver = "https://matrix.example.org"
[model]
endpoint = "https://models.example.org/v1"
name = "some-model"
token_file = "`+tok+`"
[opencode]
version = "2.2.6"
binary = "`+bin+`"
[backlog]
messages = 8
[files]
keep_days = 3
[speech]
endpoint = "https://speech.example.org/v1"
model = "whisper-large"
token_file = "`+tok+`"
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Owner != "@alice:example.org" || c.Model.Name != "some-model" || c.Backlog != (Backlog{Messages: 8}) {
		t.Fatalf("%+v", c)
	}
	// The settings set-up does not ask about are written out again as
	// they were set, and not at all if none is.
	if c.Files.KeepDays != 3 || c.Files.MaxBytes() != 25<<20 || (Files{MaxMB: 2}).MaxBytes() != 2<<20 {
		t.Fatalf("%+v", c.Files)
	}
	if c.Speech.Model != "whisper-large" {
		t.Fatalf("%+v", c.Speech)
	}
	if got := c.Optional(); got != "\n[backlog]\nmessages = 8\n\n[files]\nkeep_days = 3\n"+
		"\n[speech]\nendpoint = \"https://speech.example.org/v1\"\nmodel = \"whisper-large\"\ntoken_file = \""+tok+"\"\n" {
		t.Fatalf("optional settings %q", got)
	}
	if got := (&Config{}).Optional(); got != "" {
		t.Fatalf("optional settings of an empty configuration %q", got)
	}
}

// Every problem is reported at once, each saying what to do.
func TestEveryProblemAtOnce(t *testing.T) {
	_, err := Load(write(t, `owner = "alice"
homeserver = "matrix.example.org"
colour = "blue"
[model]
endpoint = "https://models.example.org"
[opencode]
binary = "opencode"
[backlog]
minutes = -5
[files]
max_mb = 5000
[speech]
endpoint = "speech.example.org"
token_file = "token"
`))
	var p Problems
	if !errors.As(err, &p) {
		t.Fatalf("got %v", err)
	}
	want := []string{"unknown setting \"colour\"", "owner \"alice\" is not a Matrix id", "homeserver \"matrix.example.org\"",
		"should end in /v1", "opencode.version is empty", "opencode.binary \"opencode\" is not an absolute path",
		"backlog.minutes is -5", "files.max_mb is 5000", "speech.endpoint \"speech.example.org\" is not an http",
		"speech.model is empty", "speech.token_file \"token\" is not an absolute path"}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("missing %q in:\n%v", w, err)
		}
	}
	if len(p) != len(want) {
		t.Errorf("%d problems, want %d:\n%v", len(p), len(want), err)
	}
}

func TestAMissingFileSaysWhatToDo(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "none.toml"))
	if err == nil || !strings.Contains(err.Error(), "run setup") {
		t.Fatalf("got %v", err)
	}
}

// A model endpoint on one of the ports kept for the agents could never be
// reached from a box, so the settings are refused, and say why.
func TestAModelEndpointOnAnAgentsPortIsRefused(t *testing.T) {
	for endpoint, refused := range map[string]bool{
		"http://127.0.0.1:41000/v1":           true,
		"http://127.0.0.1:41855/v1":           true,
		"https://models.example.org:41999/v1": true,
		"http://127.0.0.1:40999/v1":           false,
		"http://127.0.0.1:42000/v1":           false,
		"https://models.example.org/v1":       false,
		"http://[::1]:41500/v1":               true,
	} {
		c := Config{Model: Model{Endpoint: endpoint}}
		got := strings.Contains(c.Check().Error(), "which no agent can reach: ports 41000 to 41999 are kept for the agents")
		if got != refused {
			t.Errorf("%s: refused for its port: %v, want %v", endpoint, got, refused)
		}
	}
}
