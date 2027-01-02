// Package creds says, of each of an agent's grants, whether it is in order
// (ok, locked or missing) with a detail, and never with a value.
package creds

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"smith/internal/box"
	"smith/internal/name"
	"smith/internal/sshfilter"
)

// The states.
const (
	OK      = "ok"
	Locked  = "locked"
	Missing = "missing"
)

// The report's other lines.
const (
	None   = "  (no grants: no folders, keys, tokens or rooms beyond its own)"
	Footer = "SSH: only the keys above, through this agent's own filter; a locked key is\n" +
		"refused, never prompted for."
)

// State is one grant's state.
type State struct {
	Grant  string // KIND=VALUE
	State  string // OK, Locked or Missing
	Detail string
}

// Line formats a state as a line of the report.
func (s State) Line() string {
	return fmt.Sprintf("  %-34s %-8s %s", s.Grant, s.State, s.Detail)
}

// Key is what the owner's ssh agent says of a key.
type Key int

// The answers about a key.
const (
	KeyUnknown  Key = iota // the agent could not be asked
	KeyAbsent              // not in the agent
	KeyUnlocked            // in the agent, usable
	KeyLocked              // in the agent, behind a passphrase not entered
)

// Env is where the owner's files are, and how to read them.
type Env struct {
	Home string
	// Read reads one of the owner's files; Exists says whether a path
	// exists. They are the owner's own reads, or the root service's reads
	// as the owner.
	Read   func(path string) ([]byte, error)
	Exists func(path string) bool
	// Key says what the owner's ssh agent holds of a key, by fingerprint;
	// nil when it cannot be asked, as by the root service.
	Key func(fingerprint string) Key
	// SigningPublic reads the public line of the agent's own signing key;
	// nil, or an error, when there is none yet.
	SigningPublic func() (string, error)
	// Display is the Wayland socket of the session asking, or "" when
	// there is none or the asker has no session, as the root service.
	Display string
	// Session says whether the asker is in the owner's session, so that
	// the Wayland socket can be judged.
	Session bool
	// ClaudeDir is the folder of the agent's Claude Code, in its record,
	// as the asker reaches it; "" when the asker cannot look.
	ClaudeDir string
}

// ClaudeLoginFiles are the names, in the folder of an agent's Claude
// Code, of what holds nothing but its login: the file Claude Code keeps it
// in, the folder of a sign-in to a Console account that made no key, and
// the folder with copies of its notes, which hold the key of one that did.
var ClaudeLoginFiles = []string{filepath.Base(box.ClaudeLogin), filepath.Base(box.ClaudeProfiles), filepath.Base(box.ClaudeBackups)}

// ClaudeKeyName is what Claude Code calls the key of a Console sign-in in
// its notes, box.ClaudeState.
const ClaudeKeyName = "primaryApiKey"

