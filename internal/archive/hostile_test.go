package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// An archive may have lain for days where anyone could change it, and it is
// read before its seal can be tried. These tests give a reader archives
// that no export wrote, made here entry by entry, and check that each is
// refused before anything is written, or that what is written cannot do
// harm.

// raw is one entry of an archive made by hand.
type raw struct {
	name string
	kind byte
	mode int64
	body string
	link string
}

func dir(name string) raw        { return raw{name: name, kind: tar.TypeDir, mode: 0o755} }
func file(name, body string) raw { return raw{name: name, kind: tar.TypeReg, mode: 0o644, body: body} }
func symlink(name, to string) raw {
	return raw{name: name, kind: tar.TypeSymlink, mode: 0o777, link: to}
}
func (r raw) withMode(m int64) raw { r.mode = m; return r }
func (r raw) withKind(k byte) raw  { r.kind = k; return r }
func ending() raw                  { return file(EndName, `{"complete": true}`) }
func opening(m Manifest) raw       { b, _ := json.Marshal(m); return file(ManifestName, string(b)) }
func whole(entries ...raw) []raw {
	return append(append([]raw{opening(formatted())}, entries...), ending())
}
func formatted() Manifest                 { m := manifest(); m.Format = Format; return m }
func build(t *testing.T, e ...raw) []byte { t.Helper(); return compress(t, tarOf(t, e...)) }

