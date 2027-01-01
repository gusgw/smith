package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"smith/internal/archive"
	"smith/internal/rootd"
)

// The tests here are of faults that were found by trying to break a move:
// something lost, something added, a key that travelled, or an
// import cut short that did not end as a whole one does.

// changed writes a copy of an archive, with its seal, in which the contents
// of one file are changed, as someone can who has the file and not the
// agent's identity.
func changed(t *testing.T, file, entry string, change func([]byte) []byte) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	whole := bytes.NewReader(b)
	gz, err := gzip.NewReader(whole)
	if err != nil {
		t.Fatal(err)
	}
	gz.Multistream(false)
	var out bytes.Buffer
	packed := gzip.NewWriter(&out)
	from, to, found := tar.NewReader(gz), tar.NewWriter(packed), false
	for {
		h, err := from.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(from)
		if h.Name == entry {
			body, found = change(body), true
			h.Size = int64(len(body))
		}
		h.PAXRecords = nil
		if err := to.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		to.Write(body)
	}
	if !found {
		t.Fatalf("the archive has no entry %s", entry)
	}
	to.Close()
	packed.Close()
	io.Copy(io.Discard, gz)
	// The seal, as it was.
	seal := b[bytes.LastIndex(b, []byte{0x1f, 0x8b, 0x08}):]
	path := filepath.Join(t.TempDir(), "changed.tar.gz")
	if err := os.WriteFile(path, append(out.Bytes(), seal...), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// noted is what an archive holds of a file in the project, or "".
func noted(t *testing.T, file, path string) string {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	into := t.TempDir()
	if err := archive.Unpack(f, archive.Targets{Project: into}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(into, path))
	return string(b)
}

// Someone changes an archive on its way: a file of the project, the
// conversation, the list of what the agent is granted, or its rooms. They
// can write everything in it but its seal. The import refuses it once the
// agent's identity is recovered, before anything is unpacked, and takes back
// what it had made: no record, no folder, no new device. The copy on the old
// machine is as it was, and the archive as it was exported is then taken.
func TestAnArchiveThatWasChangedIsRefused(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, from)
	from.root(rootd.Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: filepath.Join(folder, ".env")})
	from.rooms = map[string]any{"!abc:example.org": map[string]any{"members": []string{"@owner:example.org"}, "creators": []string{}}}
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	more := func(b []byte) []byte { return append(b, "and more"...) }
	replace := func(old, new string) func([]byte) []byte {
		return func(b []byte) []byte {
			if !bytes.Contains(b, []byte(old)) {
				t.Fatalf("no %q to change", old)
			}
			return bytes.ReplaceAll(b, []byte(old), []byte(new))
		}
	}
	into := filepath.Join(to.home, "agents", "alice")
	for what, path := range map[string]string{
		"a file of the project": changed(t, file, "project/README.md", more),
		"the conversation":      changed(t, file, "opencode/opencode.db", more),
		"a grant":               changed(t, file, archive.ManifestName, replace("token=search-api", "token=all-of-them")),
		"the rooms":             changed(t, file, archive.ManifestName, replace("\"members\": [\n", "\"members\": [\n        \"@mallory:example.org\",\n")),
	} {
		to.typed, to.adopted = []string{movePassword, moveRecovery}, ""
		code, out := to.run("\nyes\n", "import", path)
		if code == 0 {
			t.Errorf("%s was changed, and the archive was imported:\n%s", what, out)
		}
		has(t, what, out, "alice's key holder did not seal it as it is", "Nothing of it was unpacked, and what was made for it is taken back.",
			"copy the file again from the machine it was written on")
		if strings.Contains(out, "Unpacked") || to.adopted != "" {
			t.Errorf("%s was changed, and something of the archive was taken:\n%s", what, out)
		}
		if _, err := os.Lstat(into); err == nil {
			t.Errorf("%s: the folder that the import made was left", what)
		}
		if _, err := os.Lstat(to.record("alice")); err == nil {
			t.Errorf("%s: the record that the import made was left", what)
		}
		if got := hs.list(); !slices.Equal(got, []string{from.device}) {
			t.Fatalf("%s: the account's devices are %v, want only the old copy's, %s", what, got, from.device)
		}
	}
	to.typed = []string{movePassword, moveRecovery}
	if code, out := to.run("\nyes\n", "import", file); code != 0 || !strings.Contains(out, "alice is ready on this machine") {
		t.Fatalf("the archive as it was exported was not imported: %d\n%s", code, out)
	}
	if got := read(filepath.Join(into, "README.md")); got != "the project\n" {
		t.Errorf("the project arrived as %q", got)
	}
}

