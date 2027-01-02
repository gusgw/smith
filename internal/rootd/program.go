package rootd

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"smith/internal/box"
	"smith/internal/grants"
	"smith/internal/name"
	"smith/internal/restrict"
	"smith/internal/units"
	"smith/internal/version"
)

// An agent may run a program of its owner's in its box in place of
// OpenCode: Claude Code, which the program installs from a pinned release,
// or any program the owner names. Such an agent has the box,
// the grants, the limits and the terminal of any agent, and nothing else:
// no OpenCode, no key holder, no bridge, no system accounts and no Matrix
// account of the program's making. The program brings its own messaging,
// if it has any.
//
// The exception is a Claude Code that is joined to Matrix (Program.Matrix).
// It has all that an OpenCode agent has to speak with its owner there: a
// Matrix account, a key holder and a bridge, which reaches Claude Code by a
// channel of Claude Code's (package channel).

// Program is what such an agent runs.
type Program struct {
	// Kind is ClaudeCode, or OwnProgram for a program the owner names.
	Kind string `json:"kind"`
	// Path is an own program's path, the same in the box as on the
	// machine. Claude Code's is where the pinned release is installed.
	Path string `json:"path,omitempty"`
	// Args are the program's arguments. They are not secret: they can be
	// read in the list of processes.
	Args []string `json:"args,omitempty"`
	// Matrix, for Claude Code, joins it to Matrix.
	Matrix bool `json:"matrix,omitempty"`
}

// inMatrix reports whether an agent has a Matrix account of the program's
// making, and with it a key holder and a bridge.
func (a *Agent) inMatrix() bool { return a.Program == nil || a.Program.Matrix }

// The kinds of program.
const (
	ClaudeCode = "claude"
	OwnProgram = "own"
)

// Limits on what the owner may name, as on every word the root service is
// given.
const (
	maxProgramPath = 1024
	maxProgramArgs = 64
	maxProgramArg  = 4096
	maxProgramAll  = 16 << 10
)

// plain reports whether a word for a command line is text without control
// characters, which have no place in a path or an argument and would
// spoil the status and the log.
func plain(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// check says why p cannot be an agent's program, or returns nil.
func (p *Program) check() error {
	switch p.Kind {
	case ClaudeCode:
		if p.Path != "" {
			return errors.New("no path is given for Claude Code, which is the release that this program installs")
		}
	case OwnProgram:
		switch {
		case p.Matrix:
			return errors.New("only Claude Code can be joined to Matrix; a program of your own brings its own messaging")
		case p.Path == "":
			return errors.New("the program's path is missing")
		case len(p.Path) > maxProgramPath || !plain(p.Path):
			return fmt.Errorf("%q is not a program's path: it is too long, or holds a control character", p.Path)
		case !filepath.IsAbs(p.Path) || filepath.Clean(p.Path) != p.Path:
			return fmt.Errorf("%q is not the whole path of a program, such as /usr/bin/bash", p.Path)
		}
		fi, err := os.Stat(p.Path)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			return fmt.Errorf("%s is not a program on this machine: it must be a file that may be run", p.Path)
		}
	default:
		return fmt.Errorf("%q is not a kind of program: %s or %s", p.Kind, ClaudeCode, OwnProgram)
	}
	if len(p.Args) > maxProgramArgs {
		return fmt.Errorf("a program takes at most %d arguments here", maxProgramArgs)
	}
	all := 0
	for _, a := range p.Args {
		if len(a) > maxProgramArg || !plain(a) {
			return fmt.Errorf("the argument %q is too long, or holds a control character", a)
		}
		all += len(a)
	}
	if all > maxProgramAll {
		return fmt.Errorf("the program's arguments are longer than %d bytes together", maxProgramAll)
	}
	return nil
}

// what names an agent's program for the owner.
func (s *Server) what(p *Program) string {
	if p.Kind == ClaudeCode {
		return "Claude Code " + s.claudePin().Version
	}
	return "the program " + p.Path
}

// described is what an agent runs, with its arguments, for the status.
func (s *Server) described(p *Program) string {
	if len(p.Args) == 0 {
		return s.what(p)
	}
	return s.what(p) + " with " + strings.Join(p.Args, " ")
}

