package archive

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// An archive is read twice: once through, with Inspect, which writes
// nothing and refuses whatever an export would not have written, so that
// its owner can be shown what it holds before anything is made; and once
// with Unpack, which writes its parts. Both go through scan, so that what
// is unpacked has passed every check that the first reading made.

// Entry is one entry of a part, checked.
type Entry struct {
	Part string
	// Rel is the entry's path in its part, and "" for the part's own
	// folder.
	Rel  string
	Kind byte // tar.TypeReg, tar.TypeDir or tar.TypeSymlink
	Mode uint32
	Size int64
	At   time.Time
	// Link is where a link leads, as it was written.
	Link string
}

// tree is how far a part that is a folder has been read: the folders that
// are open, innermost last, and the last name read in each. An export
// writes a folder's names in order, each folder before what it holds, so a
// reader that holds it to that order meets no name twice and no file
// before its folder.
type tree struct {
	open []string
	last []string
}

// place checks that an entry of a tree comes where an export would have
// written it.
func (t *tree) place(rel string, dir bool) error {
	parent, base := path.Dir(rel), path.Base(rel)
	if parent == "." {
		parent = ""
	}
	for len(t.open) > 0 && t.open[len(t.open)-1] != parent {
		t.open, t.last = t.open[:len(t.open)-1], t.last[:len(t.last)-1]
	}
	if len(t.open) == 0 {
		return refuse("it holds %q before the folder that it lies in, or after that folder was done", rel)
	}
	if top := len(t.last) - 1; base <= t.last[top] {
		return refuse("it holds %q twice, or out of its order", rel)
	} else {
		t.last[top] = base
	}
	if dir {
		t.open, t.last = append(t.open, rel), append(t.last, "")
	}
	return nil
}

// scanner checks an archive's entries as they come.
type scanner struct {
	m     Manifest
	trees map[string]*tree
	// seen are the files met in the parts that are not trees, and done the
	// parts that have ended: a part's entries come together.
	seen map[string]bool
	done map[string]bool
	now  string
	// total is what the files met so far hold together.
	total int64
}

// what names the kind of an entry that an export never writes.
func what(kind byte) string {
	switch kind {
	case tar.TypeLink:
		return "a hard link"
	case tar.TypeChar, tar.TypeBlock:
		return "a device"
	case tar.TypeFifo:
		return "a pipe"
	}
	return fmt.Sprintf("an entry of the kind %q", string(kind))
}

// entry checks one entry's heading.
func (s *scanner) entry(h *tar.Header) (Entry, error) {
	e := Entry{Kind: h.Typeflag, Mode: uint32(h.Mode) & 0o7777, Size: h.Size, At: h.ModTime, Link: h.Linkname}
	name := h.Name
	if e.Kind != tar.TypeReg && e.Kind != tar.TypeDir && e.Kind != tar.TypeSymlink {
		return e, refuse("it holds %s, %q, which an export never writes", what(h.Typeflag), name)
	}
	if strings.ContainsRune(name, 0) || len(name) > 64<<10 {
		return e, refuse("it holds a name that no file can have")
	}
	// An export says no more of an entry than these. Another record could
	// have the entry stand for more than it holds, as a file with holes
	// does, whose size is not that of what follows it.
	for k := range h.PAXRecords {
		if k != "path" && k != "linkpath" && k != "size" && k != "mtime" {
			return e, refuse("it says %q of %q, which an export never does", k, name)
		}
	}
	part, rel, in := strings.Cut(name, "/")
	isTree, ok := known[part]
	if !in || !ok || !s.m.Has(part) {
		return e, refuse("it holds %q, which is in no part that it names", name)
	}
	if s.done[part] {
		return e, refuse("it holds %q after its part %q was done", name, part)
	}
	if s.now != part {
		if s.now != "" {
			s.done[s.now] = true
		}
		s.now = part
	}
	if e.Kind == tar.TypeDir {
		rel = strings.TrimSuffix(rel, "/")
	}
	e.Part, e.Rel = part, rel
	if e.Size < 0 || e.Kind != tar.TypeReg && e.Size != 0 {
		return e, refuse("it gives %q a size that it cannot have", name)
	}
	if s.total += e.Size; e.Size > MaxTotal || s.total > MaxTotal {
		return e, refuse("its files hold more than any disk does")
	}
	if !isTree {
		return e, s.plain(e)
	}
	t := s.trees[part]
	if t == nil {
		// A tree begins with its own folder.
		if rel != "" || e.Kind != tar.TypeDir {
			return e, refuse("its part %q does not begin with the folder itself", part)
		}
		s.trees[part] = &tree{open: []string{""}, last: []string{""}}
		return e, nil
	}
	parts := strings.Split(rel, "/")
	if len(parts) > MaxDepth {
		return e, refuse("it holds %q, which lies deeper in folders than an export goes", name)
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || len(p) > 255 {
			return e, refuse("it holds %q, which is not a path beneath its part", name)
		}
	}
	if e.Kind == tar.TypeSymlink && (e.Link == "" || len(e.Link) >= unix.PathMax || strings.ContainsRune(e.Link, 0)) {
		return e, refuse("it holds the link %q, which leads nowhere a link can", name)
	}
	return e, t.place(rel, e.Kind == tar.TypeDir)
}