// An import that runs out of room, or is stopped by another fault while it
// unpacks, keeps nothing of what it had written, nor the room that it took,
// and signs nobody out; run again, it goes on.
func TestAnImportThatCannotUnpackKeepsNothing(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, from)
	from.root(rootd.Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: filepath.Join(folder, ".env")})
	const large = 9 << 20
	write(t, filepath.Join(folder, "zz-last.bin"), strings.Repeat("z", large))
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	// No file may grow past 8 MiB for a while, as if the disk were full.
	var was unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &was); err != nil {
		t.Fatal(err)
	}
	full := func(on bool) {
		lim := was
		if on {
			lim.Cur = 8 << 20
		}
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &lim); err != nil {
			t.Fatal(err)
		}
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	into := filepath.Join(to.home, "agents", "alice")
	to.typed = []string{movePassword, moveRecovery}
	full(true)
	code, out := to.run("\nyes\n", "import", file)
	full(false)
	if code == 0 {
		t.Fatalf("an import with no room went through:\n%s", out)
	}
	has(t, "an import with no room", out, "unpacking the archive: writing zz-last.bin: file too large", "run the same import again")
	if left, err := os.ReadDir(into); err != nil || len(left) != 0 {
		t.Errorf("what had been unpacked was kept: %v %v", left, err)
	}
	if got := hs.list(); !slices.Contains(got, from.device) {
		t.Errorf("the old copy was signed out before the new one was whole: %v", got)
	}
	to.typed = []string{movePassword}
	if code, out := to.run("", "import", file); code != 0 || !strings.Contains(out, "alice is ready on this machine") {
		t.Fatalf("the import run again: %d\n%s", code, out)
	}
	if got := read(filepath.Join(into, "zz-last.bin")); len(got) != large {
		t.Errorf("the last file arrived as %d bytes", len(got))
	}
}

// An import that is cut short once the agent's identity is recovered, and
// before the root service is told of its account, and is then run again,
// makes the same agent as one that was not cut short: its account is in its
// record. Without it the agent could not be exported again, and the rule
// that two agents never share an account would not hold for it.
func TestAnImportCutShortAfterTheRecoveryKeepsTheAccount(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := anAgent(t, from)
	from.root(rootd.Request{Op: "revoke", Agent: "alice", Kind: "hide", Value: filepath.Join(folder, ".env")})
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	if code, out := from.run("", "export", "alice", file); code != 0 {
		t.Fatalf("the export failed:\n%s", out)
	}
	cut := true
	to.refuse = func(r rootd.Request) string {
		if cut && r.Op == "account" && r.Kind == "set" {
			return "the command was interrupted here"
		}
		return ""
	}
	to.typed = []string{movePassword, moveRecovery}
	if code, out := to.run("\nyes\n", "import", file); code == 0 {
		t.Fatalf("the import was not cut short:\n%s", out)
	}
	cut = false
	to.typed = []string{movePassword}
	code, out := to.run("", "import", file)
	if code != 0 {
		t.Fatalf("the import run again failed:\n%s", out)
	}
	has(t, "the import run again", out, "Already logged in as "+moveAccount, "alice is ready on this machine")
	if got := read(to.record("alice", "agent.json")); !strings.Contains(got, moveAccount) {
		t.Errorf("the agent's record does not name its account:\n%s", got)
	}
	to.root(rootd.Request{Op: "new", Agent: "bob", Folder: t.TempDir(), Model: "m"})
	if resp, err := rootd.Call(to.e.Socket, rootd.Request{Op: "account", Kind: "check", Agent: "bob", Value: moveAccount}); err != nil || resp.OK {
		t.Errorf("a second agent may take the same account: %+v %v", resp, err)
	}
	if code, out := to.run("", "export", "alice", filepath.Join(t.TempDir(), "again.tar.gz")); code != 0 {
		t.Errorf("the agent cannot be exported again:\n%s", out)
	}
}

