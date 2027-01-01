package restrict

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"smith/internal/box"
)

// A program of the owner's keeps what protects the machine and the other
// agents: the folders of the supervisor's sockets are hidden, every
// agent's port is closed with none left to listen on, and abstract sockets
// outside are refused. What is only OpenCode's is left out.
func TestAProgramsRestrictionKeepsWhatProtectsTheMachine(t *testing.T) {
	p := Program()
	for _, dir := range []string{box.Attach, box.Server} {
		if !slices.Contains(p.Hide, dir) {
			t.Errorf("the restriction does not hide %s", dir)
		}
	}
	if p.FirstPort != FirstPort || p.LastPort != LastPort || p.ListenPort != 0 || !p.AbstractSockets {
		t.Errorf("ports %d to %d, listening on %d, abstract sockets refused: %v", p.FirstPort, p.LastPort, p.ListenPort, p.AbstractSockets)
	}
	for _, only := range []string{box.PasswordFile, box.ModelTokenFile, box.Config, box.Data, box.Terminal} {
		if slices.Contains(p.Hide, only) {
			t.Errorf("the restriction hides %s, which is only OpenCode's", only)
		}
	}
}

// How a command is to be restricted is read from the box's record of its
// program: a box without the record runs OpenCode; a program without
// secrets needs no second restriction; and the commands of one with
// secrets are kept from them, from the record's own folder and from the
// supervisor's sockets.
func TestACommandsRestrictionFollowsTheBoxsRecord(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "record", "program.json")
	if _, found, err := OwnProgram(file); err != nil || found != NoProgram {
		t.Fatalf("with no record: %d, %v", found, err)
	}
	os.Mkdir(filepath.Dir(file), 0o755)
	write := func(spec box.ProgramSpec) {
		b, _ := json.Marshal(spec)
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(box.ProgramSpec{What: "a program", Path: "/usr/bin/true"})
	if _, found, err := OwnProgram(file); err != nil || found != NoSecrets {
		t.Fatalf("with no secrets: %d, %v", found, err)
	}
	write(box.ProgramSpec{What: "a program", Path: "/usr/bin/true", Secrets: []string{"/var/lib/x/login", "/var/lib/x/more"}})
	p, found, err := OwnProgram(file)
	if err != nil || found != Secrets {
		t.Fatalf("with secrets: %d, %v", found, err)
	}
	want := []string{filepath.Dir(file), box.Attach, box.Server, "/var/lib/x/login", "/var/lib/x/more"}
	if !slices.Equal(p.Hide, want) || p.Root != "/" || p.FirstPort != 0 {
		t.Fatalf("the commands' restriction hides %v, want %v", p.Hide, want)
	}
	// A record that cannot be understood restricts nothing by guesswork:
	// it is an error, and the caller refuses to run.
	os.WriteFile(file, []byte("{"), 0o644)
	if _, _, err := OwnProgram(file); err == nil {
		t.Fatal("a broken record was accepted")
	}
	write(box.ProgramSpec{What: "nothing to run"})
	if _, _, err := OwnProgram(file); err == nil {
		t.Fatal("a record that names no program was accepted")
	}
	// A record that the caller may not read means that the caller is
	// inside the commands' restriction already.
	if os.Getuid() != 0 {
		os.Chmod(file, 0)
		if _, found, err := OwnProgram(file); err != nil || found != Restricted {
			t.Fatalf("with a record that cannot be read: %d, %v", found, err)
		}
	}
}

// In a box that runs a program of the owner's the restriction is mounted
// over zsh as well, which Claude Code chooses before bash when it is left
// to choose; the list for an OpenCode box is as it was.
func TestTheShellsWrappedForAProgram(t *testing.T) {
	if !slices.Equal(ProgramWrapped, []string{"bash", "sh", "git", "zsh"}) || !slices.Equal(Wrapped, []string{"bash", "sh", "git"}) {
		t.Fatalf("wrapped for a program: %v; for OpenCode: %v", ProgramWrapped, Wrapped)
	}
}
