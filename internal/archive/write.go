package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Secret is something that should not be in an archive, such as a token
// granted to the agent: a name that can be shown, and the value, which
// never is.
type Secret struct{ Name, Value string }

// minSecret is the shortest secret looked for: a shorter one would be
// found by chance.
const minSecret = 8

// Writer writes one archive: the manifest, the parts, then the end.
type Writer struct {
	out io.Writer
	sum hash.Hash // of the archive, without its seal
	gz  *gzip.Writer
	tar *tar.Writer
	end End
	// Progress, if set, is told of the bytes of each file as they are
	// written.
	Progress func(bytes int64)
	// Secrets are looked for, as they are written, in every file that goes
	// into the archive. A file that holds one is written all the same, and
	// noted: the project and the conversation travel as they are, and their
	// owner is told what is in them.
	Secrets []Secret
}

// finder looks for secrets in what is written through it, across the joins
// between writes, and remembers the first it finds.
type finder struct {
	secrets []Secret
	tail    []byte
	keep    int
	found   string
}

func (a *Writer) finder() *finder {
	f := &finder{}
	for _, s := range a.Secrets {
		if len(s.Value) >= minSecret {
			f.secrets = append(f.secrets, s)
			f.keep = max(f.keep, len(s.Value)-1)
		}
	}
	return f
}

func (f *finder) Write(p []byte) {
	if f.found != "" || len(f.secrets) == 0 {
		return
	}
	// Only the join needs the bytes kept from before: the rest is looked
	// at where it lies.
	join := append(append(make([]byte, 0, len(f.tail)+f.keep), f.tail...), p[:min(len(p), f.keep)]...)
	for _, s := range f.secrets {
		if bytes.Contains(p, []byte(s.Value)) || bytes.Contains(join, []byte(s.Value)) {
			f.found = s.Name
			return
		}
	}
	if len(p) >= f.keep {
		f.tail = append(f.tail[:0], p[len(p)-f.keep:]...)
		return
	}
	f.tail = append(f.tail, p...)
	f.tail = f.tail[max(0, len(f.tail)-f.keep):]
}

// NewWriter starts an archive on w and writes its manifest.
func NewWriter(w io.Writer, m Manifest) (*Writer, error) {
	m.Format = Format
	if err := m.check(); err != nil {
		return nil, err
	}
	sum := sha256.New()
	gz, err := gzip.NewWriterLevel(io.MultiWriter(w, sum), gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	a := &Writer{out: w, sum: sum, gz: gz, tar: tar.NewWriter(gz), end: End{Parts: map[string]Count{}}}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return a, a.Bytes(ManifestName, append(b, '\n'), m.MadeAt)
}

// header is an entry's heading. It names no account: whoever unpacks the
// archive owns what comes out of it.
func header(name string, kind byte, mode uint32, size int64, at time.Time) *tar.Header {
	return &tar.Header{Name: name, Typeflag: kind, Mode: int64(mode & 0o777), Size: size, ModTime: at, Format: tar.FormatPAX}
}

// Bytes writes one small file from memory.
func (a *Writer) Bytes(name string, b []byte, at time.Time) error {
	if err := a.tar.WriteHeader(header(name, tar.TypeReg, 0o600, int64(len(b)), at)); err != nil {
		return err
	}
	_, err := a.tar.Write(b)
	a.count(name, int64(len(b)))
	if part, rel, in := strings.Cut(name, "/"); in {
		look := a.finder()
		look.Write(b)
		a.holds(part, rel, look)
	}
	return err
}

// holds notes a file in which a secret was found.
func (a *Writer) holds(part, rel string, look *finder) {
	if look.found != "" {
		a.note(part, rel, NoteSecret+look.found)
	}
}

// count adds a file to its part's count.
func (a *Writer) count(name string, size int64) {
	part, _, in := strings.Cut(name, "/")
	if !in {
		return
	}
	c := a.end.Parts[part]
	c.Files++
	c.Bytes += size
	a.end.Parts[part] = c
}

// leave records a path that is left out of the archive.
func (a *Writer) leave(part, rel, why string, size int64) {
	if len(a.end.LeftOut) >= MaxNotes {
		a.end.More++
		return
	}
	a.end.LeftOut = append(a.end.LeftOut, Note{Part: part, Path: rel, Why: why, Size: size})
}

// note records something worth knowing of a path that is in the archive.
func (a *Writer) note(part, rel, why string) {
	if len(a.end.Notes) >= MaxNotes {
		a.end.MoreNotes++
		return
	}
	a.end.Notes = append(a.end.Notes, Note{Part: part, Path: rel, Why: why})
}

// End is what has been left out and noted so far.
func (a *Writer) End() End { return a.end }

// Close writes the end of the archive. Until it has, the archive is not
// whole, and a reader refuses it. Its seal comes after.
func (a *Writer) Close() error {
	a.end.Complete = true
	b, err := json.MarshalIndent(a.end, "", "  ")
	if err != nil {
		return err
	}
	if err := a.Bytes(EndName, append(b, '\n'), time.Now()); err != nil {
		return err
	}
	if err := a.tar.Close(); err != nil {
		return err
	}
	return a.gz.Close()
}

// openBeneath opens a path beneath an open folder, one name at a time,
// each refused if it is a link, so that nothing put in a folder's place can
// lead out of it. The last name is opened without waiting, so that a pipe
// left there holds nothing up; dir says that it must be a folder.
func openBeneath(dirfd int, rel string, dir bool) (int, error) {
	parts := strings.Split(rel, "/")
	fd := dirfd
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			if fd != dirfd {
				unix.Close(fd)
			}
			return -1, unix.EINVAL
		}
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
		if i < len(parts)-1 || dir {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		if errors.Is(err, unix.ENOTDIR) {
			// A link where a folder should be is refused as "not a
			// folder"; say that it is a link.
			var st unix.Stat_t
			if unix.Fstatat(fd, part, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
				err = unix.ELOOP
			}
		}
		if fd != dirfd {
			unix.Close(fd)
		}
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

// File writes one plain file, found beneath a folder by a path of known
// names, as an entry called name. A file that is not there is passed over;
// anything else in its place is left out and said.
func (a *Writer) File(name, folder, rel string) error {
	part, _, _ := strings.Cut(name, "/")
	root, err := unix.Open(folder, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("opening %s: %w", folder, err)
	}
	defer unix.Close(root)
	fd, err := openBeneath(root, rel, false)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		a.leave(part, rel, unreadable(err), 0)
		return nil
	}
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		a.leave(part, rel, kindOf(st.Mode), 0)
		return nil
	}
	return a.copy(name, part, rel, f, &st, nil)
}

