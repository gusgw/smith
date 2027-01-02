package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"smith/internal/name"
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

// The judge's settings are read, kept by a set-up that keeps its answers,
// and fall back to the agents' endpoint; each thing wrong with them is said
// with what to do, and the judge's key is never a key of the agents'.
func TestTheJudgesSettings(t *testing.T) {
	dir := t.TempDir()
	bin, agents, own := filepath.Join(dir, "opencode"), filepath.Join(dir, "token"), filepath.Join(dir, "judge-token")
	os.WriteFile(bin, nil, 0o755)
	os.WriteFile(agents, []byte("x"), 0o600)
	os.WriteFile(own, []byte("y"), 0o600)
	head := `owner = "@alice:example.org"
homeserver = "https://matrix.example.org"
[model]
endpoint = "https://models.example.org/v1"
name = "some-model"
token_file = "` + agents + `"
[opencode]
version = "2.2.6"
binary = "` + bin + `"
`
	c, err := Load(write(t, head+"[judge]\nmodel = \"small\"\ntoken_file = \""+own+"\"\nbudget_tokens = 50000\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Judge.Model != "small" || c.JudgeEndpoint() != "https://models.example.org/v1" || c.Judge.BudgetTokens != 50000 {
		t.Fatalf("%+v", c.Judge)
	}
	if got := c.Optional(); got != "\n[judge]\nmodel = \"small\"\ntoken_file = \""+own+"\"\nbudget_tokens = 50000\n" {
		t.Fatalf("written again as %q", got)
	}
	c, err = Load(write(t, head+"[judge]\nendpoint = \"https://judge.example.org/v1\"\napi = \"anthropic\"\nmodel = \"small\"\ndeadline_seconds = 40\n"))
	if err != nil || c.JudgeEndpoint() != "https://judge.example.org/v1" || c.Judge.API != "anthropic" || c.Judge.DeadlineSeconds != 40 {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err := Load(write(t, head)); err != nil || c.Judge != (Judge{}) || c.Optional() != "" {
		t.Fatalf("without the section: %+v %v", c, err)
	}
	for section, want := range map[string]string{
		"api = \"openai\"": "judge.model is empty",
		"model = \"m\"\nendpoint = \"judge.example.org\"":                   "judge.endpoint \"judge.example.org\" is not an http or https address",
		"model = \"m\"\nendpoint = \"https://j.example\"":                   "judge.endpoint \"https://j.example\" should end in /v1",
		"model = \"m\"\napi = \"gemini\"":                                   "judge.api is \"gemini\"",
		"model = \"m\"\ntoken_file = \"" + agents + "\"":                    "is a key of the agents'; give the judge a key of its own",
		"model = \"m\"\ntoken_file = \"/etc/" + "x/none\"":                  "judge.token_file /etc/x/none cannot be read",
		"model = \"m\"\ntoken_file = \"" + name.ConfigDir() + "/tokens/a\"": "is a key of the agents'; give the judge a key of its own",
		"model = \"m\"\nbudget_tokens = -1":                                 "judge.budget_tokens is -1",
		"model = \"m\"\ndeadline_seconds = 900":                             "judge.deadline_seconds is 900",
		"model = \"m\"\nmode = \"decide\"":                                  "unknown setting \"judge.mode\"",
	} {
		if _, err := Load(write(t, head+"[judge]\n"+section+"\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", section, err, want)
		}
	}
}

// An address is shown without a name or a password that it holds, and
// otherwise as it is written, even one that cannot be read as an address.
func TestAnAddressIsShownWithoutItsPassword(t *testing.T) {
	for address, want := range map[string]string{
		"https://matrix.example.org/":              "https://matrix.example.org/",
		"https://me:secret@matrix.example.org/v1":  "https://hidden@matrix.example.org/v1",
		"https://secret@matrix.example.org":        "https://hidden@matrix.example.org",
		"https://me:sec ret@matrix.example.org/v1": "https://…@matrix.example.org/v1",
		"not an address":                           "not an address",
		"":                                         "",
	} {
		if got := Shown(address); got != want {
			t.Errorf("%q is shown as %q, want %q", address, got, want)
		}
	}
}
