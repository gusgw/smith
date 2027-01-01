package archive

import (
	"archive/tar"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The tests compare modes, which the system's mask for new files changes.
func TestMain(m *testing.M) {
	unix.Umask(0o022)
	os.Exit(m.Run())
}

// manifest is a manifest that names every part.
func manifest() Manifest {
	return Manifest{MadeBy: "test", MadeAt: time.Unix(1_700_000_000, 0).UTC(), Kind: KindOpenCode,
		Parts:  []string{PartBridge, PartOpenCode, PartTerminal, PartInbox, PartOutbox, PartProject},
		Agent:  Agent{Name: "helper", Folder: "/home/old/helper", Owner: "@owner:example.org"},
		Grants: []string{"bind=/home/old/helper", "token=search-api"}}
}

// aSeal has the form of a seal. Whether a seal is right only a key holder
// can say, so to these tests any will do.
var aSeal = strings.Repeat("5ea1", 16)

// write makes an archive with fill, and returns it with its end.
func write(t *testing.T, fill func(a *Writer)) ([]byte, End) {
	t.Helper()
	var buf bytes.Buffer
	a, err := NewWriter(&buf, manifest())
	if err != nil {
		t.Fatal(err)
	}
	fill(a)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Seal(aSeal); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), a.End()
}

func put(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // whatever the mask
		t.Fatal(err)
	}
}