// plain checks an entry of a part that holds a few plain files of known
// names.
func (s *scanner) plain(e Entry) error {
	name := e.Part + "/" + e.Rel
	ok := false
	switch e.Part {
	case PartBridge:
		ok = e.Rel == BridgeState || e.Rel == BridgeRequests
	case PartOpenCode:
		ok = slices.Contains(Database, e.Rel)
	case PartTerminal:
		ok = e.Rel == Preferences
	case PartInbox:
		ok = inboxName(e.Rel)
	}
	switch {
	case e.Kind != tar.TypeReg || !ok:
		return refuse("it holds %q, which its part %q does not hold", name, e.Part)
	case s.seen[name]:
		return refuse("it holds %q twice", name)
	case (e.Part == PartBridge || e.Part == PartTerminal) && e.Size > MaxSmall:
		return refuse("it holds %q, which is too large to be what it says", name)
	}
	s.seen[name] = true
	return nil
}

// padding is what may follow the end of a tar archive: zero bytes, and not
// many of them. Anything else is refused.
type padding struct{ left int }

func (z *padding) Write(p []byte) (int, error) {
	if z.left -= len(p); z.left < 0 {
		return 0, refuse("something follows its end")
	}
	for _, b := range p {
		if b != 0 {
			return 0, refuse("something follows its end")
		}
	}
	return len(p), nil
}

// small reads a small entry whole.
func small(body io.Reader, limit int64, name string) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, refuse("it is damaged: %v", err)
	}
	if int64(len(b)) > limit {
		return nil, refuse("its %s is larger than %d bytes", name, limit)
	}
	return b, nil
}

// read is what scan found beside the parts: the first and the last entry,
// the digest of the archive, and its seal, which nobody has yet tried.
type read struct {
	manifest  Manifest
	end       End
	sum, seal string
}

// scan reads an archive from its beginning to its end. It refuses one that
// does not begin with a manifest this release can read, that holds
// anything an export does not write, that is damaged, that was cut short,
// or that has anything but its seal after its end. Each entry of a part is
// given to visit, with its contents ready to read.
func scan(r io.Reader, visit func(e Entry, body io.Reader) error) (*read, error) {
	raw := bufio.NewReaderSize(r, 1<<20)
	file := newExact(raw)
	gz, err := gzip.NewReader(file)
	if err != nil {
		return nil, refuse("it is not a file that an export wrote (%v)", err)
	}
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	damaged := func(err error) error {
		if errors.Is(err, ErrRefused) {
			return err
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return refuse("it was cut short")
		}
		return refuse("it is damaged: %v", err)
	}
	h, err := tr.Next()
	if err != nil {
		return nil, damaged(err)
	}
	if h.Name != ManifestName || h.Typeflag != tar.TypeReg {
		return nil, refuse("it does not begin by saying what it is, as an export's does")
	}
	b, err := small(tr, MaxManifest, "manifest")
	if err != nil {
		return nil, err
	}
	s := &scanner{trees: map[string]*tree{}, seen: map[string]bool{}, done: map[string]bool{}}
	if err := json.Unmarshal(b, &s.m); err != nil {
		return nil, refuse("its manifest cannot be read: %v", err)
	}
	if err := s.m.check(); err != nil {
		return nil, err
	}
	var end *End
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, damaged(err)
		}
		if end != nil {
			return nil, refuse("it holds %q after its end", h.Name)
		}
		if h.Name == EndName && h.Typeflag == tar.TypeReg {
			b, err := small(tr, MaxEnd, "end")
			if err != nil {
				return nil, err
			}
			end = &End{}
			if err := json.Unmarshal(b, end); err != nil || !end.Complete {
				return nil, refuse("its end does not say that it is whole")
			}
			continue
		}
		e, err := s.entry(h)
		if err != nil {
			return nil, err
		}
		if err := visit(e, tr); err != nil {
			// A fault in writing what was unpacked is none of the
			// archive's; any other is.
			var w errWrite
			if errors.As(err, &w) {
				return nil, w.error
			}
			return nil, damaged(err)
		}
	}
	if end == nil {
		return nil, refuse("it was cut short: it has no end")
	}
	// Reading on to the end checks the whole file against its own sum.
	if _, err := io.Copy(&padding{left: 1 << 20}, gz); err != nil {
		return nil, damaged(err)
	}
	sum := file.digest()
	seal, err := readSeal(raw)
	if err != nil {
		return nil, err
	}
	return &read{manifest: s.m, end: *end, sum: sum, seal: seal}, nil
}

