package restrict

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"smith/internal/box"
)

// Everything beside each folder on the way down to a hidden path is
// allowed; the hidden paths and the folders above them are not.
func TestAllowedLeavesOutHiddenPathsAndTheFoldersAboveThem(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"usr/bin", "run/x/secrets", "run/x/ssh", "var/lib/x/data"} {
		os.MkdirAll(filepath.Join(root, p), 0o755)
	}
	for _, f := range []string{"run/x/secrets/password", "run/x/secrets/env", "etc"} {
		os.WriteFile(filepath.Join(root, f), nil, 0o644)
	}
	p := Policy{Root: root, Hide: []string{
		filepath.Join(root, "run/x/secrets/password"),
		filepath.Join(root, "var/lib/x/data"),
		filepath.Join(root, "run/x/missing"),
	}}
	got, err := p.Allowed()
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		got[i], _ = filepath.Rel(root, got[i])
	}
	slices.Sort(got)
	want := []string{"etc", "run/x/secrets/env", "run/x/ssh", "usr"}
	if !slices.Equal(got, want) {
		t.Fatalf("allowed %v, want %v", got, want)
	}
	if _, err := (Policy{Root: root, Hide: []string{"/elsewhere"}}).Allowed(); err == nil {
		t.Fatal("a hidden path outside the top folder was accepted")
	}
}

// What a restricted process finds, reported by the child process in
// TestApplyRefusesWhatThePolicyTakesAway.
type findings struct {
	Hidden, Above, List, Beside, Write, Environ, Blocked, Open string
}

// A real restriction, applied in a child process: hidden files cannot be
// read and nothing can be made beside them, though their folder can be
// listed; everything else is untouched; connections
// to the closed ports are refused and to others are not, and another
// process's environment cannot be read.
func TestApplyRefusesWhatThePolicyTakesAway(t *testing.T) {
	if os.Getenv("RESTRICT_TEST_CHILD") == "1" {
		child()
		return
	}
	if ABI() < NetABI {
		t.Skipf("the kernel's Landlock is version %d; this test needs %d", ABI(), NetABI)
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "a"), 0o755)
	os.MkdirAll(filepath.Join(dir, "b"), 0o755)
	os.WriteFile(filepath.Join(dir, "a", "secret"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "a", "other"), []byte("x"), 0o644)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer closed.Close()
	open, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestApplyRefusesWhatThePolicyTakesAway$")
	cmd.Env = append(os.Environ(), "RESTRICT_TEST_CHILD=1", "RESTRICT_TEST_DIR="+dir,
		"RESTRICT_TEST_CLOSED="+port(closed), "RESTRICT_TEST_OPEN="+port(open),
		"RESTRICT_TEST_PARENT="+strconv.Itoa(os.Getpid()))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	var f findings
	if err := json.Unmarshal(lastLine(out), &f); err != nil {
		t.Fatalf("child output: %v\n%s", err, out)
	}
	want := findings{Hidden: "refused", Above: "refused", List: "ok", Beside: "ok", Write: "ok",
		Environ: "refused", Blocked: "refused", Open: "ok"}
	if f != want {
		t.Fatalf("restricted child found %+v, want %+v", f, want)
	}
}

func child() {
	dir := os.Getenv("RESTRICT_TEST_DIR")
	closed, _ := strconv.Atoi(os.Getenv("RESTRICT_TEST_CLOSED"))
	runtime.LockOSThread()
	p := Policy{Root: "/", Hide: []string{filepath.Join(dir, "a", "secret")}, FirstPort: closed, LastPort: closed}
	if err := p.Apply(); err != nil {
		os.Stderr.WriteString(err.Error())
		os.Exit(1)
	}
	result := func(err error) string {
		switch {
		case err == nil:
			return "ok"
		case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EACCES):
			return "refused"
		default:
			return err.Error()
		}
	}
	read := func(path string) error {
		f, err := os.Open(path)
		if err == nil {
			f.Close()
		}
		return err
	}
	dial := func(port string) error {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 5*time.Second)
		if err == nil {
			c.Close()
		}
		return err
	}
	f := findings{
		Hidden:  result(read(filepath.Join(dir, "a", "secret"))),
		Above:   result(os.WriteFile(filepath.Join(dir, "a", "new"), []byte("x"), 0o644)),
		List:    result(read(filepath.Join(dir, "a"))),
		Beside:  result(read(filepath.Join(dir, "a", "other"))),
		Write:   result(os.WriteFile(filepath.Join(dir, "b", "new"), []byte("x"), 0o644)),
		Environ: result(read("/proc/" + os.Getenv("RESTRICT_TEST_PARENT") + "/environ")),
		Blocked: result(dial(os.Getenv("RESTRICT_TEST_CLOSED"))),
		Open:    result(dial(os.Getenv("RESTRICT_TEST_OPEN"))),
	}
	b, _ := json.Marshal(f)
	os.Stdout.Write(append([]byte("\n"), b...))
	os.Exit(0)
}

func port(l net.Listener) string { return strconv.Itoa(l.Addr().(*net.TCPAddr).Port) }

func lastLine(b []byte) []byte {
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	return lines[len(lines)-1]
}

// Settings that point a command into OpenCode's own folders are dropped;
// everything else is kept.
func TestCommandEnvDropsOpenCodesFolders(t *testing.T) {
	keep := []string{"HOME=/home/a", "PATH=/usr/bin", "OTHER=" + box.Config + "uration"}
	in := append([]string{"XDG_CONFIG_HOME=" + box.Config, "XDG_DATA_HOME=" + box.Data + "/data",
		"OPENCODE_CONFIG_DIR=" + box.Config + "/opencode"}, keep...)
	if got := CommandEnv(in); !slices.Equal(got, keep) {
		t.Fatalf("got %v, want %v", got, keep)
	}
}

// The terminal interface's folder is hidden from the agent's commands and
// from OpenCode alike: whatever either wrote there, the interface would
// take as its own settings and plugins.
func TestBothRestrictionsHideTheTerminalsFolder(t *testing.T) {
	for what, p := range map[string]Policy{"commands": Commands(), "OpenCode": OpenCode()} {
		if !slices.Contains(p.Hide, box.Terminal) {
			t.Errorf("the restriction on %s does not hide %s", what, box.Terminal)
		}
	}
}