// claudeLoggedIn reports whether the folder of an agent's Claude Code
// holds a login: the file, with something in it; the folder in which a
// sign-in without a key keeps its tokens; or a key among Claude Code's
// notes. Of the first two it looks only at whether they are there. The
// folder is written from inside the agent's box, so nothing that is not a
// plain file is opened.
func claudeLoggedIn(dir string) bool {
	plain := func(name string) (string, bool) {
		path := filepath.Join(dir, name)
		fi, err := os.Lstat(path)
		return path, err == nil && fi.Mode().IsRegular() && fi.Size() > 0
	}
	if _, ok := plain(filepath.Base(box.ClaudeLogin)); ok {
		return true
	}
	if fi, err := os.Lstat(filepath.Join(dir, filepath.Base(box.ClaudeProfiles), "credentials")); err == nil && fi.IsDir() {
		return true
	}
	path, ok := plain(filepath.Base(box.ClaudeState))
	if !ok {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	var notes map[string]json.RawMessage
	var key string
	return json.NewDecoder(io.LimitReader(f, 32<<20)).Decode(&notes) == nil && json.Unmarshal(notes[ClaudeKeyName], &key) == nil && key != ""
}

// Where the host's devices and its setting for perf are; tests change them.
var (
	DevDir           = "/dev"
	PerfParanoidFile = "/proc/sys/kernel/perf_event_paranoid"
)

// Local is the owner's own view, for the command line.
func Local(home string, key func(string) Key) Env {
	return Env{Home: home, Read: os.ReadFile, Key: key, Session: true, Display: WaylandSocket(),
		Exists: func(p string) bool { _, err := os.Stat(p); return err == nil }}
}

// WaylandSocket is this session's Wayland socket, or "" when it has none.
func WaylandSocket() string {
	d := os.Getenv("WAYLAND_DISPLAY")
	if d != "" && !filepath.IsAbs(d) {
		rt := os.Getenv("XDG_RUNTIME_DIR")
		if rt == "" {
			return ""
		}
		d = filepath.Join(rt, d)
	}
	if fi, err := os.Stat(d); d == "" || err != nil || fi.Mode()&os.ModeSocket == 0 {
		return ""
	}
	return d
}

// Config is the owner's folder of the program's settings, which holds
// tokens and cloud keys.
func Config(home string) string { return filepath.Join(home, ".config", name.Name) }

var iniSection = regexp.MustCompile(`^\s*\[([^\]]+)\]\s*$`)

// Check reports one grant's state.
func Check(kind, value string, e Env) State {
	s := State{Grant: kind + "=" + value, State: OK}
	tilde := func(p string) string {
		if rel, err := filepath.Rel(e.Home, p); err == nil && !strings.HasPrefix(rel, "..") {
			return "~/" + rel
		}
		return p
	}
	// A grant whose thing is not there says what would make it, since the
	// grant may have come from another machine with its agent.
	present := func(p, ok, fix string) {
		if e.Exists(p) {
			s.Detail = ok
		} else {
			s.State, s.Detail = Missing, tilde(p)+" does not exist on the host; "+fix
		}
	}
	switch kind {
	case "bind":
		path, mode, _ := strings.Cut(value, ":")
		access := "read-write"
		if mode == "ro" {
			access = "read-only"
		}
		present(path, path+", "+access, "make the folder, or revoke the grant")
	case "room":
		s.Detail = "a Matrix room; the key holder joins it when the owner invites the agent"
	case "shared-room":
		s.Detail = "a Matrix room shared with the owner's other agents on this machine that hold the same grant"
	case "allow":
		s.Detail = "a standing permission, applied within seconds"
	case "gpu":
		cards, _ := filepath.Glob(filepath.Join(DevDir, "nvidia[0-9]*"))
		if _, err := os.Stat(filepath.Join(DevDir, "nvidiactl")); err != nil || len(cards) == 0 {
			s.State, s.Detail = Missing, "no NVIDIA device files in "+DevDir+" on the host (no driver loaded, or no card)"
		} else {
			s.Detail = fmt.Sprintf("the host's NVIDIA card(s), %d, read-write, shared with the host", len(cards))
		}
	case "wayland":
		switch {
		case !e.Session:
			s.Detail = "the Wayland socket of the session that starts the agent, from its next start"
		case e.Display == "":
			s.State, s.Detail = Missing, "no Wayland socket in this session; start the agent from your desktop session"
		default:
			s.Detail = e.Display + ", from the agent's next start; it can read the clipboard"
		}
	case "perf":
		b, err := os.ReadFile(PerfParanoidFile)
		level, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		switch {
		case err != nil:
			s.Detail = "the system call perf needs, from the agent's next start"
		case level >= 3:
			s.State, s.Detail = Missing, fmt.Sprintf("this kernel refuses perf to every user but root (kernel.perf_event_paranoid is %d)", level)
		default:
			s.Detail = fmt.Sprintf("the system call perf needs, from the agent's next start; kernel.perf_event_paranoid is %d", level)
		}
	case "hide":
		present(value, value+", covered in the box so that the agent cannot open it", "put it back, or revoke the grant")
	case "claude-login":
		switch {
		case e.ClaudeDir == "":
			s.Detail = "a login of its own, made in its box and kept in its record"
		case claudeLoggedIn(e.ClaudeDir):
			s.Detail = "logged in, with a login of its own, kept in its record (never shown)"
		default:
			s.State, s.Detail = Missing, "no login yet: attach a terminal to the agent and log in to Claude Code there, or revoke the grant if the agent uses a key instead"
		}
	case "sign":
		how := "git signs when asked (git commit -S)"
		if value == "always" {
			how = "git signs every commit"
		}
		s.Detail = "its own key, made at its next start; " + how
		if e.SigningPublic != nil {
			if line, err := e.SigningPublic(); err == nil {
				if f := strings.Fields(line); len(f) >= 2 {
					if blob, err := base64.StdEncoding.DecodeString(f[1]); err == nil {
						s.Detail = "its own key " + sshfilter.Fingerprint(blob) + ", held by its ssh filter; " + how
					}
				}
			}
		}
	case "memory":
		s.Detail = "its box may use at most " + value + " of memory"
	case "cpus":
		s.Detail = "its box may use at most " + value + " processor(s)' time"
	case "token":
		p := filepath.Join(Config(e.Home), "tokens", value)
		present(p, tilde(p)+", read-only", "put the token in that file, readable only by you")
	case "env":
		v, token, _ := strings.Cut(value, "=token:")
		p := filepath.Join(Config(e.Home), "tokens", token)
		present(p, fmt.Sprintf("%s set from token %s (value not shown)", v, token), "put the token in that file, readable only by you")
	case "gcp":
		p := filepath.Join(Config(e.Home), "gcp", value+".json")
		present(p, "service account key "+tilde(p)+", read-only", "put the service account's key in that file")
	case "gh":
		present(filepath.Join(e.Home, ".config", "gh"), "~/.config/gh, read-only", "log in on the host with gh auth login")
	case "glab":
		present(filepath.Join(e.Home, ".config", "glab-cli"), "~/.config/glab-cli", "log in on the host with glab auth login")
	case "aws":
		section := "profile " + value
		if value == "default" {
			section = "default"
		}
		cfg, _ := e.Read(filepath.Join(e.Home, ".aws", "config"))
		cr, _ := e.Read(filepath.Join(e.Home, ".aws", "credentials"))
		if hasSection(string(cfg), section) || hasSection(string(cr), value) {
			s.Detail = "profile " + value + " only, read-only"
		} else {
			s.State, s.Detail = Missing, "no profile "+value+" in ~/.aws; make it on the host with aws configure --profile "+value
		}
	case "ssh-key":
		p := sshfilter.PublicKeyFile(filepath.Join(e.Home, ".ssh"), value)
		if p == "" {
			s.State, s.Detail = Missing, fmt.Sprintf("no ~/.ssh/id_ed25519-%s (or id_rsa-, id_, plain) .pub on the host; "+
				"copy the key's public half there, or make a key with ssh-keygen, and load the key with ssh-add", value)
			break
		}
		file := strings.TrimSuffix(filepath.Base(p), ".pub")
		blob, err := sshfilter.PublicKeyBlob(p)
		if err != nil || e.Key == nil {
			s.Detail = file + ": its public half is in the box; your ssh agent is asked at each use"
			break
		}
		switch e.Key(sshfilter.Fingerprint(blob)) {
		case KeyUnlocked:
			s.Detail = file + ": in your ssh agent"
		case KeyLocked:
			s.State, s.Detail = Locked, file+": in your ssh agent but locked; unlock it on the host"
		case KeyAbsent:
			s.State, s.Detail = Missing, file+": not in your ssh agent; add it on the host with ssh-add"
		default:
			s.Detail = file + ": your ssh agent could not be asked"
		}
	default:
		s.State, s.Detail = Missing, "not a kind of grant this version knows"
	}
	return s
}

func hasSection(text, section string) bool {
	for _, l := range strings.Split(text, "\n") {
		if m := iniSection.FindStringSubmatch(l); m != nil && m[1] == section {
			return true
		}
	}
	return false
}

// OwnerKeys asks the owner's ssh agent about its keys, as the ssh filter
// finds it: gpg-agent says whether each key is locked, any other agent only
// whether it holds the key.
func OwnerKeys() func(fingerprint string) Key {
	socket, err := sshfilter.OwnerAgent()
	if err != nil {
		return func(string) Key { return KeyUnknown }
	}
	held, err := sshfilter.AgentFingerprints(socket)
	if err != nil {
		return func(string) Key { return KeyUnknown }
	}
	states := sshfilter.GPGKeyStates(socket)
	return func(fp string) Key {
		if st, ok := states[fp]; ok {
			if st.Unprotected || st.Cached {
				return KeyUnlocked
			}
			return KeyLocked
		}
		for _, h := range held {
			if h == fp {
				return KeyUnlocked
			}
		}
		return KeyAbsent
	}
}