// noMatrix refuses what only an agent with an OpenCode, or a key holder and
// a bridge, can do, for one that runs a program of its own.
func noMatrix(a *Agent, what string) string {
	if a.inMatrix() {
		return fmt.Sprintf("%s runs Claude Code, which has its own settings for its model, so %s", a.Name, what)
	}
	return fmt.Sprintf("%s runs a program of its own, which %s gives no OpenCode and no Matrix account, so %s", a.Name, name.Name, what)
}

// passable makes an agent's folder of records, and the folder of all of
// them, passable but not listable, so that the owner can reach the folders
// inside that are the owner's own.
func (s *Server) passable(agent string) error {
	for _, d := range []string{filepath.Dir(s.agentDir(agent)), s.agentDir(agent)} {
		if err := os.MkdirAll(d, 0o711); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o711); err != nil {
			return err
		}
	}
	return nil
}

// boxVersion is where the root service notes, for one run of a box that
// runs a program of the owner's, which release started it: such a box has
// no key holder and no bridge to say.
func (s *Server) boxVersion(agent string) string {
	return filepath.Join(s.RunDir, "boxes", agent, "version")
}

// prepareProgram writes what a box needs for one start of a program of the
// owner's, and returns the folders to bind and the supervisor's settings:
//   - the folder of granted variables and of the box's view of its grants;
//   - the box's record of what it runs, read-only, for the supervisor and
//     for the wrapped shells;
//   - the programs, read-only, with the restricting program mounted over
//     the shells and git;
//   - for Claude Code, the pinned release, and its own folder from the
//     agent's record.
func (s *Server) prepareProgram(a Agent, owner box.Owner, runDir, root string, all []grants.Grant) ([]box.Bind, []string, error) {
	secrets := filepath.Join(runDir, "secrets")
	if err := os.MkdirAll(secrets, 0o750); err != nil {
		return nil, nil, err
	}
	if err := ownedBy(secrets, 0, owner.GID, 0o750); err != nil {
		return nil, nil, err
	}
	wrapped, bash, err := wrapBinds(s.Restrict, "/", restrict.ProgramWrapped)
	if err != nil {
		return nil, nil, err
	}
	spec := box.ProgramSpec{What: s.what(a.Program), Path: a.Program.Path, Args: a.Program.Args,
		// A program that asks for the user's shell is given one that the
		// restriction is mounted over.
		Env: []string{"SHELL=" + bash}}
	binds := []box.Bind{
		{Source: secrets, Target: boxSecrets, ReadOnly: true},
		{Source: s.Supervisor, ReadOnly: true},
		{Source: s.Restrict, ReadOnly: true},
	}
	var bridge []string
	if a.Program.Matrix {
		more, env, err := s.prepareChannel(a, owner)
		if err != nil {
			return nil, nil, err
		}
		binds, bridge = append(binds, more...), env
	}
	if a.Program.Kind == ClaudeCode {
		more, err := s.prepareClaude(a, owner, root, all, bash, &spec)
		if err != nil {
			return nil, nil, err
		}
		binds = append(binds, more...)
	}
	record := filepath.Join(runDir, filepath.Base(box.Program))
	if err := os.MkdirAll(record, 0o755); err != nil {
		return nil, nil, err
	}
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	if err := replaceFile(filepath.Join(record, filepath.Base(box.ProgramFile)), b, 0, 0, 0o644); err != nil {
		return nil, nil, err
	}
	if a.Program.Matrix {
		// New at each start, and shown by what Claude Code itself starts.
		token := make([]byte, 32)
		rand.Read(token)
		if err := replaceFile(filepath.Join(record, filepath.Base(box.ChannelToken)), []byte(hex.EncodeToString(token)+"\n"), 0, owner.GID, 0o640); err != nil {
			return nil, nil, err
		}
	}
	if err := os.WriteFile(s.boxVersion(a.Name), []byte(version.Version+"\n"), 0o644); err != nil {
		return nil, nil, err
	}
	binds = append(binds, box.Bind{Source: record, Target: box.Program, ReadOnly: true})
	binds = append(binds, wrapped...)
	env := append(bridge,
		"SUPERVISOR_PROGRAM="+box.ProgramFile,
		"SUPERVISOR_RESTRICT="+s.Restrict,
		"SUPERVISOR_WORKDIR="+a.Folder,
		"SUPERVISOR_ATTACH_SOCKET="+boxAttach+"/"+units.AttachSocketName,
		"SUPERVISOR_AGENT="+a.Name,
		// bash loads the granted variables before each command, and the
		// supervisor gives them to the program.
		"BASH_ENV="+envFile,
		"SSH_AUTH_SOCK="+boxSSH+"/"+units.SSHSocketName,
	)
	return binds, env, nil
}

