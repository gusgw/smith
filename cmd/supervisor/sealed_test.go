package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"smith/internal/restrict"
)

// The real Claude Code is a large program of another maker's, and a test
// must not let it near the files of whoever runs the tests, nor near
// anything outside this machine. Giving it a home folder of its own in its
// environment is not enough: at its main screen Claude Code 2.1.352 runs
// "ssh -T git@github.com", and ssh takes the home folder from the
// account's own record, where the real keys are. So the tests run Claude
// Code sealed, by the kernel: this test program, started under the name
// "sealed", gives up the account's real home folder but for the folders
// the test names, and every connection to a port below 1024, where the
// services of other machines listen; then it becomes the program named by
// its arguments. The stand-ins that the tests start listen on ports above
// those, on this machine. The tests also put a program of their own before
// ssh on the search path, so that none is started at all.

// sealedKeep names, in the environment, the folders inside the home folder
// that a sealed program keeps, separated by colons. sealedHome names the
// home folder for the test of the seal itself, which is run under another
// name so that nothing in the environment can turn the real seal aside.
const (
	sealedKeep = "TEST_SEALED_KEEP"
	sealedHome = "TEST_SEALED_HOME"
)

// sealed returns the program that seals what follows it on a command line,
// made in dir, and the settings that go with it: what it keeps, which is
// the tests' temporary folders, the folder of the real Claude Code and this
// test program's; and a search path on which ssh is a program that does
// nothing but note that it was asked for, in dir/ssh-was-asked-for.
func sealed(t *testing.T, dir string) (program string, settings []string) {
	t.Helper()
	program = filepath.Join(dir, "sealed")
	if err := os.Symlink(os.Args[0], program); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	var keep []string
	for _, k := range []string{os.TempDir(), filepath.Dir(os.Getenv("CLAUDE_BIN")), filepath.Dir(os.Args[0])} {
		if real, err := filepath.EvalSymlinks(k); err == nil {
			keep = append(keep, real)
		}
	}
	stubs := filepath.Join(dir, "in-place-of")
	if err := os.MkdirAll(stubs, 0o755); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(dir, "ssh-was-asked-for")
	if err := os.WriteFile(filepath.Join(stubs, "ssh"), []byte("#!/bin/sh\necho \"$*\" >> "+note+"\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return program, []string{sealedKeep + "=" + strings.Join(keep, ":"), "PATH=" + stubs + ":/usr/bin:/bin"}
}

// sealPolicy is what a sealed program gives up: every entry of home that
// does not lead to a folder in keep, and the ports below 1024.
func sealPolicy(home string, keep []string) (restrict.Policy, error) {
	p := restrict.Policy{Root: "/", FirstPort: 1, LastPort: 1023, AbstractSockets: true}
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			kept, leads := false, false
			for _, k := range keep {
				kept = kept || k == path || strings.HasPrefix(path, k+"/")
				leads = leads || strings.HasPrefix(k, path+"/")
			}
			switch {
			case kept:
			case leads:
				if err := walk(path); err != nil {
					return err
				}
			default:
				p.Hide = append(p.Hide, path)
			}
		}
		return nil
	}
	return p, walk(home)
}

// asSealed is this program run under the name "sealed", which gives up the
// real home folder of the account, or, for the test of the seal itself,
// under the name "sealed-as-if", which gives up the folder that the test
// names as if it were the home folder.
func asSealed(asIf bool) {
	fail := func(what any) {
		fmt.Fprintln(os.Stderr, "sealing a test's program:", what)
		os.Exit(126)
	}
	home := os.Getenv(sealedHome)
	if !asIf {
		u, err := user.Current()
		if err != nil || u.HomeDir == "" {
			fail(fmt.Sprintf("the account's home folder is not known (%v)", err))
		}
		home = u.HomeDir
	}
	home, err := filepath.EvalSymlinks(home)
	if err != nil || home == "/" {
		fail(fmt.Sprintf("the home folder %q cannot be sealed (%v)", home, err))
	}
	if len(os.Args) < 2 || os.Getenv(sealedKeep) == "" {
		fail("no program, or nothing to keep")
	}
	policy, err := sealPolicy(home, strings.Split(os.Getenv(sealedKeep), ":"))
	if err != nil {
		fail(err)
	}
	runtime.LockOSThread()
	if err := policy.Apply(); err != nil {
		fail(err)
	}
	fail(syscall.Exec(os.Args[1], os.Args[1:], os.Environ()))
}