// listing describes every path in a folder: its kind, its mode, and its
// contents or where it leads.
func listing(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			to, _ := os.Readlink(p)
			out[rel] = "link to " + to
		case fi.IsDir():
			out[rel] = "folder " + fi.Mode().Perm().String()
		default:
			b, _ := os.ReadFile(p)
			out[rel] = "file " + fi.Mode().Perm().String() + " " + string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func left(end End) map[string]string {
	out := map[string]string{}
	for _, n := range end.LeftOut {
		out[n.Path] = n.Why
	}
	return out
}

// A folder comes out of an archive as it went in: its folders, an empty one
// among them, its files with their contents, modes and times, and its links
// as links, whatever their names hold.
func TestAnArchiveCarriesAFolderAsItIs(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	odd := "odd \x1b[31mname\nwith\ta\xffbyte"
	put(t, filepath.Join(src, "README.md"), "read me\n", 0o644)
	put(t, filepath.Join(src, "run.sh"), "#!/bin/sh\n", 0o755)
	put(t, filepath.Join(src, "private.txt"), "mine\n", 0o600)
	put(t, filepath.Join(src, "sub", "deep", "naïve café.txt"), "words\n", 0o644)
	put(t, filepath.Join(src, odd), "odd\n", 0o644)
	put(t, filepath.Join(src, ".git", "config"), "[remote \"origin\"]\n\turl = git@example.org:me/project.git\n", 0o644)
	put(t, filepath.Join(src, ".git", "objects", "pack", "pack-1.pack"), strings.Repeat("p", 5000), 0o444)
	if err := os.Mkdir(filepath.Join(src, "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"inside": "sub/deep", "sub/up": "../README.md", "outside": "/etc/hostname", "dangling": "nowhere"} {
		if err := os.Symlink(to, filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	when := time.Unix(1_600_000_000, 123_456_789)
	if err := os.Chtimes(filepath.Join(src, "README.md"), when, when); err != nil {
		t.Fatal(err)
	}

	data, end := write(t, func(a *Writer) {
		// A limit below the pack's size: a repository travels whole.
		if err := a.Tree(PartProject, src, Tree{MaxFile: 1000}); err != nil {
			t.Fatal(err)
		}
	})
	if len(end.LeftOut) != 0 {
		t.Errorf("left out: %+v", end.LeftOut)
	}
	if len(end.Notes) != 1 || end.Notes[0].Path != "outside" || end.Notes[0].Why != NoteLeadsOut {
		t.Errorf("the link that leads out is not noted, or others are: %+v", end.Notes)
	}
	c, err := Inspect(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Parts[PartProject]; got.Files != 7 || c.Links[PartProject] != 4 || c.Folders[PartProject] != 6 {
		t.Errorf("counted %d files, %d links and %d folders, want 7, 4 and 6", got.Files, c.Links[PartProject], c.Folders[PartProject])
	}
	if c.Manifest.Agent.Name != "helper" || c.Manifest.Format != Format || !slices.Equal(c.Manifest.Grants, manifest().Grants) {
		t.Errorf("the manifest came back as %+v", c.Manifest)
	}
	if err := Unpack(bytes.NewReader(data), Targets{Project: dst}); err != nil {
		t.Fatal(err)
	}
	want, got := listing(t, src), listing(t, dst)
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s arrived as %q, want %q", Shown(p), got[p], w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d paths arrived, want %d", len(got), len(want))
	}
	if fi, err := os.Stat(filepath.Join(dst, "README.md")); err != nil || !fi.ModTime().Equal(when) {
		t.Errorf("README.md arrived with the time %v, want %v", fi.ModTime(), when)
	}
}

// An export follows no link, waits on no pipe, and lists what it leaves
// out: a pipe, a socket, a file and a folder it cannot read, a file over
// the limit, and what its caller says to leave. What a link leads to is
// not in the archive.
func TestAnExportFollowsNoLinkAndWaitsOnNoPipe(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	src, elsewhere := t.TempDir(), t.TempDir()
	const secret = "SECRET-OUTSIDE-THE-FOLDER"
	put(t, filepath.Join(elsewhere, "secret.txt"), secret, 0o600)
	put(t, filepath.Join(elsewhere, "dir", "inner.txt"), secret, 0o600)
	put(t, filepath.Join(src, "kept.txt"), "kept\n", 0o644)
	put(t, filepath.Join(src, "big.bin"), strings.Repeat("b", 4096), 0o644)
	put(t, filepath.Join(src, "locked.txt"), "locked\n", 0o000)
	put(t, filepath.Join(src, "locked-folder", "x"), "x\n", 0o644)
	put(t, filepath.Join(src, "site", ".env"), "TOKEN=hidden-token\n", 0o600)
	os.Chmod(filepath.Join(src, "locked-folder"), 0o000)
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "locked-folder"), 0o755) })
	os.Symlink(filepath.Join(elsewhere, "secret.txt"), filepath.Join(src, "to-file"))
	os.Symlink(filepath.Join(elsewhere, "dir"), filepath.Join(src, "to-folder"))
	if err := unix.Mkfifo(filepath.Join(src, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(src, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	done := make(chan struct{})
	var data []byte
	var end End
	go func() {
		defer close(done)
		data, end = write(t, func(a *Writer) {
			err := a.Tree(PartProject, src, Tree{MaxFile: 1000, Leave: func(rel string) string {
				if rel == "site/.env" {
					return WhyHidden
				}
				return ""
			}})
			if err != nil {
				t.Error(err)
			}
		})
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the export waited, as on the pipe")
	}
	got := left(end)
	for path, why := range map[string]string{"pipe": WhyPipe, "socket": WhySocket, "big.bin": WhyLarge, "site/.env": WhyHidden,
		"locked.txt": WhyUnreadable + ": permission denied", "locked-folder": WhyUnreadable + ": permission denied"} {
		if got[path] != why {
			t.Errorf("%s: left out because %q, want %q", path, got[path], why)
		}
	}
	if len(got) != 6 {
		t.Errorf("left out %v", got)
	}
	for _, n := range end.LeftOut {
		if n.Path == "big.bin" && n.Size != 4096 {
			t.Errorf("the large file's size is given as %d", n.Size)
		}
	}
	dst := t.TempDir()
	if err := Unpack(bytes.NewReader(data), Targets{Project: dst}); err != nil {
		t.Fatal(err)
	}
	arrived := listing(t, dst)
	for p, v := range arrived {
		if strings.Contains(v, secret) || strings.Contains(v, "hidden-token") {
			t.Errorf("%s arrived holding what should not travel: %q", p, v)
		}
	}
	if arrived["to-file"] != "link to "+filepath.Join(elsewhere, "secret.txt") || arrived["kept.txt"] != "file -rw-r--r-- kept\n" {
		t.Errorf("arrived: %v", arrived)
	}
	if _, ok := arrived["to-folder/inner.txt"]; ok {
		t.Error("a link to a folder was followed")
	}
}

// A file named by a path of known names is taken only if no folder on the
// way was put in a link's place, and only if it is a plain file.
func TestAFileOfTheRecordIsTakenOnlyAsItIs(t *testing.T) {
	record, elsewhere := t.TempDir(), t.TempDir()
	put(t, filepath.Join(record, "data", "opencode", "opencode.db"), "the database", 0o600)
	put(t, filepath.Join(elsewhere, "opencode", "opencode.db"), "SOMEONE-ELSE'S", 0o600)
	take := func() (string, End) {
		data, end := write(t, func(a *Writer) {
			if err := a.File(PartOpenCode+"/opencode.db", record, "data/opencode/opencode.db"); err != nil {
				t.Fatal(err)
			}
			if err := a.File(PartOpenCode+"/opencode.db-wal", record, "data/opencode/opencode.db-wal"); err != nil {
				t.Fatal(err)
			}
		})
		dst := t.TempDir()
		if err := Unpack(bytes.NewReader(data), Targets{OpenCode: dst}); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(filepath.Join(dst, "opencode.db"))
		return string(b), end
	}
	if got, end := take(); got != "the database" || len(end.LeftOut) != 0 {
		t.Fatalf("took %q, leaving out %+v", got, end.LeftOut)
	}
	// The folder above the file is put in a link's place.
	os.Rename(filepath.Join(record, "data"), filepath.Join(record, "data.real"))
	os.Symlink(elsewhere, filepath.Join(record, "data"))
	if got, end := take(); got != "" || len(end.LeftOut) != 2 || end.LeftOut[0].Why != WhyLink {
		t.Errorf("through a link in a folder's place it took %q, leaving out %+v", got, end.LeftOut)
	}
	// The file itself is.
	os.Remove(filepath.Join(record, "data"))
	os.Rename(filepath.Join(record, "data.real"), filepath.Join(record, "data"))
	os.Remove(filepath.Join(record, "data", "opencode", "opencode.db"))
	os.Symlink(filepath.Join(elsewhere, "opencode", "opencode.db"), filepath.Join(record, "data", "opencode", "opencode.db"))
	if got, end := take(); got != "" || len(end.LeftOut) != 1 || end.LeftOut[0].Why != WhyLink {
		t.Errorf("through a link in the file's place it took %q, leaving out %+v", got, end.LeftOut)
	}
	// A pipe there holds nothing up.
	os.Remove(filepath.Join(record, "data", "opencode", "opencode.db"))
	unix.Mkfifo(filepath.Join(record, "data", "opencode", "opencode.db"), 0o600)
	done := make(chan End, 1)
	go func() { _, end := take(); done <- end }()
	select {
	case end := <-done:
		if len(end.LeftOut) != 1 || end.LeftOut[0].Why != WhyPipe {
			t.Errorf("a pipe in the file's place: %+v", end.LeftOut)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the export waited on a pipe")
	}
}

// The inbox gives up only plain files with the names the bridge gives
// them, and the archive is never a part of itself.
func TestAFlatPartAndTheArchiveItself(t *testing.T) {
	inbox, project := t.TempDir(), t.TempDir()
	put(t, filepath.Join(inbox, "1a2b3c4d-notes.txt"), "notes", 0o644)
	put(t, filepath.Join(inbox, ".hidden"), "x", 0o644)
	put(t, filepath.Join(inbox, "folder", "x"), "x", 0o644)
	os.Symlink("/etc/hostname", filepath.Join(inbox, "link"))
	put(t, filepath.Join(project, "file.txt"), "file", 0o644)
	out, err := os.Create(filepath.Join(project, "archive.part"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	var self unix.Stat_t
	unix.Fstat(int(out.Fd()), &self)
	a, err := NewWriter(out, manifest())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Tree(PartInbox, inbox, Tree{Flat: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.Tree(PartProject, project, Tree{Skip: &self}); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Seal(aSeal); err != nil {
		t.Fatal(err)
	}
	if got := left(a.End()); len(got) != 3 || got[".hidden"] != WhyName || got["folder"] != WhyName || got["link"] != WhyName {
		t.Errorf("left out of the inbox: %v", got)
	}
	out.Seek(0, io.SeekStart)
	c, err := Inspect(out)
	if err != nil {
		t.Fatal(err)
	}
	if c.Parts[PartInbox].Files != 1 || c.Parts[PartProject].Files != 1 {
		t.Errorf("the archive holds %+v", c.Parts)
	}
	in, proj := t.TempDir(), t.TempDir()
	out.Seek(0, io.SeekStart)
	if err := Unpack(out, Targets{Inbox: in, Project: proj}); err != nil {
		t.Fatal(err)
	}
	if got := listing(t, in); len(got) != 1 || got["1a2b3c4d-notes.txt"] != "file -rw-r--r-- notes" {
		t.Errorf("the inbox arrived as %v", got)
	}
	if got := listing(t, proj); len(got) != 1 {
		t.Errorf("the project arrived as %v", got)
	}
}

// A file that is shorter when it is read than when it was found is filled
// out to the size the archive promised, and the export says so; the
// archive stays whole.
func TestAFileThatShrinksIsFilledOutAndSaid(t *testing.T) {
	src := t.TempDir()
	put(t, filepath.Join(src, "shrunk.txt"), "short", 0o644)
	data, end := write(t, func(a *Writer) {
		f, err := os.Open(filepath.Join(src, "shrunk.txt"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := a.tar.WriteHeader(header(PartProject+"/", tar.TypeDir, 0o755, 0, time.Now())); err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		unix.Fstat(int(f.Fd()), &st)
		st.Size = 12 // as it was when the folder was listed
		if err := a.copy(PartProject+"/shrunk.txt", PartProject, "shrunk.txt", f, &st, nil); err != nil {
			t.Fatal(err)
		}
	})
	if len(end.Notes) != 1 || end.Notes[0].Why != NoteChanged {
		t.Errorf("notes: %+v", end.Notes)
	}
	dst := t.TempDir()
	if err := Unpack(bytes.NewReader(data), Targets{Project: dst}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "shrunk.txt")); string(b) != "short\x00\x00\x00\x00\x00\x00\x00" {
		t.Errorf("the file arrived as %q", b)
	}
}

// A name is printed with its control characters, and whatever is not
// text, spelt out.
func TestNamesAreShownWithControlCharactersSpeltOut(t *testing.T) {
	for name, want := range map[string]string{
		"plain name.txt":        "plain name.txt",
		"naïve café":            "naïve café",
		"two\nlines":            `two\nlines`,
		"\x1b[2J\x1b[31mred":    `\x1b[2J\x1b[31mred`,
		"bell\a tab\t nul\x00":  `bell\a tab\t nul\x00`,
		"bad\xffbyte":           `bad\xffbyte`,
		"right\u202eto left":    `right\u202eto left`,
		`back\slash "quoted"`:   `back\\slash "quoted"`,
		"carriage\rreturn\x7f.": `carriage\rreturn\x7f.`,
	} {
		if got := Shown(name); got != want {
			t.Errorf("Shown(%q) = %s, want %s", name, got, want)
		}
	}
}

// Folders deeper than an archive goes are left out, and said, and the
// archive can still be read.
func TestAFolderTooDeepIsLeftOut(t *testing.T) {
	src := t.TempDir()
	deep := src
	for range MaxDepth + 5 {
		deep = filepath.Join(deep, "d")
	}
	// The path is longer than the system takes in one piece.
	at := src
	for range MaxDepth + 5 {
		at = filepath.Join(at, "d")
		if err := os.Mkdir(at, 0o755); err != nil {
			t.Skipf("cannot make a folder so deep: %v", err)
		}
	}
	data, end := write(t, func(a *Writer) {
		if err := a.Tree(PartProject, src, Tree{}); err != nil {
			t.Fatal(err)
		}
	})
	if len(end.LeftOut) != 1 || end.LeftOut[0].Why != WhyDeep {
		t.Fatalf("left out: %+v", end.LeftOut)
	}
	if c, err := Inspect(bytes.NewReader(data)); err != nil || c.Folders[PartProject] != MaxDepth-1 {
		t.Errorf("the archive holds %d folders (%v), want %d", c.Folders[PartProject], err, MaxDepth-1)
	}
}

// A file that holds a secret granted to the agent is written all the same,
// and noted by the secret's name, never its value: wherever in the file
// the secret lies, across whatever joins the file is read in, and in the
// small records too. A secret too short to be found but by chance is not
// looked for.
func TestAFileThatHoldsAGrantedSecretIsNoted(t *testing.T) {
	const token = "tok_search_0123456789abcdef"
	secrets := []Secret{{"the token search-api", token}, {"the variable PIN", "1234"}, {"the gh login", "gho_another_secret_value"}}
	src := t.TempDir()
	put(t, filepath.Join(src, "clean.txt"), strings.Repeat("nothing to see here\n", 1000), 0o644)
	put(t, filepath.Join(src, "env"), "API_KEY="+token+"\n", 0o600)
	put(t, filepath.Join(src, "pin.txt"), "the pin is 1234\n", 0o644)
	put(t, filepath.Join(src, "half.txt"), token[:len(token)-1], 0o644)
	// Just before, across and after each join of a large file read in
	// pieces of 256 kB.
	for i, at := range []int{0, 256<<10 - len(token), 256<<10 - 5, 256<<10 - 1, 256 << 10, 512<<10 - 13, 700000} {
		body := bytes.Repeat([]byte{'x'}, 800000)
		copy(body[at:], token)
		put(t, filepath.Join(src, "large", string(rune('a'+i))), string(body), 0o644)
	}
	put(t, filepath.Join(src, "two.txt"), "gho_another_secret_value and "+token, 0o644)
	var end End
	data, _ := write(t, func(a *Writer) {
		a.Secrets = secrets
		a.Bytes(PartBridge+"/"+BridgeState, []byte(`{"held":"`+token+`"}`), time.Now())
		a.Bytes(PartBridge+"/"+BridgeRequests, []byte(`{"summary":"clean"}`), time.Now())
		if err := a.Tree(PartProject, src, Tree{}); err != nil {
			t.Fatal(err)
		}
		end = a.End()
	})
	got := map[string]string{}
	for _, n := range end.Notes {
		got[n.Part+"/"+n.Path] = n.Why
	}
	want := map[string]string{"bridge/bridge-state.json": "it holds the token search-api", "project/env": "it holds the token search-api",
		"project/two.txt": "it holds the token search-api"}
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		want["project/large/"+name] = "it holds the token search-api"
	}
	for path, why := range want {
		if got[path] != why {
			t.Errorf("%s: noted as %q, want %q", path, got[path], why)
		}
	}
	if len(got) != len(want) {
		t.Errorf("noted: %v", got)
	}
	for _, n := range end.Notes {
		if strings.Contains(n.Why, token) || strings.Contains(n.Path, token) {
			t.Errorf("a note shows the secret itself: %+v", n)
		}
	}
	// The files travel whole.
	dst := t.TempDir()
	if err := Unpack(bytes.NewReader(data), Targets{Project: dst}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "env")); string(b) != "API_KEY="+token+"\n" {
		t.Errorf("the file arrived as %q", b)
	}
}

// The files that the agent put by for its owner stay as open as it left
// them, since the bridge takes them with an account of its own; those of
// the project get what the importer's mask leaves of their modes.
func TestTheOutboxStaysAsOpenAsItWas(t *testing.T) {
	src := t.TempDir()
	put(t, filepath.Join(src, "sub", "report.txt"), "for the owner\n", 0o644)
	put(t, filepath.Join(src, "odd.txt"), "odd\n", 0o477)
	os.Chmod(filepath.Join(src, "sub"), 0o755)
	data, _ := write(t, func(a *Writer) {
		for _, part := range []string{PartOutbox, PartProject} {
			if err := a.Tree(part, src, Tree{}); err != nil {
				t.Fatal(err)
			}
		}
	})
	was := umask
	umask = func() uint32 { return 0o077 }
	defer func() { umask = was }()
	outbox, project := t.TempDir(), t.TempDir()
	if err := Unpack(bytes.NewReader(data), Targets{Outbox: outbox, Project: project}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{
		filepath.Join(outbox, "sub"): 0o755, filepath.Join(outbox, "sub", "report.txt"): 0o644, filepath.Join(outbox, "odd.txt"): 0o444,
		filepath.Join(project, "sub"): 0o700, filepath.Join(project, "sub", "report.txt"): 0o600, filepath.Join(project, "odd.txt"): 0o400,
	} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s has the mode %v, want %v (%v)", path, fi.Mode().Perm(), want, err)
		}
	}
}
