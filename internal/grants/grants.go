// Package grants keeps each agent's grant record: one grant per line,
// written under a lock and atomically, with every change logged with what
// changed, when and which command made it. Only the root service
// writes it. It also writes the agent's room list, which only the root
// service writes and the key holder reads.
package grants

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Grant is one line of the record: KIND=VALUE.
type Grant struct {
	Kind  string
	Value string
}

func (g Grant) String() string { return g.Kind + "=" + g.Value }

// Kinds are the grant kinds of the first version.
// aws=PROFILE and gcp=NAME give one login each; gh=true and glab=true give
// the whole of those tools' settings, which hold their logins.
// memory and cpus limit the box, one of each to an agent: a new value
// replaces the old. sign=yes gives the agent its own key for signing
// commits, and sign=always also has git sign every commit. hide=PATH covers
// a file or folder inside a granted folder, so that the agent cannot open
// it. gpu=true, wayland=true and perf=true give the host's NVIDIA card, the
// owner's Wayland socket and the system call perf needs. claude-login=true
// lets an agent that runs Claude Code keep, in its record, the login that
// its owner makes inside its box. shared-room=!ID is a room that the agent
// shares with other agents of its owner's on this machine, each of which
// holds the same grant: there, and nowhere else, it is passed what they
// say, under the rules of such a room.
var Kinds = []string{"bind", "token", "env", "ssh-key", "room", "shared-room", "allow", "aws", "gcp", "gh", "glab", "memory", "cpus", "sign", "hide",
	"gpu", "wayland", "perf", "claude-login"}

// Single are the kinds an agent holds at most one of.
var Single = []string{"memory", "cpus", "sign"}