// errWrite marks a fault in writing what was unpacked, which is none of
// the archive's.
type errWrite struct{ error }

func (e errWrite) Unwrap() error { return e.error }

// Contents is what an archive says of itself and holds, found by reading
// it through without writing anything.
type Contents struct {
	Manifest Manifest
	End      End
	// Sum is the SHA-256 of the archive without its seal, and Seal the seal
	// that follows it. Whether the two belong together only the agent's
	// key holder can say.
	Sum, Seal string
	// BridgeState and BridgeRequests are the bridge's record, and
	// Preferences what the owner changed in OpenCode's interface; each is
	// nil if the archive does not hold it.
	BridgeState, BridgeRequests, Preferences []byte
	// Parts counts the plain files of each part, and Folders and Links its
	// folders and its links, from the entries themselves.
	Parts          map[string]Count
	Folders, Links map[string]int64
	// ProjectMode is the mode of the project's own folder, if the archive
	// holds a project.
	ProjectMode uint32
}

// Inspect reads an archive through and reports what it holds, or refuses
// it. It writes nothing.
func Inspect(r io.Reader) (*Contents, error) {
	c := &Contents{Parts: map[string]Count{}, Folders: map[string]int64{}, Links: map[string]int64{}}
	found, err := scan(r, func(e Entry, body io.Reader) error {
		switch e.Kind {
		case tar.TypeDir:
			switch {
			case e.Rel != "":
				c.Folders[e.Part]++
			case e.Part == PartProject:
				c.ProjectMode = safeMode(e.Mode)
			}
			return nil
		case tar.TypeSymlink:
			c.Links[e.Part]++
			return nil
		}
		n := c.Parts[e.Part]
		n.Files++
		n.Bytes += e.Size
		c.Parts[e.Part] = n
		var keep *[]byte
		switch {
		case e.Part == PartBridge && e.Rel == BridgeState:
			keep = &c.BridgeState
		case e.Part == PartBridge && e.Rel == BridgeRequests:
			keep = &c.BridgeRequests
		case e.Part == PartTerminal:
			keep = &c.Preferences
		default:
			return nil
		}
		b, err := small(body, MaxSmall, Shown(e.Rel))
		if b == nil && err == nil {
			b = []byte{}
		}
		*keep = b
		return err
	})
	if err != nil {
		return nil, err
	}
	c.Manifest, c.End, c.Sum, c.Seal = found.manifest, found.end, found.sum, found.seal
	return c, nil
}

// Targets says where an archive's larger parts go. An empty one is left in
// the archive.
type Targets struct {
	// Project is the folder for the agent's project, and Outbox that for
	// the files the agent put by. Each must be there and empty: nothing in
	// it is ever replaced.
	Project, Outbox string
	// Inbox is the folder for the files the owner sent, and OpenCode that
	// for OpenCode's database. A file of the same name there is replaced.
	Inbox, OpenCode string
	// Progress, if set, is told of the bytes of each file as they are
	// written.
	Progress func(bytes int64)
	// Moved, if set, says where a whole path that git wrote down in the
	// project now lies (git.go).
	Moved func(path string) string
}

// told passes on what is read through it, and tells of how much.
type told struct {
	r    io.Reader
	tell func(int64)
}

func (t told) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.tell(int64(n))
	}
	return n, err
}

// umask is the mask that the system applies to the modes of new files.
var umask = sync.OnceValue(func() uint32 {
	m := unix.Umask(0)
	unix.Umask(m)
	return uint32(m)
})

