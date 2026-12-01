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
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Owner != "@alice:example.org" || c.Model.Name != "some-model" {
		t.Fatalf("%+v", c)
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
`))
	var p Problems
	if !errors.As(err, &p) {
		t.Fatalf("got %v", err)
	}
	want := []string{"unknown setting \"colour\"", "owner \"alice\" is not a Matrix id", "homeserver \"matrix.example.org\"",
		"should end in /v1", "opencode.version is empty", "opencode.binary \"opencode\" is not an absolute path"}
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