// The seal takes away what it should and leaves what the tests need. It is
// tried on a folder of the test's own making, as if that were the home
// folder: a sealed command cannot read a file there outside the folders it
// keeps, by its path or through a link, cannot make one there, and cannot
// connect to a port below 1024; it can still read and write in a folder
// that is kept and connect to a port above; and ssh, asked for by name, is
// the program that only notes it.
func TestASealedProgramIsKeptFromTheHomeFolderAndFromOtherMachines(t *testing.T) {
	if restrict.ABI() < restrict.NetABI {
		t.Skipf("the kernel's Landlock is version %d; this test needs %d", restrict.ABI(), restrict.NetABI)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, kept := filepath.Join(dir, "home"), filepath.Join(dir, "home", "a", "kept")
	for _, d := range []string{kept, filepath.Join(home, "a", "beside"), filepath.Join(home, "other")} {
		os.MkdirAll(d, 0o700)
	}
	for _, f := range []string{filepath.Join(home, "at-the-top"), filepath.Join(home, "other", "file"), filepath.Join(home, "a", "beside", "file")} {
		os.WriteFile(f, []byte("not to be read"), 0o600)
	}
	os.WriteFile(filepath.Join(kept, "inside"), []byte("to be read"), 0o600)
	os.Symlink(filepath.Join(home, "other", "file"), filepath.Join(kept, "a-link"))
	l := ordinaryPort(t)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	host, port, _ := strings.Cut(l.Addr().String(), ":")
	// The program in ssh's place notes what it was asked in the folder it
	// is made in, so that folder is the one kept.
	_, settings := sealed(t, kept)
	asIf := filepath.Join(dir, "sealed-as-if")
	if err := os.Symlink(os.Args[0], asIf); err != nil {
		t.Fatal(err)
	}
	probe := strings.Join([]string{
		`cat ` + filepath.Join(home, "at-the-top") + ` 2>&1; echo "top=$?"`,
		`cat ` + filepath.Join(home, "other", "file") + ` 2>&1; echo "other=$?"`,
		`cat ` + filepath.Join(home, "a", "beside", "file") + ` 2>&1; echo "beside=$?"`,
		`cat ` + filepath.Join(kept, "a-link") + ` 2>&1; echo "link=$?"`,
		`touch ` + filepath.Join(home, "made") + ` 2>/dev/null; echo "made=$?"`,
		`cat ` + filepath.Join(kept, "inside") + `; echo; echo "inside=$?"`,
		`echo x > ` + filepath.Join(kept, "written") + `; echo "written=$?"`,
		`ssh -T git@example.invalid; echo "ssh=$?"`,
		`(exec 3<>/dev/tcp/127.0.0.1/22) 2>&1 | grep -q 'Permission denied'; echo "port22=$?"`,
		`(exec 3<>/dev/tcp/127.0.0.1/443) 2>&1 | grep -q 'Permission denied'; echo "port443=$?"`,
		`(exec 3<>/dev/tcp/` + host + `/` + port + `) 2>/dev/null; echo "high=$?"`,
	}, "; ")
	cmd := exec.Command(asIf, "/usr/bin/bash", "-c", probe)
	// What is kept is the one folder, and not the tests' own, which the
	// pretended home folder lies in.
	cmd.Env = []string{sealedHome + "=" + home, sealedKeep + "=" + kept}
	for _, s := range settings {
		if strings.HasPrefix(s, "PATH=") {
			cmd.Env = append(cmd.Env, s)
		}
	}
	out, err := cmd.CombinedOutput()
	got := string(out)
	t.Logf("%v\n%s", err, got)
	if err != nil {
		t.Fatal("the sealed command did not run")
	}
	for _, want := range []string{"top=1", "other=1", "beside=1", "link=1", "made=1", "to be read", "inside=0", "written=0", "ssh=255", "port22=0", "port443=0", "high=0"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in what the sealed command printed", want)
		}
	}
	if strings.Contains(got, "not to be read") {
		t.Errorf("the sealed command read a file outside what it keeps")
	}
	if b, _ := os.ReadFile(filepath.Join(kept, "ssh-was-asked-for")); !strings.Contains(string(b), "-T git@example.invalid") {
		t.Errorf("ssh was not the program that only notes it: %q", b)
	}
	// The policy itself, for a home folder with a folder to keep two
	// levels down: everything else at each level is given up.
	p, err := sealPolicy(home, []string{kept})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{filepath.Join(home, "at-the-top"), filepath.Join(home, "other"), filepath.Join(home, "a", "beside")} {
		found := false
		for _, h := range p.Hide {
			found = found || h == want
		}
		if !found {
			t.Errorf("%s is not given up: %v", want, p.Hide)
		}
	}
	for _, h := range p.Hide {
		if h == kept || strings.HasPrefix(kept, h+"/") {
			t.Errorf("%s, which leads to what is kept, is given up", h)
		}
	}
}
