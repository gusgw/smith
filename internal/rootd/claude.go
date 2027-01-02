package rootd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"smith/internal/box"
	"smith/internal/creds"
	"smith/internal/grants"
	"smith/internal/name"
	"smith/internal/pin"
	"smith/internal/units"

	"golang.org/x/sys/unix"
)

// Claude Code is a named choice of program for an agent. It
// is installed from a pinned release, as OpenCode is, but only on a
// machine whose owner makes a Claude Code agent. Everything it keeps is in
// one folder of the agent's record, bound into the box outside the home
// folder; its login is made there by the owner, inside the box, and is
// kept only while the grant claude-login stands. The program never copies
// the owner's own login into a box, and never reads a login.

// claudePin is the pinned release; tests give another.
func (s *Server) claudePin() pin.Release {
	if s.ClaudeCode != nil {
		return *s.ClaudeCode
	}
	return pin.ClaudeCode
}

// ClaudeBinary is where a release of Claude Code is installed under the
// state folder, each version in a folder of its own.
func ClaudeBinary(stateDir string, r pin.Release) string {
	return filepath.Join(stateDir, "claude-code", r.Version, "claude")
}

// ClaudeInstalled reports whether any release of Claude Code is installed
// under the state folder, as on a machine that has had a Claude Code agent.
func ClaudeInstalled(stateDir string) bool {
	found, _ := filepath.Glob(filepath.Join(stateDir, "claude-code", "*", "claude"))
	return len(found) > 0
}

// ClaudeAgents reports whether any agent recorded under the state folder
// runs Claude Code. The records are the root service's own, and only root
// reads them.
func ClaudeAgents(stateDir string) bool {
	records, _ := filepath.Glob(filepath.Join(stateDir, "agents", "*", "agent.json"))
	for _, r := range records {
		b, err := os.ReadFile(r)
		if err != nil {
			continue
		}
		var a Agent
		if json.Unmarshal(b, &a) == nil && a.Program != nil && a.Program.Kind == ClaudeCode {
			return true
		}
	}
	return false
}

// installing lets one release be written at a time.
var installing sync.Mutex

// InstallClaudeCode writes a release of Claude Code, as it is read, into
// the state folder, unless it is there already, and returns its path. It
// reads as many bytes as the pinned release has, and keeps them only if
// their SHA-256 is the pinned one; only then can they be run.
func InstallClaudeCode(stateDir string, r pin.Release, from io.Reader) (string, error) {
	installing.Lock()
	defer installing.Unlock()
	bin := ClaudeBinary(stateDir, r)
	if fi, err := os.Stat(bin); err == nil && fi.Mode().IsRegular() {
		return bin, nil
	}
	if r.Version == "" || r.Size <= 0 || len(r.SHA256) != 64 {
		return "", errors.New("no release of Claude Code is pinned")
	}
	dir := filepath.Dir(bin)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// The folders are for every account to pass through: the program is
	// bound into boxes by its path, and holds nothing secret.
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o755); err != nil {
			return "", err
		}
	}
	// What an earlier download left unfinished is of no use.
	if stale, _ := filepath.Glob(filepath.Join(dir, "download-*")); len(stale) > 0 {
		for _, f := range stale {
			os.Remove(f)
		}
	}
	tmp, err := os.CreateTemp(dir, "download-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(from, r.Size))
	switch {
	case err != nil:
		return "", err
	case n != r.Size:
		return "", fmt.Errorf("the download ended after %d bytes, and the pinned release has %d", n, r.Size)
	case hex.EncodeToString(h.Sum(nil)) != r.SHA256:
		return "", errors.New("the download's checksum does not match the pinned one; do not use it, and report it")
	}
	if err := tmp.Chmod(0o755); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return bin, os.Rename(tmp.Name(), bin)
}

// patience is how long the root service waits for the next bytes of a
// program that a command passes it.
const patience = 2 * time.Minute

// patient reads what a command passes after its request, and gives up on
// one that has stopped passing anything.
type patient struct {
	conn net.Conn
	from io.Reader // the connection, with what was read of it already
}

func (p patient) Read(b []byte) (int, error) {
	p.conn.SetReadDeadline(time.Now().Add(patience))
	return p.from.Read(b)
}

// install answers the request to install Claude Code. With the value
// "check" it says which release is pinned, and whether that is installed.
// Without one, the command that asks passes the program after its request:
// the command fetches it, as its owner, and this service checks it and
// writes it where only root can. So the service itself reaches no network,
// which a machine whose SELinux confines it, as Fedora's does, would not
// let it do. It holds up no other request while it reads.
func (s *Server) install(r Request, from io.Reader) Response {
	p := s.claudePin()
	what := "Claude Code " + p.Version
	if r.Kind != ClaudeCode {
		return Response{Error: fmt.Sprintf("%q is not something this service installs", r.Kind)}
	}
	if r.Value == "check" {
		_, err := os.Stat(ClaudeBinary(s.StateDir, p))
		return Response{OK: true, Installed: err == nil, Program: what, Release: &p}
	}
	if r.Look != nil {
		return Response{Error: "what this service would install is asked with the value check; nothing was done"}
	}
	if from == nil {
		return Response{Error: "the program to install follows its request"}
	}
	if _, err := InstallClaudeCode(s.StateDir, p, from); err != nil {
		return Response{Error: fmt.Sprintf("installing %s failed: %v", what, err)}
	}
	return Response{OK: true, Changed: true, Installed: true, Program: what}
}