// ownersMode is a mode with no more in it than read, write and run, and for
// the group and for others no more than the owner has. Nothing with such a
// mode runs as another account or lets others do what its owner may not.
func ownersMode(mode uint32) uint32 {
	owner := mode & 0o700 >> 6
	return mode & (0o700 | owner<<3 | owner)
}

// safeMode is the mode a file or folder of the project is given when it is
// unpacked: its own, as ownersMode has it, less whatever the system's mask
// takes from every new file.
func safeMode(mode uint32) uint32 { return ownersMode(mode) &^ umask() }

// folder is a folder being filled: its place, itself, and the mode and
// time it is given once it is full.
type folder struct {
	rel  string
	fd   int
	mode uint32
	at   time.Time
}

// unpacker writes one tree beneath a folder, which it holds open: each
// name is made in the folder before it, itself opened by its own name and
// never through a link, so that nothing in the archive, and nothing put in
// a folder's place meanwhile, can lead a file out of the tree.
type unpacker struct {
	root int
	dirs []folder
	mode func(uint32) uint32 // what a mode in the archive becomes
}

func times(at time.Time) []unix.Timespec {
	if at.IsZero() || at.Unix() < 0 {
		at = time.Unix(0, 0)
	}
	ts := unix.NsecToTimespec(at.UnixNano())
	return []unix.Timespec{ts, ts}
}

// top is the innermost folder open, and the one it lies in.
func (u *unpacker) top() (in, parent int) {
	in, parent = u.root, u.root
	if n := len(u.dirs); n > 0 {
		in = u.dirs[n-1].fd
		if n > 1 {
			parent = u.dirs[n-2].fd
		}
	}
	return in, parent
}

// shut closes the innermost folder, giving it its mode and its time.
func (u *unpacker) shut() error {
	d := u.dirs[len(u.dirs)-1]
	_, parent := u.top()
	u.dirs = u.dirs[:len(u.dirs)-1]
	err := unix.Fchmod(d.fd, u.mode(d.mode))
	unix.Close(d.fd)
	if err == nil {
		// The time is a nicety, and a folder that cannot take one is left.
		unix.UtimesNanoAt(parent, path.Base(d.rel), times(d.at), unix.AT_SYMLINK_NOFOLLOW)
	}
	return err
}

func (u *unpacker) close() error {
	var first error
	for len(u.dirs) > 0 {
		if err := u.shut(); err != nil && first == nil {
			first = err
		}
	}
	if u.root >= 0 {
		// What was unpacked is on the disk before anyone is told so.
		if err := unix.Syncfs(u.root); err != nil && first == nil {
			first = err
		}
		unix.Close(u.root)
		u.root = -1
	}
	return first
}

// put writes one entry of the tree.
func (u *unpacker) put(e Entry, body io.Reader) error {
	if e.Rel == "" {
		return nil // the folder itself, which the caller made
	}
	parent, base := path.Dir(e.Rel), path.Base(e.Rel)
	if parent == "." {
		parent = ""
	}
	for len(u.dirs) > 0 && u.dirs[len(u.dirs)-1].rel != parent {
		if err := u.shut(); err != nil {
			return errWrite{fmt.Errorf("writing %s: %w", Shown(parent), err)}
		}
	}
	if parent != "" && len(u.dirs) == 0 {
		return refuse("it holds %q before the folder that it lies in", e.Rel)
	}
	in, _ := u.top()
	fail := func(err error) error { return errWrite{fmt.Errorf("writing %s: %w", Shown(e.Rel), err)} }
	switch e.Kind {
	case tar.TypeDir:
		if err := unix.Mkdirat(in, base, 0o700); err != nil {
			return fail(err)
		}
		fd, err := unix.Openat(in, base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fail(err)
		}
		u.dirs = append(u.dirs, folder{rel: e.Rel, fd: fd, mode: e.Mode, at: e.At})
	case tar.TypeSymlink:
		if err := unix.Symlinkat(e.Link, in, base); err != nil {
			return fail(err)
		}
		unix.UtimesNanoAt(in, base, times(e.At), unix.AT_SYMLINK_NOFOLLOW)
	default:
		fd, err := unix.Openat(in, base, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return fail(err)
		}
		if err := fill(fd, body, e, u.mode(e.Mode)); err != nil {
			return err
		}
		unix.UtimesNanoAt(in, base, times(e.At), unix.AT_SYMLINK_NOFOLLOW)
	}
	return nil
}