// copy writes an open plain file as an entry, in exactly the size it had
// when it was opened: a file that grows meanwhile is cut there, and one
// that shrinks, or cannot be read to its end, is filled out, and said. A
// fault in writing the archive itself, such as a full disk, ends the
// export. What is written goes to also, if there is one.
func (a *Writer) copy(name, part, rel string, f *os.File, st *unix.Stat_t, also io.Writer) error {
	if err := a.tar.WriteHeader(header(name, tar.TypeReg, st.Mode, st.Size, mtime(st))); err != nil {
		return err
	}
	buf := make([]byte, 256<<10)
	left := st.Size
	look := a.finder()
	for left > 0 {
		n, rerr := f.Read(buf[:min(int64(len(buf)), left)])
		if n > 0 {
			if _, err := a.tar.Write(buf[:n]); err != nil {
				return err
			}
			look.Write(buf[:n])
			if also != nil {
				also.Write(buf[:n])
			}
			left -= int64(n)
			if a.Progress != nil {
				a.Progress(int64(n))
			}
		}
		if rerr != nil || n == 0 {
			break
		}
	}
	a.holds(part, rel, look)
	if left > 0 {
		if _, err := io.CopyN(a.tar, zeros{}, left); err != nil {
			return err
		}
		a.note(part, rel, NoteChanged)
	}
	a.count(name, st.Size)
	return nil
}

// zeros reads as zero bytes for ever.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func mtime(st *unix.Stat_t) time.Time { return time.Unix(st.Mtim.Unix()) }

// unreadable says why a path could not be read.
func unreadable(err error) string {
	var errno unix.Errno
	if errors.As(err, &errno) {
		switch errno {
		case unix.ELOOP:
			return WhyLink
		case unix.ENOTDIR:
			return "a folder above it is not a folder"
		case unix.EACCES, unix.EPERM:
			return WhyUnreadable + ": permission denied"
		case unix.ENOENT:
			return WhyGone
		}
		return WhyUnreadable + ": " + errno.Error()
	}
	return WhyUnreadable + ": " + err.Error()
}

// kindOf says what a thing is that is neither a plain file, a folder nor a
// link.
func kindOf(mode uint32) string {
	switch mode & unix.S_IFMT {
	case unix.S_IFIFO:
		return WhyPipe
	case unix.S_IFSOCK:
		return WhySocket
	case unix.S_IFCHR, unix.S_IFBLK:
		return WhyDevice
	case unix.S_IFLNK:
		return "it is a link"
	case unix.S_IFDIR:
		return "it is a folder"
	}
	return "it is not a plain file"
}

// Tree says how a folder is to be written.
type Tree struct {
	// MaxFile is the size above which a file is left out, unless it lies in
	// a repository's own folder; zero leaves none out for its size.
	MaxFile int64
	// Leave says why a path, given from the folder's top, is to be left
	// out, or "" if it is not.
	Leave func(rel string) string
	// Flat takes only the plain files in the folder itself, and of those
	// only the ones with a name that the inbox gives.
	Flat bool
	// Skip is a file that is not to be written, by its device and number:
	// the archive itself, should it lie in the folder.
	Skip *unix.Stat_t
	// Project is, for the agent's folder, its path as the agent and its
	// git know it. The folder itself is then opened by its real path, in
	// which a link is refused: one there would have been put in its place.
	Project string
}