// prepareChannel makes the bridge's way into a box whose Claude Code is
// joined to Matrix, which only the bridge's own account may use.
func (s *Server) prepareChannel(a Agent, owner box.Owner) ([]box.Bind, []string, error) {
	if s.Accounts == nil {
		return nil, nil, nil // tests of the box alone
	}
	uid, gid, err := s.Accounts.Lookup(units.BridgeUser(a.Name))
	if err != nil {
		return nil, nil, err
	}
	if err := s.makeServerDir(a.Name, owner, gid); err != nil {
		return nil, nil, err
	}
	// The bridge's unit names this file, which for an OpenCode agent holds
	// the password of its OpenCode, and would not start without it.
	if err := replaceFile(s.BridgePassword(a.Name), []byte("none\n"), 0, 0, 0o400); err != nil {
		return nil, nil, err
	}
	return []box.Bind{{Source: s.serverDir(a.Name), Target: box.Server}},
		[]string{"SUPERVISOR_SERVER_SOCKET=" + box.Server + "/" + units.ServerSocketName, "SUPERVISOR_BRIDGE_UID=" + strconv.Itoa(uid)}, nil
}

// programGrant says why a grant cannot be given to an agent, for the kinds
// that depend on what the agent runs, or returns "".
func programGrant(a *Agent, g grants.Grant) string {
	switch {
	case !a.inMatrix() && (g.Kind == "room" || g.Kind == sharedKind):
		return noMatrix(a, "a room cannot be granted to it")
	case !a.inMatrix() && g.Kind == "allow":
		return noMatrix(a, "it has no standing permissions to give")
	case g.Kind == "claude-login" && (a.Program == nil || a.Program.Kind != ClaudeCode):
		return fmt.Sprintf("%s does not run Claude Code, so it has no login of Claude Code's to keep", a.Name)
	}
	return ""
}

// setProgram answers the request that shows or changes what an agent that
// runs a program of its own runs, from its next start. An agent keeps its
// kind: one that runs OpenCode cannot be given a program, nor Claude Code
// exchanged for another program, since each keeps different things in the
// agent's record.
func (s *Server) setProgram(d *deeds, a *Agent, p *Program) Response {
	fail := func(f string, args ...any) Response { return Response{Error: fmt.Sprintf(f, args...)} }
	if a.Program == nil {
		return fail("%s runs OpenCode, and an agent keeps the kind it was made with; make another agent for a program of your own", a.Name)
	}
	if p == nil {
		return Response{OK: true, Program: s.described(a.Program)}
	}
	if p.Kind != a.Program.Kind {
		return fail("%s runs %s, and an agent keeps the kind it was made with; make another agent for the other", a.Name, s.what(a.Program))
	}
	if err := p.check(); err != nil {
		return fail("%v", err)
	}
	// One that is joined to Matrix stays so; another can be joined later.
	p.Matrix = p.Matrix || a.Program.Matrix
	if p.Path == a.Program.Path && slices.Equal(p.Args, a.Program.Args) && p.Matrix == a.Program.Matrix {
		return Response{OK: true, Program: s.described(a.Program)}
	}
	words := fmt.Sprintf("have the box of %s run %s from its next start", a.Name, s.described(p))
	if p.Matrix && !a.Program.Matrix {
		words += ", joined to Matrix"
	}
	a.Program = p
	if err := d.do(words, func() error { return s.writeAgent(*a) }); err != nil {
		return fail("%v", err)
	}
	return Response{OK: true, Changed: true, Program: s.described(a.Program)}
}

// programStatus adds to the status of an agent that runs a program of its
// own what it runs, and, where the agent has no key holder and no bridge to
// say, which release started its box.
func (s *Server) programStatus(a Agent, st *AgentStatus) {
	st.Program, st.Matrix, st.Model = s.described(a.Program), a.Program.Matrix, ""
	if !st.Matrix {
		st.Owner = ""
	}
	if st.Running {
		if b, err := readPlain(s.boxVersion(a.Name)); err == nil {
			st.Versions["supervisor"] = strings.TrimSpace(string(b))
		}
	}
}