var (
	// A room id is !opaque:server, or, from room version 12, ! and the
	// create event's hash in unpadded URL-safe base64, with no server.
	roomRe  = regexp.MustCompile(`^!([A-Za-z0-9._~=-]+:[A-Za-z0-9.-]+(:[0-9]+)?|[A-Za-z0-9_-]{43})$`)
	nameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	envRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=token:[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	allowRe = regexp.MustCompile(`^[a-z_]+:.+$`)
	// What systemd's MemoryMax= takes, and a number of processors above 0.
	memoryRe = regexp.MustCompile(`^([0-9]+[KMGT]?|[0-9]+%|infinity)$`)
	cpusRe   = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,2})?$`)
	zeroRe   = regexp.MustCompile(`^0+(\.0+)?$`)
)

// kindRe is what a kind looks like, so that a word that is not one can be
// repeated without fear that it is a secret.
var kindRe = regexp.MustCompile(`^[a-z][a-z-]{0,15}$`)

// Parse checks a grant and returns it in its one written form, so that the
// same grant written two ways is one grant. Where a grant has to do with a
// secret, which its owner may have written in place of the name of the file
// that holds it, the error does not repeat what was written.
func Parse(kind, value string) (Grant, error) {
	if strings.ContainsAny(value, "\n\r\x00") {
		return Grant{}, errors.New("a grant must be on one line")
	}
	if strings.TrimSpace(value) == "" {
		return Grant{}, errors.New("the value is empty")
	}
	switch kind {
	case "bind":
		path, mode, _ := strings.Cut(value, ":")
		if mode != "" && mode != "ro" {
			return Grant{}, fmt.Errorf("bind takes PATH or PATH:ro, not %q", value)
		}
		if !filepath.IsAbs(path) {
			return Grant{}, fmt.Errorf("bind needs an absolute path, not %q", path)
		}
		path = filepath.Clean(path)
		if path == "/" {
			return Grant{}, errors.New("the whole machine cannot be granted")
		}
		if mode == "ro" {
			path += ":ro"
		}
		return Grant{"bind", path}, nil
	case "hide":
		if !filepath.IsAbs(value) {
			return Grant{}, fmt.Errorf("hide needs an absolute path, not %q", value)
		}
		value = filepath.Clean(value)
		if value == "/" {
			return Grant{}, errors.New("the whole machine cannot be hidden")
		}
		return Grant{"hide", value}, nil
	case "room", "shared-room":
		if !roomRe.MatchString(value) {
			return Grant{}, fmt.Errorf("%q is not a room id such as !abc:example.org", value)
		}
	case "token", "ssh-key", "aws", "gcp":
		if !nameRe.MatchString(value) {
			return Grant{}, fmt.Errorf("what was given is not a name for %s: use letters, digits, dots, dashes and underscores; "+
				"the grant names what holds the secret, and is never the secret itself", kind)
		}
	case "env":
		if !envRe.MatchString(value) {
			return Grant{}, errors.New("env takes VAR=token:NAME, where NAME is the file that holds the value, and never the value itself")
		}
	case "allow":
		if !allowRe.MatchString(value) {
			return Grant{}, fmt.Errorf("allow takes ACTION:PATTERN, such as shell:make *, not %q", value)
		}
	case "gh", "glab", "gpu", "wayland", "perf", "claude-login":
		if value != "true" {
			return Grant{}, fmt.Errorf("%s takes the value true, and nothing else", kind)
		}
	case "memory":
		if !memoryRe.MatchString(value) {
			return Grant{}, fmt.Errorf("memory takes a size such as 8G, 512M, 50%% or infinity, not %q", value)
		}
	case "cpus":
		if !cpusRe.MatchString(value) || zeroRe.MatchString(value) {
			return Grant{}, fmt.Errorf("cpus takes a number of processors above 0, such as 2 or 1.5, not %q", value)
		}
	case "sign":
		if value != "yes" && value != "always" {
			return Grant{}, fmt.Errorf("sign takes yes (a key of its own; git signs when asked) or always (git signs every commit), not %q", value)
		}
	default:
		what := "what was given is not a kind"
		if kindRe.MatchString(kind) {
			what = fmt.Sprintf("unknown kind %q", kind)
		}
		return Grant{}, fmt.Errorf("%s; the kinds are %s", what, strings.Join(Kinds, ", "))
	}
	return Grant{kind, value}, nil
}

// Record is one agent's record, in its folder. Beside it are lists that
// other parts read: the rooms, for the key holder, the standing permissions
// and the granted folders, for the bridge, and the ssh keys and the signing
// grant, for the owner's ssh filter.
type Record struct {
	Dir string
	Now func() time.Time
	// RoomsGroup, AllowsGroup and SSHKeysGroup are the groups that may read
	// those lists: the key holder's, the bridge's and the owner's. Zero
	// leaves them to root.
	RoomsGroup, AllowsGroup, SSHKeysGroup int
}

func (r *Record) path() string        { return filepath.Join(r.Dir, "grants") }
func (r *Record) logPath() string     { return filepath.Join(r.Dir, "grants.log") }
func (r *Record) roomsPath() string   { return filepath.Join(r.Dir, "rooms") }
func (r *Record) allowsPath() string  { return filepath.Join(r.Dir, "allows") }
func (r *Record) foldersPath() string { return filepath.Join(r.Dir, "folders") }
func (r *Record) keysPath() string    { return filepath.Join(r.Dir, "ssh-keys") }
func (r *Record) signingPath() string { return filepath.Join(r.Dir, "signing") }

// Read returns the grants, in the order they were made.
func (r *Record) Read() ([]Grant, error) {
	f, err := os.Open(r.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Grant
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		kind, value, _ := strings.Cut(line, "=")
		g, err := Parse(kind, value)
		if err != nil {
			return nil, fmt.Errorf("%s: %q: %w", r.path(), line, err)
		}
		out = append(out, g)
	}
	return out, sc.Err()
}

// With is what a list of grants becomes when one is added or removed, and
// whether that changes anything. It is a list of its own, and the one it was
// given stays as it is.
func With(all []Grant, add bool, g Grant) ([]Grant, bool) {
	all = slices.Clone(all)
	has := slices.Contains(all, g)
	sameFolder := slices.IndexFunc(all, func(x Grant) bool { return SameFolder(x, g) })
	switch {
	case add && has:
		return all, false
	case add && sameFolder >= 0:
		// The same folder with the other mode: the new mode replaces it.
		all[sameFolder] = g
	case add:
		all = append(all, g)
	case sameFolder < 0 && !has:
		return all, false
	default:
		all = slices.DeleteFunc(all, func(x Grant) bool { return x == g || SameFolder(x, g) })
	}
	return all, true
}

// Change adds or removes one grant, under the record's lock. It reports
// whether anything changed: adding a grant already there, or removing one
// that is not, changes nothing. command names what asked for it.
func (r *Record) Change(add bool, g Grant, command string) (bool, error) {
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return false, err
	}
	lock, err := os.OpenFile(filepath.Join(r.Dir, "grants.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return false, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	all, err := r.Read()
	if err != nil {
		return false, err
	}
	all, changed := With(all, add, g)
	if !changed {
		return false, nil
	}
	var b strings.Builder
	b.WriteString("# One grant per line, written only by the root service.\n")
	for _, x := range all {
		b.WriteString(x.String() + "\n")
	}
	if err := writeAtomic(r.path(), b.String(), 0o600, 0); err != nil {
		return false, err
	}
	if err := r.WriteLists(all); err != nil {
		return false, err
	}
	sign := "+"
	if !add {
		sign = "-"
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	entry := fmt.Sprintf("%s %s%s by %s\n", now().UTC().Format(time.RFC3339), sign, g, strings.ReplaceAll(command, "\n", " "))
	f, err := os.OpenFile(r.logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return true, err
	}
	defer f.Close()
	_, err = f.WriteString(entry)
	return true, err
}

// Folder is a bind grant's folder, without its mode.
func (g Grant) Folder() string {
	path, _, _ := strings.Cut(g.Value, ":")
	return path
}

// SameFolder reports whether two grants bind the same folder, whatever
// their modes.
func SameFolder(a, b Grant) bool {
	return a.Kind == "bind" && b.Kind == "bind" && a.Folder() == b.Folder()
}

// WriteLists writes the room list the key holder reads, and the standing
// permissions and the granted folders the bridge reads, one value per
// line, each readable only by root and its reader's group.
func (r *Record) WriteLists(all []Grant) error {
	var rooms, allows, keys, folders, signing strings.Builder
	for _, g := range all {
		switch g.Kind {
		case "room":
			rooms.WriteString(g.Value + "\n")
		case "allow":
			allows.WriteString(g.Value + "\n")
		case "ssh-key":
			keys.WriteString(g.Value + "\n")
		case "bind":
			folders.WriteString(g.Value + "\n")
		case "sign":
			signing.WriteString(g.Value + "\n")
		}
	}
	if err := writeAtomic(r.signingPath(), signing.String(), 0o640, r.SSHKeysGroup); err != nil {
		return err
	}
	if err := writeAtomic(r.foldersPath(), folders.String(), 0o640, r.AllowsGroup); err != nil {
		return err
	}
	if err := writeAtomic(r.roomsPath(), rooms.String(), 0o640, r.RoomsGroup); err != nil {
		return err
	}
	if err := writeAtomic(r.keysPath(), keys.String(), 0o640, r.SSHKeysGroup); err != nil {
		return err
	}
	return writeAtomic(r.allowsPath(), allows.String(), 0o640, r.AllowsGroup)
}

// RoomsFile is the room list's path, for the key holder.
func (r *Record) RoomsFile() string { return r.roomsPath() }

// SSHKeysFile is the ssh keys' path, for the owner's ssh filter.
func (r *Record) SSHKeysFile() string { return r.keysPath() }

// SigningFile is the signing grant's path, for the owner's ssh filter: yes
// or always, or empty without the grant.
func (r *Record) SigningFile() string { return r.signingPath() }

// AllowsFile is the standing permissions' path, for the bridge.
func (r *Record) AllowsFile() string { return r.allowsPath() }

// FoldersFile is the granted folders' path, for the bridge: each line a
// folder, with :ro after it if it is granted read-only.
func (r *Record) FoldersFile() string { return r.foldersPath() }

// writeAtomic replaces a file by renaming a new one over it. As root, the
// new file is given to root and the group gid.
func writeAtomic(path, content string, mode os.FileMode, gid int) error {
	tmp := path + ".new"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if os.Getuid() == 0 {
		if err := f.Chown(0, gid); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Chmod(mode); err != nil { // the umask may have narrowed it
		f.Close()
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// tokenForm is how the tokens of GitHub, GitLab, Hugging Face, Slack, Amazon
// and Matrix begin, and the keys of many a model's provider.
var tokenForm = regexp.MustCompile(`^(gh[oprsu]_|github_pat_|gl[a-z]{2,6}-|hf_|sk-|xox[a-z]-|AKIA|syt_)[A-Za-z0-9_.-]{16,}$`)

// Secret reports whether the name that a grant gives, of what holds a
// secret, is in the form of a well-known kind of secret: its owner has then
// most likely given the secret itself.
func Secret(kind, value string) bool {
	switch kind {
	case "env":
		_, value, _ = strings.Cut(value, "=token:")
	case "token", "ssh-key", "aws", "gcp":
	default:
		return false
	}
	return tokenForm.MatchString(value)
}