// fill writes an entry's contents into a new file, gives the file its
// mode, and closes it.
func fill(fd int, body io.Reader, e Entry, mode uint32) error {
	f := os.NewFile(uintptr(fd), e.Rel)
	n, err := io.Copy(f, io.LimitReader(body, e.Size))
	if err == nil && n != e.Size {
		err = io.ErrUnexpectedEOF
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		err = errWrite{fmt.Errorf("writing %s: %w", Shown(e.Rel), pe.Err)}
	}
	if err == nil {
		if cerr := unix.Fchmod(fd, mode); cerr != nil {
			err = errWrite{fmt.Errorf("writing %s: %w", Shown(e.Rel), cerr)}
		}
	}
	if cerr := f.Close(); err == nil && cerr != nil {
		err = errWrite{fmt.Errorf("writing %s: %w", Shown(e.Rel), cerr)}
	}
	return err
}

// openEmpty opens a folder that must be there and hold nothing.
func openEmpty(dir string) (int, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("opening %s: %w", dir, err)
	}
	dup, err := unix.Dup(fd)
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	f := os.NewFile(uintptr(dup), dir)
	names, err := f.Readdirnames(1)
	f.Close()
	if err != nil && err != io.EOF || len(names) > 0 {
		unix.Close(fd)
		return -1, fmt.Errorf("%s is not empty", dir)
	}
	return fd, nil
}

// replace writes a plain file of a known name in a folder, in the place of
// any that is there, and never through a link.
func replace(dir int, e Entry, body io.Reader, mode uint32) error {
	fail := func(err error) error { return errWrite{fmt.Errorf("writing %s: %w", Shown(e.Rel), err)} }
	if err := unix.Unlinkat(dir, e.Rel, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fail(err)
	}
	fd, err := unix.Openat(dir, e.Rel, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fail(err)
	}
	if err := fill(fd, body, e, mode); err != nil {
		return err
	}
	unix.UtimesNanoAt(dir, e.Rel, times(e.At), unix.AT_SYMLINK_NOFOLLOW)
	return nil
}

// Unpack reads an archive and writes its parts where t says, with every
// check that Inspect makes. It follows no link, makes nothing but plain
// files, folders and links, and writes nothing outside the folders named.
// If it fails, what it has written is left for its caller to clear.
func Unpack(r io.Reader, t Targets) error {
	trees := map[string]*unpacker{}
	flat := map[string]int{}
	var first error
	defer func() {
		for _, u := range trees {
			u.close()
		}
		for _, fd := range flat {
			unix.Syncfs(fd)
			unix.Close(fd)
		}
	}()
	where := map[string]string{PartProject: t.Project, PartOutbox: t.Outbox, PartInbox: t.Inbox, PartOpenCode: t.OpenCode}
	_, err := scan(r, func(e Entry, body io.Reader) error {
		dir := where[e.Part]
		if dir == "" {
			return nil
		}
		if t.Progress != nil {
			body = told{body, t.Progress}
		}
		if t.Moved != nil && e.Part == PartProject && e.Kind == tar.TypeReg && gitRecord(e.Rel) && e.Size <= maxGitRecord {
			text, err := small(body, maxGitRecord, Shown(e.Rel))
			if err != nil {
				return err
			}
			text = gitPaths(e.Rel, text, func(p string) string {
				if !strings.HasPrefix(p, "/") {
					return p
				}
				return t.Moved(p)
			})
			e.Size, body = int64(len(text)), bytes.NewReader(text)
		}
		if known[e.Part] {
			u := trees[e.Part]
			if u == nil {
				fd, err := openEmpty(dir)
				if err != nil {
					return errWrite{err}
				}
				u = &unpacker{root: fd, mode: safeMode}
				if e.Part == PartOutbox {
					// The bridge takes files from the outbox with an account
					// of its own, so they stay as open as the agent left
					// them, whatever the mask of whoever imports it.
					u.mode = ownersMode
				}
				trees[e.Part] = u
			}
			return u.put(e, body)
		}
		fd, ok := flat[e.Part]
		if !ok {
			var err error
			if fd, err = unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); err != nil {
				return errWrite{fmt.Errorf("opening %s: %w", dir, err)}
			}
			flat[e.Part] = fd
		}
		mode := uint32(0o600)
		if e.Part == PartInbox {
			mode = 0o644 // the agent's box reads it, as the bridge leaves it
		}
		return replace(fd, e, body, mode)
	})
	if err != nil {
		return err
	}
	for part, u := range trees {
		if err := u.close(); err != nil && first == nil {
			first = fmt.Errorf("writing the %s: %w", part, err)
		}
	}
	return first
}