// tarOf writes the entries as a tar archive, in the order given.
func tarOf(t *testing.T, entries ...raw) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: e.mode, Size: int64(len(e.body)), Linkname: e.link,
			ModTime: time.Unix(1_700_000_000, 0), Format: tar.FormatPAX}
		if e.kind == tar.TypeChar || e.kind == tar.TypeBlock {
			h.Devmajor, h.Devminor = 1, 3
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatalf("%s: %v", e.name, err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatalf("%s: %v", e.name, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// compress makes a file of a tar archive, with something in the form of a
// seal after it.
func compress(t *testing.T, b []byte) []byte {
	t.Helper()
	return append(member(t, b), member(t, []byte("seal "+aSeal+"\n"))...)
}

// member is one compressed part of a gzip file, of which it may have many.
func member(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.Write(b)
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// refused checks that an archive is refused by both readings, for a reason
// that holds want, and that the second reading wrote nothing anywhere.
func refused(t *testing.T, what string, data []byte, want string) {
	t.Helper()
	if _, err := Inspect(bytes.NewReader(data)); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: inspecting it gave %v, want a refusal with %q", what, err, want)
	}
	// The folders lie in one of their own, with a file beside them that a
	// path climbing out of them would reach.
	top := t.TempDir()
	guard := filepath.Join(top, "guard.txt")
	os.WriteFile(guard, []byte("untouched"), 0o600)
	targets := Targets{}
	for _, p := range []*string{&targets.Project, &targets.Outbox, &targets.Inbox, &targets.OpenCode} {
		*p = filepath.Join(top, "into", filepath.Base(t.TempDir()))
		os.MkdirAll(*p, 0o755)
	}
	if err := Unpack(bytes.NewReader(data), targets); !errors.Is(err, ErrRefused) {
		t.Errorf("%s: unpacking it gave %v, want a refusal", what, err)
	}
	if b, _ := os.ReadFile(guard); string(b) != "untouched" {
		t.Errorf("%s: unpacking it changed a file outside the folders", what)
	}
	entries, _ := os.ReadDir(top)
	if len(entries) != 2 {
		t.Errorf("%s: unpacking it made something outside the folders: %v", what, entries)
	}
}

// Every path in an archive lies beneath the part it is in: none climbs out
// of it, begins at the top of the machine, or is in no part at all.
func TestNoPathLeavesItsPart(t *testing.T) {
	for _, name := range []string{
		"project/../evil", "project/a/../../evil", "project/..", "/etc/evil", "../evil", "project//evil", "project/./evil",
		"project/a/./b", "evil.txt", "extra/evil", "project", "outbox/../project/evil", "project/" + strings.Repeat("n", 256),
	} {
		entries := whole(dir("project/"), dir("project/a/"), file(name, "evil"))
		refused(t, name, build(t, entries...), "")
	}
	deep := "project/" + strings.Repeat("d/", MaxDepth) + "x"
	refused(t, "a path deeper than an export goes", build(t, whole(dir("project/"), file(deep, "x"))...), "deeper in folders")
	// A path that is fine in one part is not a way into another.
	refused(t, "a file of the bridge's in the project's place",
		build(t, whole(file("bridge/../project/x", "{}"))...), "")
}

// A link in an archive is made as a link and never followed: a file that
// the archive places beyond one is refused, and nothing reaches what the
// link leads to.
func TestNoLinkIsFollowedWhileUnpacking(t *testing.T) {
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "victim"), []byte("untouched"), 0o600)
	for _, entries := range [][]raw{
		{dir("project/"), symlink("project/l", outside), file("project/l/planted", "evil")},
		{dir("project/"), symlink("project/l", outside), dir("project/l/"), file("project/l/planted", "evil")},
		{dir("project/"), symlink("project/victim", filepath.Join(outside, "victim")), file("project/victim", "evil")},
		{dir("project/"), dir("project/d/"), symlink("project/d/l", ".."), file("project/d/l/planted", "evil")},
	} {
		refused(t, entries[len(entries)-1].name, build(t, whole(entries...)...), "")
		if b, _ := os.ReadFile(filepath.Join(outside, "victim")); string(b) != "untouched" {
			t.Fatal("a file outside was written through a link")
		}
		if left, _ := os.ReadDir(outside); len(left) != 1 {
			t.Fatalf("something was made outside through a link: %v", left)
		}
	}
	for what, to := range map[string]string{"nowhere": "", "further than a path goes": strings.Repeat("x/", unix.PathMax)} {
		refused(t, "a link that leads "+what, build(t, whole(dir("project/"), symlink("project/l", to))...), "leads nowhere a link can")
	}
	// A link by itself is made as it is, wherever it leads, and is harmless.
	dst := t.TempDir()
	data := build(t, whole(dir("project/"), symlink("project/out", outside), symlink("project/up", "../.."))...)
	if err := Unpack(bytes.NewReader(data), Targets{Project: dst}); err != nil {
		t.Fatal(err)
	}
	if to, _ := os.Readlink(filepath.Join(dst, "out")); to != outside {
		t.Errorf("the link leads to %q", to)
	}
}

// A link already in the folder an archive is unpacked into is not followed
// either: the folder must be empty, and a name is never opened through a
// link.
func TestAFolderThatIsNotEmptyIsLeftAlone(t *testing.T) {
	outside, dst := t.TempDir(), t.TempDir()
	os.Symlink(outside, filepath.Join(dst, "d"))
	data := build(t, whole(dir("project/"), dir("project/d/"), file("project/d/x", "x"))...)
	err := Unpack(bytes.NewReader(data), Targets{Project: dst})
	if err == nil || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "is not empty") {
		t.Fatalf("unpacking into a folder that holds a link gave %v", err)
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Fatalf("a file went through the link: %v", left)
	}
	// Were the link put there after the folder was found empty, the name is
	// still not opened through it.
	u := &unpacker{root: -1}
	fd, err := unix.Open(dst, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	u.root = fd
	defer u.close()
	if err := u.put(Entry{Part: PartProject, Rel: "d", Kind: tar.TypeDir, Mode: 0o755}, nil); err == nil {
		t.Error("a folder was made where a link stood")
	}
	if err := u.put(Entry{Part: PartProject, Rel: "d", Kind: tar.TypeReg, Mode: 0o644}, strings.NewReader("")); err == nil {
		t.Error("a file was written where a link stood")
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Fatalf("something went through the link: %v", left)
	}
}

// Nothing but plain files, folders and links is ever made: an archive that
// holds a device, a pipe or a hard link is refused.
func TestNoDeviceOrPipeIsMade(t *testing.T) {
	for name, kind := range map[string]byte{"a device": tar.TypeChar, "a block device": tar.TypeBlock, "a pipe": tar.TypeFifo,
		"a hard link": tar.TypeLink, "a thing unknown": 'Z'} {
		e := file("project/thing", "").withKind(kind)
		if kind == tar.TypeLink {
			e.link = "project/other"
		}
		refused(t, name, build(t, whole(dir("project/"), file("project/other", "x"), e)...), "never writes")
	}
}

// No mode is kept that gives more than the owner has: the bits that let a
// program run as another account, and what the group and others may do
// beyond the owner, are dropped.
func TestNoModeGivesMoreThanTheOwnerHas(t *testing.T) {
	dst := t.TempDir()
	data := build(t, whole(dir("project/"),
		file("project/a-setuid", "x").withMode(0o4755), file("project/b-setgid", "x").withMode(0o2755),
		file("project/c-everyone", "x").withMode(0o666), file("project/d-others-more", "x").withMode(0o457),
		file("project/e-private", "x").withMode(0o600), file("project/f-none", "x").withMode(0o000),
		dir("project/g-sticky/").withMode(0o1777), file("project/g-sticky/in", "x").withMode(0o7777),
		dir("project/h-setgid/").withMode(0o2775), dir("project/i-read-only/").withMode(0o555),
		file("project/i-read-only/in", "x"))...)
	if err := Unpack(bytes.NewReader(data), Targets{Project: dst}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{"a-setuid": 0o755, "b-setgid": 0o755, "c-everyone": 0o644, "d-others-more": 0o444,
		"e-private": 0o600, "f-none": 0, "g-sticky": os.ModeDir | 0o755, "g-sticky/in": 0o755, "h-setgid": os.ModeDir | 0o755,
		"i-read-only": os.ModeDir | 0o555} {
		fi, err := os.Lstat(filepath.Join(dst, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != want {
			t.Errorf("%s was made with the mode %v, want %v", name, fi.Mode(), want)
		}
	}
	os.Chmod(filepath.Join(dst, "i-read-only"), 0o755) // so that the test can clear it
}

// A folder's names come in order, each folder before what it holds: an
// archive that names a path twice, a file before its folder, or a folder
// after it was done, is refused, so that nothing unpacked replaces what was
// unpacked before it.
func TestEachPathComesOnceAndInItsPlace(t *testing.T) {
	for what, entries := range map[string][]raw{
		"a file twice":             {dir("project/"), file("project/x", "1"), file("project/x", "2")},
		"a file, then a folder":    {dir("project/"), file("project/x", "1"), dir("project/x/")},
		"a folder twice":           {dir("project/"), dir("project/d/"), dir("project/d/")},
		"a folder again later":     {dir("project/"), dir("project/a/"), dir("project/b/"), file("project/a/x", "x")},
		"a file before its folder": {dir("project/"), file("project/d/x", "x"), dir("project/d/")},
		"names out of order":       {dir("project/"), file("project/b", "x"), file("project/a", "x")},
		"no folder of its own":     {file("project/x", "x")},
		"the folder itself twice":  {dir("project/"), file("project/x", "x"), dir("project/")},
		"a part taken up again":    {dir("project/"), file("project/x", "x"), dir("outbox/"), file("project/y", "y")},
		"a database twice":         {file("opencode/opencode.db", "1"), file("opencode/opencode.db", "2")},
	} {
		refused(t, what, build(t, whole(entries...)...), "")
	}
}

// The parts that hold a few files of known names hold nothing else: no
// program for OpenCode's interface, no file beside the database, nothing
// in a folder.
func TestAPartHoldsOnlyWhatItShould(t *testing.T) {
	for _, e := range []raw{
		file("terminal/plugins/evil/tui.js", "evil()"), file("terminal/evil.js", "evil()"), dir("terminal/plugins/"),
		file("opencode/evil.so", "x"), file("opencode/sub/opencode.db", "x"), symlink("opencode/opencode.db", "/etc/passwd"),
		file("bridge/evil", "x"), symlink("bridge/bridge-state.json", "/etc/passwd"),
		file("inbox/.hidden", "x"), file("inbox/a/b", "x"), file("inbox/-rf", "x"), symlink("inbox/11112222-x", "/etc/passwd"),
		file("inbox/new\nline", "x"), dir("inbox/"),
		file("bridge/bridge-state.json", strings.Repeat("x", MaxSmall+1)),
	} {
		refused(t, e.name, build(t, whole(e)...), "")
	}
}

// An archive that was cut short, at any point, is refused, and so is one
// with anything after its end.
func TestAnArchiveCutShortIsRefused(t *testing.T) {
	src := t.TempDir()
	for i, name := range []string{"a.txt", "b.txt", "sub/c.txt", "sub/d.txt"} {
		put(t, filepath.Join(src, name), strings.Repeat(string(rune('a'+i)), 3000), 0o644)
	}
	data, _ := write(t, func(a *Writer) {
		a.Bytes(PartBridge+"/"+BridgeState, []byte(`{"pending":{}}`), time.Now())
		if err := a.Tree(PartProject, src, Tree{}); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := Inspect(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, 1, 9, 10, 20, len(data) / 4, len(data) / 2, len(data) - 100, len(data) - 9, len(data) - 8, len(data) - 1} {
		if _, err := Inspect(bytes.NewReader(data[:n])); !errors.Is(err, ErrRefused) {
			t.Errorf("an archive cut to %d of %d bytes: %v", n, len(data), err)
		}
	}
	// Cut between two entries, and closed as a whole archive: there is no
	// end to say that it is whole.
	entries := []raw{opening(formatted()), dir("project/"), file("project/a.txt", "a")}
	refused(t, "an archive with no end", build(t, entries...), "it has no end")
	refused(t, "an end that does not say it is whole", build(t, append(entries, file(EndName, `{"complete": false}`))...), "whole")
	refused(t, "an entry after the end", build(t, append(whole(dir("project/")), file("project/late", "x"))...), "after its end")
	whole := build(t, whole(dir("project/"))...)
	refused(t, "bytes after the archive", append(bytes.Clone(whole), "more"...), "follows its seal")
	refused(t, "a second archive after the first", append(bytes.Clone(whole), whole...), "follows its seal")
	inner := tarOf(t, append([]raw{opening(formatted()), dir("project/")}, ending())...)
	refused(t, "data after the tar's end", compress(t, append(bytes.Clone(inner), "more"...)), "follows its end")
	refused(t, "padding without end after the tar's end", compress(t, append(bytes.Clone(inner), make([]byte, 2<<20)...)), "follows its end")
	// The padding that other programs put after a tar archive is taken.
	if _, err := Inspect(bytes.NewReader(compress(t, append(bytes.Clone(inner), make([]byte, 10240)...)))); err != nil {
		t.Errorf("an archive padded as tar pads: %v", err)
	}
	// One byte changed in the middle.
	damaged := bytes.Clone(data)
	damaged[len(damaged)/2] ^= 0x55
	if _, err := Inspect(bytes.NewReader(damaged)); !errors.Is(err, ErrRefused) {
		t.Errorf("a damaged archive: %v", err)
	}
	refused(t, "a file that is no archive", []byte("just some words, long enough to be read as a heading"), "not a file that an export wrote")
}

// An archive of a later form, of a kind of agent or with a part that this
// release does not know, is refused, with what to do; and so is one that
// does not begin by saying what it is.
func TestWhatThisReleaseDoesNotKnowIsRefused(t *testing.T) {
	later := formatted()
	later.Format, later.MadeBy = Format+1, "9.9.9"
	refused(t, "a later form", build(t, opening(later), ending()), "of a later release (9.9.9)")
	none := formatted()
	none.Format = 0
	refused(t, "no form", build(t, opening(none), ending()), "what form")
	kind := formatted()
	kind.Kind = "something-else"
	refused(t, "another kind of agent", build(t, opening(kind), ending()), `the kind "something-else", which this release does not know`)
	part := formatted()
	part.Parts = append(part.Parts, "claude")
	refused(t, "a part unknown", build(t, opening(part), dir("claude/"), ending()), `a part called "claude", which this release does not know`)
	fewer := formatted()
	fewer.Parts = []string{PartProject}
	refused(t, "a part the manifest does not name", build(t, opening(fewer), dir("outbox/"), ending()), "in no part that it names")
	refused(t, "no manifest", build(t, dir("project/"), ending()), "does not begin by saying what it is")
	refused(t, "a manifest that is no JSON", build(t, file(ManifestName, "{"), ending()), "cannot be read")
	refused(t, "a manifest too large", build(t, file(ManifestName, `{"format":1,"kind":"opencode","x":"`+strings.Repeat("x", MaxManifest)+`"}`), ending()), "larger than")
	// A manifest with more than this release reads is taken: a later
	// release may say more in the same form.
	more := build(t, file(ManifestName, `{"format":1,"kind":"opencode","parts":["project"],"something_new":true,"agent":{"name":"helper"}}`), dir("project/"), ending())
	if c, err := Inspect(bytes.NewReader(more)); err != nil || c.Manifest.Agent.Name != "helper" {
		t.Errorf("a manifest that says more: %v", err)
	}
}

// What an archive says of sizes is what a reader counts, so that its owner
// can be told how much it will write before any of it is written.
func TestSizesAreCountedBeforeAnythingIsWritten(t *testing.T) {
	data := build(t, whole(file("opencode/opencode.db", strings.Repeat("d", 5000)), file("inbox/11112222-a.txt", "abc"),
		dir("project/"), file("project/a", strings.Repeat("a", 100)), dir("project/d/"), file("project/d/b", strings.Repeat("b", 20)))...)
	c, err := Inspect(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Count{PartOpenCode: {1, 5000}, PartInbox: {1, 3}, PartProject: {2, 120}}
	for part, w := range want {
		if c.Parts[part] != w {
			t.Errorf("%s: counted %+v, want %+v", part, c.Parts[part], w)
		}
	}
	// Parts with no folder named are left in the archive.
	dst := t.TempDir()
	if err := Unpack(bytes.NewReader(data), Targets{Project: dst}); err != nil {
		t.Fatal(err)
	}
	if got := listing(t, dst); len(got) != 3 {
		t.Errorf("unpacked %v", got)
	}
}

// The database and the inbox's files are written under their own names,
// in the place of what an earlier, unfinished import left, and never
// through a link left in a file's place.
func TestTheDatabaseReplacesWhatAnEarlierImportLeft(t *testing.T) {
	oc, in, outside := t.TempDir(), t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "victim")
	os.WriteFile(victim, []byte("untouched"), 0o600)
	os.WriteFile(filepath.Join(oc, "opencode.db"), []byte("half-written"), 0o600)
	os.Symlink(victim, filepath.Join(oc, "opencode.db-wal"))
	os.Symlink(victim, filepath.Join(in, "11112222-a.txt"))
	data := build(t, whole(file("opencode/opencode.db", "whole"), file("opencode/opencode.db-wal", "wal"), file("inbox/11112222-a.txt", "sent"))...)
	if err := Unpack(bytes.NewReader(data), Targets{OpenCode: oc, Inbox: in}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "untouched" {
		t.Fatalf("a file was written through a link: %q", b)
	}
	for path, want := range map[string]string{filepath.Join(oc, "opencode.db"): "whole", filepath.Join(oc, "opencode.db-wal"): "wal", filepath.Join(in, "11112222-a.txt"): "sent"} {
		fi, err := os.Lstat(path)
		if b, _ := os.ReadFile(path); err != nil || !fi.Mode().IsRegular() || string(b) != want {
			t.Errorf("%s holds %q (%v), want %q in a plain file", path, b, err, want)
		}
	}
	if fi, _ := os.Stat(filepath.Join(oc, "opencode.db")); fi.Mode().Perm() != 0o600 {
		t.Errorf("the database's mode is %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Join(in, "11112222-a.txt")); fi.Mode().Perm() != 0o644 {
		t.Errorf("the inbox file's mode is %v", fi.Mode().Perm())
	}
}

// An entry may not say that it holds more than follows it, as a file with
// holes does in GNU's form, nor may the sizes together run over: the owner
// is told how much an archive holds, and the room for it is looked for,
// before any of it is written.
func TestAnEntryCannotHideHowMuchItHolds(t *testing.T) {
	// Tar ends with two blocks of nothing, which are left off here so that
	// more can follow.
	start := tarOf(t, opening(formatted()), dir("project/"))
	start = start[:len(start)-1024]
	hollow := func(size string) []byte {
		b := append(bytes.Clone(start), holes("project/hollow", size)...)
		return compress(t, append(b, tarOf(t, ending())...))
	}
	refused(t, "a file with holes", hollow("33554432"), `it says "GNU.sparse.`)
	refused(t, "a file with more holes than any disk", hollow("4611686018427387904"), `it says "GNU.sparse.`)
	extra := formatted()
	b, _ := json.Marshal(extra)
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	w.WriteHeader(&tar.Header{Name: ManifestName, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(b)), Format: tar.FormatPAX})
	w.Write(b)
	w.WriteHeader(&tar.Header{Name: "project/", Typeflag: tar.TypeDir, Mode: 0o755, Format: tar.FormatPAX, PAXRecords: map[string]string{"SCHILY.xattr.user.x": "y"}})
	w.Close()
	refused(t, "an entry that says more of itself", compress(t, buf.Bytes()), `it says "SCHILY.xattr.user.x"`)
	// Sizes that only together are more than any disk holds.
	s := &scanner{m: formatted(), trees: map[string]*tree{}, seen: map[string]bool{}, done: map[string]bool{}}
	if _, err := s.entry(&tar.Header{Name: "project/", Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	var err error
	for _, name := range []string{"project/a", "project/b", "project/c"} {
		if err == nil {
			_, err = s.entry(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: 1 << 59})
		}
	}
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "more than any disk") {
		t.Errorf("three files of 2^59 bytes: %v", err)
	}
}

// holes is a tar entry for a file with holes, in GNU's form 1.0: its
// heading gives its size, and it holds no byte of data. Go's own writer
// does not make one, so it is put together here.
func holes(name, size string) []byte {
	block := func(name string, kind byte, length int) []byte {
		b := make([]byte, 512)
		copy(b, name)
		copy(b[100:], "0000644\x00")
		copy(b[108:], "0000000\x00")
		copy(b[116:], "0000000\x00")
		copy(b[124:], fmt.Sprintf("%011o\x00", length))
		copy(b[136:], "00000000000\x00")
		copy(b[148:], "        ")
		b[156] = kind
		copy(b[257:], "ustar\x0000")
		sum := 0
		for _, c := range b {
			sum += int(c)
		}
		copy(b[148:], fmt.Sprintf("%06o\x00 ", sum))
		return b
	}
	var records strings.Builder
	for _, kv := range [][2]string{{"GNU.sparse.major", "1"}, {"GNU.sparse.minor", "0"}, {"GNU.sparse.name", name}, {"GNU.sparse.realsize", size}} {
		body := " " + kv[0] + "=" + kv[1] + "\n"
		n := len(body) + 2
		for len(fmt.Sprint(n))+len(body) != n {
			n = len(fmt.Sprint(n)) + len(body)
		}
		fmt.Fprintf(&records, "%d%s", n, body)
	}
	pad := func(b []byte) []byte { return append(b, make([]byte, (512-len(b)%512)%512)...) }
	out := append(block("pax", tar.TypeXHeader, records.Len()), pad([]byte(records.String()))...)
	return append(append(out, block("hollow", tar.TypeReg, 512)...), pad([]byte("0\n"))...)
}