// claudeDir is the folder of an agent's Claude Code, in its record.
func (s *Server) claudeDir(agent string) string {
	return filepath.Join(s.agentDir(agent), filepath.Base(units.ClaudeDir(agent)))
}

// keepsLogin reports whether an agent holds the grant that lets its
// Claude Code keep a login.
func keepsLogin(all []grants.Grant) bool {
	return slices.ContainsFunc(all, func(g grants.Grant) bool { return g.Kind == "claude-login" })
}

// forgetClaudeLogin deletes the login that an agent's Claude Code has
// kept, whichever way it was made. The folder is the owner's, and the box
// writes in it, so nothing in it is followed: what holds the login alone is
// removed as it stands, and Claude Code's notes, which may hold the key of a
// Console sign-in among much else, are written anew without it.
func (s *Server) forgetClaudeLogin(agent string) error {
	dir := s.claudeDir(agent)
	var first error
	for _, n := range creds.ClaudeLoginFiles {
		if err := os.RemoveAll(filepath.Join(dir, n)); err != nil && first == nil {
			first = err
		}
	}
	if err := dropClaudeKey(dir); err != nil && first == nil {
		first = err
	}
	return first
}

// maxClaudeNotes is the most that is read of Claude Code's notes.
const maxClaudeNotes = 32 << 20

// dropClaudeKey takes the key of a Console sign-in out of Claude Code's
// notes, if it is there. The folder is held open while this is done, and
// the notes are read only if they are a plain file, and replaced by a new
// one: a link that something in the box puts in their place, before or
// meanwhile, is replaced and not written through. Notes that cannot be read
// as such are taken away whole, since they may hold the key all the same.
func dropClaudeKey(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	name := filepath.Base(box.ClaudeState)
	old, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil
	case errors.Is(err, unix.ELOOP):
		return unix.Unlinkat(fd, name, 0)
	case err != nil:
		return err
	}
	f := os.NewFile(uintptr(old), name)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(old, &st); err != nil {
		return err
	}
	var notes map[string]json.RawMessage
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size > maxClaudeNotes ||
		json.NewDecoder(io.LimitReader(f, maxClaudeNotes)).Decode(&notes) != nil {
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return os.RemoveAll(filepath.Join(dir, name))
		}
		return unix.Unlinkat(fd, name, 0)
	}
	if _, ok := notes[creds.ClaudeKeyName]; !ok {
		return nil
	}
	delete(notes, creds.ClaudeKeyName)
	b, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		return err
	}
	tmp := name + ".without-a-key"
	unix.Unlinkat(fd, tmp, 0)
	made, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	w := os.NewFile(uintptr(made), tmp)
	_, err = w.Write(append(b, '\n'))
	if err == nil && os.Getuid() == 0 {
		err = w.Chown(int(st.Uid), int(st.Gid))
	}
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = unix.Renameat(fd, tmp, fd, name)
	}
	if err != nil {
		unix.Unlinkat(fd, tmp, 0)
	}
	return err
}

// claudeHere is the path of the pinned release, or an error if this machine
// has not got it.
func (s *Server) claudeHere() (string, error) {
	p := s.claudePin()
	bin := ClaudeBinary(s.StateDir, p)
	if fi, err := os.Stat(bin); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("this machine has not got Claude Code %s; run sudo %s setup --keep, which fetches it", p.Version, name.Command())
	}
	return bin, nil
}