// What is hidden from the agent is left out of the archive, whatever its
// name is. A name may begin with two dots, as the folder ..data does in
// which Kubernetes keeps the files of a secret.
func TestAHiddenPathIsLeftOutWhateverItsName(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	hs := &homeserver{}
	m := newMachine(t, hs, "@owner:example.org")
	folder := filepath.Join(m.home, "agents", "alice")
	write(t, filepath.Join(folder, "README.md"), "the project\n")
	write(t, filepath.Join(folder, "..data", "password"), "HIDDEN-FROM-THE-AGENT")
	m.root(rootd.Request{Op: "new", Agent: "alice", Folder: folder, Model: "m"})
	m.root(rootd.Request{Op: "account", Kind: "set", Agent: "alice", Value: moveAccount})
	m.root(rootd.Request{Op: "grant", Agent: "alice", Kind: "hide", Value: filepath.Join(folder, "..data")})
	m.device = m.hs.login()
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	code, out := m.run("", "export", "alice", file)
	if code != 0 {
		t.Fatal(out)
	}
	has(t, "the export", out, "..data: it is hidden from the agent")
	if got := noted(t, file, "..data/password"); got != "" {
		t.Errorf("a path hidden from the agent is in the archive: %q", got)
	}
}

// An archive holds no key that the agent's own box keeps from it. An agent
// may have its owner's home folder for its own; its box then has another
// folder in the place of ~/.ssh, with public keys alone. On the new machine
// the agent's folder is another, where nothing would cover the owner's
// private keys. They are left out, and the export says so.
func TestAnExportOfAHomeFolderLeavesTheKeysThatTheBoxCovers(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	m := newMachine(t, &homeserver{}, "@owner:example.org")
	write(t, filepath.Join(m.home, "notes.txt"), "notes\n")
	write(t, filepath.Join(m.home, ".ssh", "id_ed25519"), "THE-OWNER'S-PRIVATE-KEY")
	m.root(rootd.Request{Op: "new", Agent: "alice", Folder: m.home, Model: "m"})
	m.root(rootd.Request{Op: "account", Kind: "set", Agent: "alice", Value: moveAccount})
	m.device = m.hs.login()
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	code, out := m.run("", "export", "alice", file)
	if code != 0 {
		t.Fatal(out)
	}
	has(t, "the export", out, ".ssh: the box covers it with a folder of its own, so the agent has never seen it")
	if got := noted(t, file, ".ssh/id_ed25519"); got != "" {
		t.Errorf("the archive holds the owner's private key")
	}
	if got := noted(t, file, "notes.txt"); got != "notes\n" {
		t.Errorf("the rest of the folder arrived as %q", got)
	}
}

// An export takes the agent's folder, and nothing that a link in its place
// leads to. An agent's folder may lie in a folder of another agent's, which
// can then put a link there: a start refuses such a folder, since it would
// give the agent whatever the link leads to, and so does an export.
func TestAnExportDoesNotFollowALinkInTheFoldersPlace(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	m := newMachine(t, &homeserver{}, "@owner:example.org")
	projects := filepath.Join(m.home, "projects")
	web := filepath.Join(projects, "web")
	write(t, filepath.Join(web, "index.html"), "the project\n")
	write(t, filepath.Join(m.home, ".ssh", "id_ed25519"), "THE-OWNER'S-OWN-SSH-KEY")
	m.root(rootd.Request{Op: "new", Agent: "overseer", Folder: projects, Model: "m"})
	m.root(rootd.Request{Op: "new", Agent: "web", Folder: web, Model: "m"})
	m.root(rootd.Request{Op: "account", Kind: "set", Agent: "web", Value: moveAccount})
	m.device = m.hs.login()
	if err := os.Rename(web, filepath.Join(projects, "web-old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.ssh", web); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "web.tar.gz")
	code, out := m.run("", "export", "web", file)
	if code == 0 {
		t.Fatalf("an export followed a link that another agent put in the folder's place:\n%s", out)
	}
	has(t, "the export", out, "leads through the link "+web, "Nothing of the archive is kept, and web is not marked as moved.")
	if _, err := os.Lstat(file); err == nil {
		t.Error("the archive was kept")
	}
}