// Tree writes a folder as a part: its folders, its plain files and its
// links, each as it is. It follows no link and waits on no pipe; what it
// cannot take it leaves out, and says. A folder that is not there makes an
// empty part.
func (a *Writer) Tree(part, folder string, t Tree) error {
	how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC}
	if t.Project != "" {
		how.Resolve = unix.RESOLVE_NO_SYMLINKS
	}
	root, err := unix.Openat2(unix.AT_FDCWD, folder, &how)
	if errors.Is(err, unix.ENOENT) && t.Project == "" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("opening %s: %w", folder, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(root, &st); err != nil {
		unix.Close(root)
		return err
	}
	// A flat part is its files alone.
	if !t.Flat {
		if err := a.tar.WriteHeader(header(part+"/", tar.TypeDir, st.Mode, 0, mtime(&st))); err != nil {
			unix.Close(root)
			return err
		}
	}
	return a.folder(root, part, "", 0, t)
}

// folder writes what an open folder holds, and closes it.
func (a *Writer) folder(fd int, part, rel string, depth int, t Tree) error {
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		a.leave(part, rel, unreadable(err), 0)
		return nil
	}
	slices.Sort(names)
	for _, name := range names {
		child := path.Join(rel, name)
		if t.Leave != nil {
			if why := t.Leave(child); why != "" {
				a.leave(part, child, why, 0)
				continue
			}
		}
		var st unix.Stat_t
		if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if !errors.Is(err, unix.ENOENT) {
				a.leave(part, child, unreadable(err), 0)
			}
			continue
		}
		entry := part + "/" + child
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if t.Flat {
				a.leave(part, child, WhyName, 0)
				continue
			}
			if depth+1 >= MaxDepth {
				a.leave(part, child, WhyDeep, 0)
				continue
			}
			sub, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				a.leave(part, child, unreadable(err), 0)
				continue
			}
			if err := unix.Fstat(sub, &st); err != nil {
				unix.Close(sub)
				return err
			}
			if err := a.tar.WriteHeader(header(entry+"/", tar.TypeDir, st.Mode, 0, mtime(&st))); err != nil {
				unix.Close(sub)
				return err
			}
			if err := a.folder(sub, part, child, depth+1, t); err != nil {
				return err
			}
		case unix.S_IFREG:
			if t.Flat && !inboxName(name) {
				a.leave(part, child, WhyName, 0)
				continue
			}
			if t.Skip != nil && st.Dev == t.Skip.Dev && st.Ino == t.Skip.Ino {
				continue
			}
			if t.MaxFile > 0 && st.Size > t.MaxFile && !inRepository(child) {
				a.leave(part, child, WhyLarge, st.Size)
				continue
			}
			file, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				a.leave(part, child, unreadable(err), 0)
				continue
			}
			err = a.plain(os.NewFile(uintptr(file), child), entry, part, child, t)
			if err != nil {
				return err
			}
		case unix.S_IFLNK:
			if t.Flat {
				a.leave(part, child, WhyName, 0)
				continue
			}
			to, err := readlinkat(fd, name)
			if err != nil {
				a.leave(part, child, unreadable(err), 0)
				continue
			}
			h := header(entry, tar.TypeSymlink, 0o777, 0, mtime(&st))
			h.Linkname = to
			if err := a.tar.WriteHeader(h); err != nil {
				return err
			}
			if leadsOut(child, to) {
				a.note(part, child, NoteLeadsOut)
			}
		default:
			a.leave(part, child, kindOf(st.Mode), 0)
		}
	}
	return nil
}

// plain writes a file that has been opened, once it is seen to be a plain
// file still, and closes it.
func (a *Writer) plain(f *os.File, entry, part, child string, t Tree) error {
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		a.leave(part, child, kindOf(st.Mode), 0)
		return nil
	case t.MaxFile > 0 && st.Size > t.MaxFile && !inRepository(child):
		a.leave(part, child, WhyLarge, st.Size)
		return nil
	}
	if t.Project == "" || !gitRecord(child) || st.Size > maxGitRecord {
		return a.copy(entry, part, child, f, &st, nil)
	}
	var text bytes.Buffer
	if err := a.copy(entry, part, child, f, &st, &text); err != nil {
		return err
	}
	if at := gitOutside(child, text.Bytes(), t.Project); at != "" {
		a.note(part, child, NoteOutside+at)
	}
	return nil
}

// readlinkat reads where a link leads, without following it.
func readlinkat(dirfd int, name string) (string, error) {
	for size := 256; ; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(dirfd, name, buf)
		if err != nil {
			return "", err
		}
		if n < size {
			return string(buf[:n]), nil
		}
		if size > 1<<16 {
			return "", unix.ENAMETOOLONG
		}
	}
}

// leadsOut reports whether a link at a path in a folder leads out of the
// folder, going by its words alone.
func leadsOut(rel, to string) bool {
	if strings.HasPrefix(to, "/") {
		return true
	}
	depth := strings.Count(rel, "/")
	for _, part := range strings.Split(to, "/") {
		switch part {
		case "", ".":
		case "..":
			if depth--; depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}