// prepareClaude makes a box ready to run Claude Code: the pinned release,
// read-only; Claude Code's own folder from the agent's record, bound
// outside the home folder, with a link to it where Claude Code's folder
// usually is, for whatever names it there; and the settings that keep
// Claude Code to that folder, to the release it was given and to a shell
// that the restriction is mounted over. Without the grant, a login left in
// the record is deleted, so that the box starts without one.
func (s *Server) prepareClaude(a Agent, owner box.Owner, root string, all []grants.Grant, bash string, spec *box.ProgramSpec) ([]box.Bind, error) {
	bin, err := s.claudeHere()
	if err != nil {
		return nil, err
	}
	state := s.claudeDir(a.Name)
	if err := s.passable(a.Name); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	if err := ownedBy(state, owner.UID, owner.GID, 0o700); err != nil {
		return nil, err
	}
	if !keepsLogin(all) {
		if err := s.forgetClaudeLogin(a.Name); err != nil {
			return nil, fmt.Errorf("deleting the login that %s may no longer keep: %w", a.Name, err)
		}
	}
	link := filepath.Join(root, owner.Home, ".claude")
	if err := os.Symlink(box.Claude, link); err != nil {
		return nil, err
	}
	if os.Getuid() == 0 {
		if err := os.Lchown(link, owner.UID, owner.GID); err != nil {
			return nil, err
		}
	}
	spec.Path = bin
	spec.SearchPath = []string{filepath.Dir(bin)}
	spec.Secrets = box.ClaudeSecrets()
	spec.Plugins = box.Claude
	spec.Args = append(box.ClaudeOptions(spec.Secrets), spec.Args...)
	var speaks []string // the program that speaks for its channel and its hooks
	if a.Program.Matrix {
		speaks = []string{s.Supervisor}
		spec.Args = append(spec.Args, "--channels="+box.ClaudeChannel())
		spec.Conversations = box.ClaudeConversations(a.Folder)
	}
	// What must stay as it is for the login to be kept from the commands:
	// where the login lies, and the shell that the restriction is mounted
	// over.
	pinned := []string{
		"SHELL=" + bash,
		"CLAUDE_CODE_SHELL=" + bash,
		"CLAUDE_CONFIG_DIR=" + box.Claude,
		// A sign-in to a Console account that makes no key is kept
		// outside Claude Code's folder unless it is told otherwise.
		"ANTHROPIC_CONFIG_DIR=" + box.ClaudeProfiles,
		// The release is the pinned one, read-only in the box.
		"DISABLE_AUTOUPDATER=1",
		"DISABLE_UPDATES=1",
	}
	words, _ := s.ownersWords() // a start warns where they cannot be read
	if words != "" {
		pinned = append(pinned, box.ClaudeKeepsWords...)
		words = standingHeading + words
	}
	spec.Env = append(append(spec.Env, pinned[1:]...),
		// Claude Code then draws its whole screen, and so draws it again
		// for a terminal that attaches later.
		"CLAUDE_CODE_NO_FLICKER=1")
	if err := writeClaudeSettings(root, spec.Secrets, pinned, speaks, words); err != nil {
		return nil, err
	}
	return []box.Bind{{Source: state, Target: box.Claude}, {Source: bin, ReadOnly: true}}, nil
}

// writeClaudeSettings puts into a box's root folder the settings of Claude
// Code that nothing in the box can change (box.ClaudeSettings): the folder
// and the file are root's. An owner who grants the same folder of the
// machine's own to the agent has theirs in the box instead, whole.
// speaks is the program that speaks for a Claude Code that is joined to
// Matrix, or empty; words are the owner's standing instructions, or "".
func writeClaudeSettings(root string, secrets, pinned, speaks []string, words string) error {
	settings, err := box.ClaudeSettings(secrets, pinned, speaks)
	if err != nil {
		return err
	}
	files := map[string][]byte{}
	if len(speaks) > 0 {
		if files, err = box.ClaudeChannelFiles(append(slices.Clone(speaks), "channel")); err != nil {
			return err
		}
	}
	files[box.ClaudeManagedFile] = settings
	if words != "" {
		files[box.ClaudeWords] = []byte(words)
	}
	for path, b := range files {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// revokeClaudeLogin is what revoking the grant does at once: the login
// kept in the agent's record is deleted. A Claude Code that is running may
// hold it in memory: seen with release 2.1.352, it notices at its next turn
// that the file of a login is gone, but not that a key is gone from its
// notes, which it may even write again. A start without the grant deletes
// the login once more, before Claude Code runs.
func (s *Server) revokeClaudeLogin(ctx context.Context, d *deeds, agent string) (bool, []string) {
	if d.looking() {
		if s.claudeLoggedIn(agent) {
			d.would = append(d.would, fmt.Sprintf("delete the login that the Claude Code of %s has kept, at once", agent))
		}
	} else if err := s.forgetClaudeLogin(agent); err != nil {
		return false, []string{fmt.Sprintf("the login kept for %s could not be deleted (%v); it is deleted when the agent next starts", agent, err)}
	}
	if running, _ := s.Engine.Running(ctx, name.Machine(agent)); running {
		return false, []string{fmt.Sprintf("the login kept for %s is deleted, but the Claude Code that is running may still hold it until you restart the agent: %s restart %s",
			agent, name.Command(), agent)}
	}
	return false, nil
}

// claudePlace is where a path that is granted to an agent, or hidden from
// it, lies in its box. In the box of a Claude Code agent ~/.claude is a
// link to the agent's own folder for Claude Code. The engine makes a box's
// mounts in the order of their paths as they are given, and follows links as
// it makes them: a folder given as ~/.claude/skills would be mounted first,
// through the link, and the agent's own folder then over it, unseen; and
// what was hidden there would be open. Given at the place that the link
// leads to, it is mounted after the agent's own folder, and on top of it.
// Where the owner has granted a folder that holds ~/.claude itself, that is
// what the box has there, and no link.
func claudePlace(a Agent, o box.Owner, all []grants.Grant, path string) string {
	if a.Program == nil || a.Program.Kind != ClaudeCode {
		return path
	}
	link := filepath.Join(o.Home, ".claude")
	if slices.ContainsFunc(folders(a, all), func(f folder) bool { return f.path == link || within(f.path, link) }) || !within(link, path) {
		return path
	}
	return filepath.Join(box.Claude, strings.TrimPrefix(path, link))
}