// gitIn runs git in a folder as a user with no settings of their own.
func gitIn(home, dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.org", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.org"}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Each repository of a project works where it arrives as it did where it
// was. Git keeps whole paths in one with a second working tree, in that
// tree, and in a clone that borrows another's objects; they are written anew
// for the new folder, so that a commit which only the second tree holds is
// still there after git has tidied up. A working tree whose repository lies
// outside the project cannot work without it, and both commands say so.
func TestEachRepositoryWorksWhereItArrives(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	hs := &homeserver{}
	from, to := newMachine(t, hs, "@owner:example.org"), newMachine(t, hs, "@owner:example.org")
	folder := filepath.Join(from.home, "work", "alice")
	os.MkdirAll(folder, 0o755)
	git := func(home, dir string, args ...string) string {
		t.Helper()
		out, err := gitIn(home, dir, args...)
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return out
	}
	repo := func(dir string) {
		t.Helper()
		os.MkdirAll(dir, 0o755)
		git(from.home, dir, "init", "-q", "-b", "main")
		write(t, filepath.Join(dir, "a.txt"), "one\n")
		git(from.home, dir, "add", ".")
		git(from.home, dir, "commit", "-q", "-m", "one")
	}
	repo(filepath.Join(folder, "app"))
	review := filepath.Join(folder, "app-review")
	git(from.home, filepath.Join(folder, "app"), "worktree", "add", "-q", "--detach", review)
	write(t, filepath.Join(review, "b.txt"), "only here\n")
	git(from.home, review, "add", "b.txt")
	git(from.home, review, "commit", "-q", "-m", "work on no branch")
	write(t, filepath.Join(review, "b.txt"), "not yet committed\n")
	repo(filepath.Join(folder, "lib"))
	git(from.home, folder, "clone", "-q", "--shared", filepath.Join(folder, "lib"), filepath.Join(folder, "lib-copy"))
	repo(filepath.Join(from.home, "main-site"))
	git(from.home, filepath.Join(from.home, "main-site"), "worktree", "add", "-q", "-b", "agent", filepath.Join(folder, "site"))

	from.root(rootd.Request{Op: "new", Agent: "alice", Folder: folder, Model: "m"})
	from.root(rootd.Request{Op: "account", Kind: "set", Agent: "alice", Value: moveAccount})
	from.device = hs.login()
	was := map[string]string{}
	for _, d := range []string{"app", "app-review", "lib", "lib-copy"} {
		was[d] = git(from.home, filepath.Join(folder, d), "log", "--format=%H %s") + "\n" + git(from.home, filepath.Join(folder, d), "status", "--short")
	}
	file := filepath.Join(t.TempDir(), "alice.tar.gz")
	code, exported := from.run("", "export", "alice", file)
	if code != 0 {
		t.Fatal(exported)
	}
	to.typed = []string{movePassword, moveRecovery}
	code, imported := to.run("\nyes\n", "import", file)
	if code != 0 {
		t.Fatal(imported)
	}
	outside := "site/.git: git needs what lies outside the folder, and is not in the archive: " + filepath.Join(from.home, "main-site", ".git", "worktrees", "site")
	has(t, "the export", exported, outside)
	has(t, "the import", imported, "These git repositories depend on something that is not in it:", outside)
	// The new machine is another: nothing of the old one's is there.
	gone := from.home + "-elsewhere"
	if err := os.Rename(from.home, gone); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(gone, from.home)
	arrived := filepath.Join(to.home, "agents", "alice")
	// What git does by itself, now and then, to a repository whose second
	// working tree it cannot find.
	git(to.home, filepath.Join(arrived, "app"), "worktree", "prune", "--expire", "now")
	for d, want := range was {
		at := filepath.Join(arrived, d)
		if got := git(to.home, at, "log", "--format=%H %s") + "\n" + git(to.home, at, "status", "--short"); got != want {
			t.Errorf("%s arrived with\n%s\nwant\n%s", d, got, want)
		}
		git(to.home, at, "fsck", "--no-dangling")
	}
	if list := git(to.home, filepath.Join(arrived, "app"), "worktree", "list"); !strings.Contains(list, filepath.Join(arrived, "app-review")) {
		t.Errorf("the repository does not know its second working tree: %s", list)
	}
}
