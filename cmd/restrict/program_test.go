package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"smith/internal/box"
	"smith/internal/restrict"
)

// The proof that a box's supervisor runs before it starts a program of the
// owner's passes when both restrictions are in force, and names what is
// open when one is not: with only the program's, the program's own secrets,
// the folder beside them and the box's record; with none, the supervisor's
// folder, the agents' ports and another process's environment as well. A
// secret that is a folder is proved by the files in it, since a folder's
// names can always be listed; one that does not exist yet, by the folder
// it would be made in.
func TestTheProofForAProgramOfTheOwners(t *testing.T) {
	if os.Getenv("PROOF_CHILD") != "" {
		proofChild()
		return
	}
	if restrict.ABI() < restrict.NetABI {
		t.Skipf("the kernel's Landlock is version %d; this test needs %d", restrict.ABI(), restrict.NetABI)
	}
	dir := t.TempDir()
	for _, d := range []string{"sockets", "record", "claude/anthropic/credentials", "claude/projects"} {
		os.MkdirAll(filepath.Join(dir, d), 0o700)
	}
	record := filepath.Join(dir, "record", "program.json")
	secrets := []string{filepath.Join(dir, "claude", ".credentials.json"), filepath.Join(dir, "claude", "anthropic"),
		filepath.Join(dir, "claude", "not-made-yet")}
	b, _ := json.Marshal(box.ProgramSpec{What: "a test program", Path: "/usr/bin/true", Secrets: secrets})
	os.WriteFile(record, b, 0o644)
	os.WriteFile(secrets[0], []byte("a login"), 0o600)
	os.WriteFile(filepath.Join(secrets[1], "credentials", "default.json"), []byte("a token"), 0o600)
	find := func(how string) []string {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestTheProofForAProgramOfTheOwners$")
		cmd.Env = append(os.Environ(), "PROOF_CHILD="+how, "PROOF_DIR="+dir, "PROOF_PARENT="+strconv.Itoa(os.Getpid()))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v\n%s", how, err, out)
		}
		var problems []string
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &problems); err != nil {
			t.Fatalf("%s: %v\n%s", how, err, out)
		}
		return problems
	}
	if problems := find("both"); len(problems) != 0 {
		t.Errorf("with both restrictions in force, the proof found: %q", problems)
	}
	only := strings.Join(find("program"), "\n")
	for _, want := range []string{
		"the program's secret " + secrets[0] + " can be read",
		"the program's secret " + filepath.Join(secrets[1], "credentials", "default.json") + " can be read",
		"a file can be made in the program's secret " + secrets[1],
		"a file can be made in the folder of the program's secret " + secrets[2],
		"the box's record of its program can be read",
	} {
		if !strings.Contains(only, want) {
			t.Errorf("with only the program's restriction, the proof did not say %q:\n%s", want, only)
		}
	}
	for _, not := range []string{"supervisor's socket", "port", "environment", "multipath"} {
		if strings.Contains(only, not) {
			t.Errorf("with the program's restriction in force, the proof spoke of %q:\n%s", not, only)
		}
	}
	none := strings.Join(find("none"), "\n")
	for _, want := range []string{"a file can be made in the folder of the supervisor's socket", "another process's environment can be read",
		"the agents' port " + strconv.Itoa(restrict.FirstPort), "a command can listen on the agents' port " + strconv.Itoa(restrict.LastPort)} {
		if !strings.Contains(none, want) {
			t.Errorf("with no restriction, the proof did not say %q:\n%s", want, none)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "sockets", ".check-"+strconv.Itoa(os.Getpid()))); err == nil {
		t.Error("the proof left its probe behind")
	}
}

// proofChild restricts itself as the test asks, as a box's program and
// then its commands are restricted, with the test's folders in the box's
// places, and prints what the proof finds.
func proofChild() {
	dir := os.Getenv("PROOF_DIR")
	sockets, record := filepath.Join(dir, "sockets"), filepath.Join(dir, "record", "program.json")
	spec, err := box.ReadProgram(record)
	if err != nil {
		os.Stderr.WriteString(err.Error())
		os.Exit(1)
	}
	how := os.Getenv("PROOF_CHILD")
	runtime.LockOSThread()
	if how == "program" || how == "both" {
		program := restrict.Program()
		program.Hide = append(program.Hide, sockets)
		if err := program.Apply(); err != nil {
			os.Stderr.WriteString(err.Error())
			os.Exit(1)
		}
	}
	if how == "both" {
		commands, found, err := restrict.OwnProgram(record)
		if err == nil && found == restrict.Secrets {
			commands.Hide = append(commands.Hide, sockets)
			err = commands.Apply()
		}
		if err != nil || found != restrict.Secrets {
			os.Stderr.WriteString("the commands' restriction was not applied")
			os.Exit(1)
		}
	}
	b, _ := json.Marshal(append([]string{}, programProblems(os.Getenv("PROOF_PARENT"), spec.Secrets, record, sockets)...))
	os.Stdout.Write(append([]byte("\n"), b...))
	os.Exit(0)
}
