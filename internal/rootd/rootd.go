// Package rootd is the root service: the only part of the program with root. It
// starts and stops boxes on request, applies grants, and writes the records
// an agent must not change: each agent's grant record and room list.
package rootd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"smith/internal/box"
	"smith/internal/config"
	"smith/internal/engine"
	"smith/internal/grants"
	"smith/internal/name"
	"smith/internal/pin"
	"smith/internal/units"
	"smith/internal/version"
)

// Request is one request, one JSON object on one line.
type Request struct {
	Op     string `json:"op"`
	Agent  string `json:"agent,omitempty"`
	Folder string `json:"folder,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Value  string `json:"value,omitempty"`
	// Owner, Token and Model are new's optional owner, when it is not the
	// installation's, the agent's own model token's name, and its model.
	Owner string `json:"owner,omitempty"`
	Token string `json:"token,omitempty"`
	Model string `json:"model,omitempty"`
	// Precision is a pin's precision, for the op "pin", whose Kind is the
	// service, or "off", and whose Value is the hosts.
	Precision string `json:"precision,omitempty"`
	// Args is a key holder command, for the op "keyholder".
	Args []string `json:"args,omitempty"`
	// Version is the command's version, which must be the root service's.
	Version string `json:"version,omitempty"`
	// Display is the Wayland socket of the session that starts the agent,
	// for the op "start": the owner's, given to an agent with the wayland
	// grant.
	Display string `json:"display,omitempty"`
	// Program, for the op "new", makes an agent that runs a program of
	// its owner's in place of OpenCode, and for the op "program" changes
	// what such an agent runs.
	Program *Program `json:"program,omitempty"`
	// Move is what the ops "export" and "import" carry, whose Kind is
	// "begin", "finish" or, for an export, "undo".
	Move *Move `json:"move,omitempty"`
	// Look, if set, asks only what the request would do (look.go).
	Look *Look `json:"look,omitempty"`
}

// Response answers it.
type Response struct {
	OK      bool     `json:"ok"`
	Error   string   `json:"error,omitempty"`
	Changed bool     `json:"changed,omitempty"`
	Live    bool     `json:"live,omitempty"`
	Grants  []string `json:"grants,omitempty"`
	// Model is the agent's model, for the op "model".
	Model string `json:"model,omitempty"`
	// Pin is the agent's pin, for the op "pin".
	Pin *Pin `json:"pin,omitempty"`
	// Version is the root service's version, for the op "version".
	Version string `json:"version,omitempty"`
	// Changes are the rooms an agent has stopped acting on, because they
	// changed unexpectedly.
	Changes []RoomChange `json:"changes,omitempty"`
	// Warnings are things the owner should know, such as a folder granted
	// to another agent too, or a granted token file that does not exist.
	Warnings []string      `json:"warnings,omitempty"`
	Agents   []AgentStatus `json:"agents,omitempty"`
	// Notes say what a change came to, where that is more than the change
	// itself: which agents now share a room.
	Notes []string `json:"notes,omitempty"`
	// Invited are the owner's invitations that an agent has not been
	// granted, for the op "invited".
	Invited []Invitation `json:"invited,omitempty"`
	// Program is what an agent runs in place of OpenCode, in words, for
	// the op "program", and what was asked after for the op "install",
	// which also says whether it is Installed.
	Program   string `json:"program,omitempty"`
	Installed bool   `json:"installed,omitempty"`
	// Release is the pinned release of it, for the command to fetch.
	Release *pin.Release `json:"release,omitempty"`
	// Export is what the beginning of the op "export" gives.
	Export *Export `json:"export,omitempty"`
	// Judge is how an agent's judge is set and what it has recorded, for
	// the op "judge".
	Judge *JudgeStatus `json:"judge,omitempty"`
	// Requests is how often each agent asked its owner, for the op
	// "requests".
	Requests []RequestCount `json:"requests,omitempty"`
	// Would is what a request that carries a Look would have done, in
	// order, each in words that go after "Would".
	Would []string `json:"would,omitempty"`
}

// AgentStatus is one agent in a status answer.
type AgentStatus struct {
	Name      string `json:"name"`
	Running   bool   `json:"running"`
	Folder    string `json:"folder"`
	KeyHolder string `json:"keyholder,omitempty"` // its service's state, such as active or failed
	Owner     string `json:"owner,omitempty"`     // its owner's Matrix id
	Model     string `json:"model,omitempty"`     // its model at the endpoint
	Pin       string `json:"pin,omitempty"`       // what its model is pinned to, if it is
	// Versions are the versions its key holder and bridge recorded when
	// they last started, by part.
	Versions map[string]string `json:"versions,omitempty"`
	// Stopped counts the rooms it has stopped acting on until the owner
	// accepts how they changed.
	Stopped int    `json:"stopped,omitempty"`
	Bridge  string `json:"bridge,omitempty"`
	Enabled bool   `json:"enabled,omitempty"`
	// IdentityChanged is set while its owner's Matrix identity is not the
	// one that the owner confirmed by emoji, so that it says nothing.
	IdentityChanged bool `json:"identity_changed,omitempty"`
	// Open are paths hidden from it that nothing covers in its running
	// box.
	Open []string `json:"open,omitempty"`
	// SelfCheck is what the key holder's last self-check found; nil if it
	// has not run.
	SelfCheck *SelfCheck `json:"self_check,omitempty"`
	// Matrix is set for one that runs Claude Code and is joined to Matrix.
	Matrix bool `json:"matrix,omitempty"`
	// Program is what it runs in place of OpenCode, in words; empty for an
	// agent that runs OpenCode. Such an agent has no key holder, bridge,
	// owner in Matrix or model.
	Program string `json:"program,omitempty"`
	// Moved is set for an agent that was exported to move to another
	// machine, and Importing, the archive's SHA-256, for one whose import
	// here was not finished. Neither can be started.
	Moved     *Moved `json:"moved,omitempty"`
	Importing string `json:"importing,omitempty"`
	// Judge is "record" for one whose requests a judge records what it
	// would have decided about, and JudgeRunning its service's state.
	Judge        string `json:"judge,omitempty"`
	JudgeRunning string `json:"judge_running,omitempty"`
}

// SelfCheck is the key holder's last self-check, from audit.json beside its
// store (matrix/keyholder/src/audit.rs).
type SelfCheck struct {
	CheckedAtMS  int64            `json:"checked_at_ms"`
	EverySecs    int64            `json:"every_secs"`
	Stuck        []SelfCheckFound `json:"stuck"`
	Missing      []SelfCheckFound `json:"missing"`
	MissingTotal int64            `json:"missing_total"`
	Error        string           `json:"error,omitempty"`
	// Late is set by the root service: the check has not run for three of
	// its intervals while the key holder is active, which is a failure.
	Late bool `json:"late,omitempty"`
}

// SelfCheckFound is one message the check found stuck or missing.
type SelfCheckFound struct {
	Room       string `json:"room"`
	EventID    string `json:"event_id"`
	WaitedSecs int64  `json:"waited_secs"`
}

// Agent is an agent's own record, written when it is made.
type Agent struct {
	Name   string `json:"name"`
	User   string `json:"user"`
	Folder string `json:"folder"`
	// Port is the agent's OpenCode server's port on 127.0.0.1.
	Port int `json:"port"`
	// ModelToken names the agent's own model token under the configuration
	// folder's tokens; empty means the installation's default.
	ModelToken string `json:"model_token,omitempty"`
	// Model is the agent's own model at the endpoint; empty means the
	// installation's default. Through a gateway that names models by
	// project, it decides which project pays.
	Model string `json:"model,omitempty"`
	// Account is the agent's Matrix id, as the homeserver reported it at
	// login.
	Account string `json:"account,omitempty"`
	// Owner is the agent's owner, when it is not the installation's.
	Owner string `json:"owner,omitempty"`
	// Pin keeps the agent's model to particular hosts behind a router.
	Pin *Pin `json:"pin,omitempty"`
	// Program is what the agent runs in place of OpenCode, if it does.
	Program *Program `json:"program,omitempty"`
	// Moved marks an agent that was exported to move to another machine,
	// and Importing, the SHA-256 of its archive, one whose import here is
	// not finished (move.go). Neither is started.
	Moved     *Moved `json:"moved,omitempty"`
	Importing string `json:"importing,omitempty"`
	// Judge is JudgeRecord for an agent whose permission requests a judge
	// records what it would have decided about; empty for none.
	Judge string `json:"judge,omitempty"`
}

// OwnerOf is the agent's owner: its own, or the installation's.
func (s *Server) OwnerOf(a Agent) string {
	if a.Owner != "" || s.Config == nil {
		return a.Owner
	}
	return s.Config.Owner
}

// ModelOf is the agent's model: its own, or the installation's default.
func (s *Server) ModelOf(a Agent) string {
	if a.Model != "" || s.Config == nil {
		return a.Model
	}
	return s.Config.Model.Name
}

// modelName is a model's name at an endpoint, such as team-a/devstral.
var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)

// Runner runs a command, as engine.Runner does.
type Runner interface {
	Run(ctx context.Context, argv ...string) ([]byte, error)
}

// Caller is who sent a request.
type Caller struct {
	UID, GID uint32
	PID      int32
}

// Server serves requests.
type Server struct {
	Engine   engine.Engine
	StateDir string // name.StateDir()
	RunDir   string // name.RuntimeDir()
	GroupID  int    // the program's group; its members may use the service
	// Config is the installation's configuration.
	Config *config.Config
	// Supervisor is the supervisor program, which runs first in each box
	// and starts OpenCode.
	Supervisor string
	// Restrict is the program that restricts OpenCode and the agent's
	// commands inside each box.
	Restrict string
	// TokensDir holds each agent's own model token, by name.
	TokensDir string
	// Accounts makes each agent's system accounts; nil in tests of the box
	// alone.
	Accounts Accounts
	// Standing is the file of the owner's standing instructions; empty is
	// its place in the configuration folder.
	Standing string
	// DevDir is where the host's device files are; empty is /dev.
	DevDir string
	// Units starts and stops the agent's key holder and bridge, and runs
	// key holder commands; nil in tests of the box alone.
	Units Runner
	// StartCheck is how long a box is watched after it starts, for a sign
	// that it stays up or that it has stopped; zero looks once.
	StartCheck time.Duration
	// LibDir is where the programs are installed.
	LibDir string
	// Now is the time; nil means the clock.
	Now func() time.Time
	// Command is what runs in an agent's box: the supervisor, unless a test
	// sets something else.
	Command func(a Agent) []string
	// InBox reports whether a process is inside a box; tests replace it.
	InBox func(pid int32) bool
	// atKeys holds the agents whose keys a key holder command is using,
	// with the command.
	atKeys sync.Map
	// judgeTrouble holds, for an agent whose judge could not be set up,
	// why.
	judgeTrouble sync.Map
	// Users looks up an account; tests replace it.
	Users func(uid uint32) (*user.User, error)
	// OwnerAccount looks up the account an agent runs as; nil means
	// user.Lookup. Tests replace it to give the owner a home of their own.
	OwnerAccount func(username string) (*user.User, error)

	// CoversChanged tells KeepCovered to look again; nil if it does not
	// run. It must hold one sign.
	CoversChanged chan struct{}
	// ClaudeCode is the release of Claude Code to install and run; nil
	// means the pinned one. Tests give another.
	ClaudeCode *pin.Release

	mu sync.Mutex // one change at a time
}

var matrixID = regexp.MustCompile(`^@[a-z0-9._=/+-]+:[A-Za-z0-9.-]+(:[0-9]+)?$`)

// localPart is a Matrix id's local part, or a bare name as it is.
func localPart(id string) string {
	id = strings.TrimPrefix(id, "@")
	l, _, _ := strings.Cut(id, ":")
	return strings.ToLower(l)
}

// accountUser names another agent that uses the account, or returns "".
// One installation uses one homeserver, so a bare name matches by its local
// part.
func (s *Server) accountUser(agent, account string) string {
	entries, _ := os.ReadDir(filepath.Join(s.StateDir, "agents"))
	for _, e := range entries {
		if e.Name() == agent {
			continue
		}
		if a, err := s.readAgent(e.Name()); err == nil && a.Account != "" && localPart(a.Account) == localPart(account) {
			return a.Name
		}
	}
	return ""
}

// writeAgent rewrites an agent's record.
func (s *Server) writeAgent(a Agent) error {
	b, _ := json.MarshalIndent(a, "", "  ")
	path := filepath.Join(s.agentDir(a.Name), "agent.json")
	if err := os.WriteFile(path+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// Agent names are short, so that their accounts fit the 32 characters
// account names allow. The box's machine and host name is the agent's name
// after the program's and a dot (name.Machine), which systemd-nspawn checks
// as a host name (hostname_is_valid in systemd's
// src/basic/hostname-util.c): each part may begin with a digit but may not
// end with a hyphen. A name must also hold a letter, because a host name's
// last part should not be all digits.
var (
	agentName   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])?$`)
	agentLetter = regexp.MustCompile(`[a-z]`)
	// knownName is the looser form an existing agent's name is read in, so
	// that one made under an earlier rule, such as a name ending in a
	// hyphen, can still be seen and removed.
	knownName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,19}$`)
)

// nameProblem says why a is not an agent name, or nothing if it is one. A
// name refused only for its capitals is offered in lower case.
func nameProblem(a string) string {
	if agentName.MatchString(a) && agentLetter.MatchString(a) {
		return ""
	}
	why := fmt.Sprintf("%q is not an agent name: up to 20 lower-case letters, digits and dashes, beginning and ending with a letter or digit, with at least one letter", a)
	if lower := strings.ToLower(a); lower != a && nameProblem(lower) == "" {
		why += fmt.Sprintf("; %q would do", lower)
	}
	return why
}

func (s *Server) agentDir(a string) string { return filepath.Join(s.StateDir, "agents", a) }

// record is an agent's grant record. Its room list is readable by the key
// holder's account and its standing permissions by the bridge's.
func (s *Server) record(a string) *grants.Record {
	r := &grants.Record{Dir: s.agentDir(a)}
	if s.Accounts != nil {
		if _, gid, err := s.Accounts.Lookup(units.KeyHolderUser(a)); err == nil {
			r.RoomsGroup = gid
		}
		if _, gid, err := s.Accounts.Lookup(units.BridgeUser(a)); err == nil {
			r.AllowsGroup = gid
		}
	}
	// The owner's ssh filter reads the ssh keys with the owner's group.
	if ag, err := s.readAgent(a); err == nil {
		if o, err := s.owner(*ag); err == nil {
			r.SSHKeysGroup = o.GID
		}
	}
	return r
}

func (s *Server) readAgent(a string) (*Agent, error) {
	if !knownName.MatchString(a) {
		return nil, errors.New(nameProblem(a))
	}
	b, err := os.ReadFile(filepath.Join(s.agentDir(a), "agent.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("there is no agent called %s", a)
	}
	if err != nil {
		return nil, err
	}
	var ag Agent
	return &ag, json.Unmarshal(b, &ag)
}

// Handle answers one request from a caller already checked.
func (s *Server) Handle(ctx context.Context, c Caller, r Request) Response {
	if r.Look != nil && !slices.Contains(looked, r.Op) {
		return Response{Error: fmt.Sprintf("the request %q cannot be asked only what it would do; nothing was done", r.Op)}
	}
	// What is passed with this request is read from its connection
	// (serve), and holds up no other request.
	if r.Op == "install" {
		return s.install(r, nil)
	}
	d := &deeds{look: r.Look}
	resp := s.handle(ctx, c, r, d)
	if resp.OK {
		resp.Would = d.would
	}
	return resp
}

// handle is Handle for every request but the installing of a program. What
// it does to the machine, it does through d.
func (s *Server) handle(ctx context.Context, c Caller, r Request, d *deeds) Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(f string, a ...any) Response { return Response{Error: fmt.Sprintf(f, a...)} }
	switch {
	case d.looking():
	case r.Op == "start", r.Op == "grant", r.Op == "revoke":
		defer func() {
			select {
			case s.CoversChanged <- struct{}{}:
			default:
			}
		}()
	}
	switch r.Op {
	case "version":
		return Response{OK: true, Version: version.Version}

	case "new":
		if p := nameProblem(r.Agent); p != "" {
			return fail("%s", p)
		}
		dropped, err := s.dropUnfinished(d, r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		// An agent that has moved away, or has not finished arriving, is
		// not taken up as one half made.
		if a, err := s.readAgent(r.Agent); err == nil && held(a) != "" {
			return fail("%s", held(a))
		}
		if _, err := os.Stat(s.agentDir(r.Agent)); err == nil && !dropped {
			return fail("there is already an agent called %s", r.Agent)
		}
		u, err := s.Users(c.UID)
		if err != nil {
			return fail("cannot find the caller's account: %v", err)
		}
		if c.UID == 0 {
			return fail("make agents as the owner, not as root: the agent runs with the maker's user id")
		}
		folder := filepath.Clean(r.Folder)
		if fi, err := os.Stat(folder); err != nil || !fi.IsDir() || !filepath.IsAbs(folder) {
			return fail("the folder %q is not an absolute path to a folder", r.Folder)
		}
		if r.Program != nil {
			// A program of the owner's in place of OpenCode: no model, and
			// unless it is joined to Matrix no owner there and no accounts.
			if r.Owner != "" && !r.Program.Matrix || r.Model != "" || r.Token != "" {
				return fail("an agent that runs a program of its own has no owner in Matrix and no model of %s's; leave them out", name.Name)
			}
			if r.Owner != "" && !matrixID.MatchString(r.Owner) {
				return fail("%q is not a Matrix id such as @you:example.org", r.Owner)
			}
			if err := r.Program.check(); err != nil {
				return fail("%v", err)
			}
			made := Agent{Name: r.Agent, User: u.Username, Folder: folder, Owner: r.Owner, Program: r.Program}
			if err := d.do(fmt.Sprintf("make the record of %s, whose box runs %s in %s", r.Agent, s.described(r.Program), folder), func() error {
				if err := s.passable(r.Agent); err != nil {
					return err
				}
				return s.writeAgent(made)
			}); err != nil {
				return fail("%v", err)
			}
			g, _ := grants.Parse("bind", folder)
			given := []grants.Grant{g}
			if r.Program.Kind == ClaudeCode {
				// As the folder is granted: Claude Code may keep the login
				// that the owner makes in the box.
				given = append(given, grants.Grant{Kind: "claude-login", Value: "true"})
			}
			for _, x := range given {
				if err := d.do(fmt.Sprintf("grant %s %s", r.Agent, x), func() error {
					_, err := s.record(r.Agent).Change(true, x, fmt.Sprintf("new by uid %d", c.UID))
					return err
				}); err != nil {
					return fail("%v", err)
				}
			}
			if made.inMatrix() {
				if err := d.do(newAccounts(r.Agent), func() error { return s.setUpServices(ctx, made) }); err != nil {
					return fail("%v", err)
				}
			}
			return Response{OK: true, Changed: true, Warnings: s.sharedFolders(r.Agent, g)}
		}
		if r.Owner != "" && !matrixID.MatchString(r.Owner) {
			return fail("%q is not a Matrix id such as @you:example.org", r.Owner)
		}
		if r.Model != "" && !modelName.MatchString(r.Model) {
			return fail("%q is not a model's name, such as team-a/devstral", r.Model)
		}
		if r.Model == "" && s.Config != nil && s.Config.Model.Name == "" {
			return fail("there is no default model; name the agent's model with --model")
		}
		if r.Token != "" {
			if _, err := grants.Parse("token", r.Token); err != nil {
				return fail("%v", err)
			}
			if _, err := os.Stat(filepath.Join(s.TokensDir, r.Token)); err != nil {
				return fail("there is no model token of the name given in %s; put it there first, as root", s.TokensDir)
			}
		}
		made := Agent{Name: r.Agent, User: u.Username, Folder: folder, Owner: r.Owner, ModelToken: r.Token, Model: r.Model}
		if err := d.do(fmt.Sprintf("make the record of %s, which works in %s with the model %s", r.Agent, folder, s.ModelOf(made)), func() error {
			if err := os.MkdirAll(s.agentDir(r.Agent), 0o700); err != nil {
				return err
			}
			if made.Port, err = s.allocatePort(); err != nil {
				return err
			}
			b, _ := json.MarshalIndent(made, "", "  ")
			return os.WriteFile(filepath.Join(s.agentDir(r.Agent), "agent.json"), b, 0o600)
		}); err != nil {
			return fail("%v", err)
		}
		g, _ := grants.Parse("bind", folder)
		if err := d.do(fmt.Sprintf("grant %s %s", r.Agent, g), func() error {
			_, err := s.record(r.Agent).Change(true, g, fmt.Sprintf("new by uid %d", c.UID))
			return err
		}); err != nil {
			return fail("%v", err)
		}
		if err := d.do(newAccounts(r.Agent), func() error { return s.setUpServices(ctx, made) }); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Changed: true, Warnings: s.sharedFolders(r.Agent, g)}

	case "start":
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		// Check before building anything: building the root replaces the
		// folder a running box uses.
		if running, _ := s.Engine.Running(ctx, name.Machine(a.Name)); running && !d.stopped() {
			return fail("%s is already running", r.Agent)
		}
		// An agent that has moved to another machine is not started here,
		// by its owner or at boot; nor is one that has not finished
		// arriving. A start ends an export that is under way.
		if why := held(a); why != "" {
			return fail("%s", why)
		}
		// Two programs on the same keys spoil what each is doing.
		if at, busy := s.atKeys.Load(a.Name); busy {
			if at == "verify" {
				return fail("%s is comparing emoji with you; finish that first, or press Ctrl-C where %s verify runs", a.Name, name.Command())
			}
			return fail("another command is at work on the keys of %s; let it finish first", a.Name)
		}
		if _, err := os.Lstat(s.passFile(a.Name)); err == nil {
			d.do(fmt.Sprintf("end an export of %s that is under way", a.Name), func() error { return os.Remove(s.passFile(a.Name)) })
		}
		// The port is an OpenCode agent's, and the accounts and the two
		// services beside the box those of one that is in Matrix.
		moved := ""
		matrix := s.Units != nil && a.inMatrix()
		if a.Program == nil {
			if moved, err = s.movePort(d, a); err != nil {
				return fail("%v", err)
			}
		}
		if a.inMatrix() {
			if err := d.do(fmt.Sprintf("write the settings of the key holder and the bridge of %s afresh, from the configuration", a.Name),
				func() error { return s.setUpServices(ctx, *a) }); err != nil {
				return fail("%v", err)
			}
		}
		doubt := ""
		if matrix {
			why := ""
			if d.looking() {
				why, doubt = s.readyByRecord(d, a)
			} else {
				why = s.notReady(ctx, a.Name)
			}
			if why != "" {
				return fail("%s is not ready: %s; run %s new %s to finish setting it up", a.Name, why, name.Command(), a.Name)
			}
		}
		var spec box.Spec
		var warnings []string
		if d.looking() {
			warnings, err = s.lookAtSpec(d, *a, r.Display)
		} else {
			spec, warnings, err = s.spec(*a, r.Display)
		}
		if err != nil {
			return fail("%v", err)
		}
		for _, w := range []string{moved, doubt} {
			if w != "" {
				warnings = append(warnings, w)
			}
		}
		// The agents it shares a room with may have changed since it last
		// ran, or their identities.
		shares := s.sharedOf(a.Name)
		began := time.Now()
		if err := d.do(fmt.Sprintf("start the box of %s, made afresh with what it is granted", a.Name), func() error {
			for _, w := range warnings {
				log.Printf("starting %s: %s", a.Name, w)
			}
			s.writeView(a.Name)
			if matrix && len(shares) > 0 {
				s.writeShared(ctx, shares)
			}
			// The last run's socket would pass for this one's.
			os.Remove(s.provedSign(a.Name))
			began = time.Now()
			return s.Engine.Start(ctx, spec)
		}); err != nil {
			if errors.Is(err, engine.ErrRunning) {
				return fail("%s is already running", r.Agent)
			}
			return fail("%v", err)
		}
		if matrix {
			// The judge, if the agent has one, before the bridge that
			// tells it of requests.
			for _, w := range s.startJudge(ctx, d, *a) {
				log.Printf("starting %s: %s", a.Name, w)
				warnings = append(warnings, w)
			}
			if err := d.do(fmt.Sprintf("start the key holder and the bridge of %s", a.Name), func() error {
				out, err := s.Units.Run(ctx, "systemctl", "start", name.KeyHolder()+"@"+r.Agent+".socket",
					name.KeyHolder()+"@"+r.Agent+".service", name.Bridge()+"@"+r.Agent+".service")
				if err != nil {
					return fmt.Errorf("the box started, but its key holder or bridge did not: %v: %s", err, strings.TrimSpace(string(out)))
				}
				return nil
			}); err != nil {
				return fail("%v", err)
			}
		}
		if d.looking() {
			return Response{OK: true, Changed: true, Warnings: warnings}
		}
		// A box that cannot run its agent safely stops within a moment of
		// starting, as when the kernel lacks what the restriction needs.
		// That is said here, with the box's own reason, and its key holder
		// and bridge are not left running without it.
		if stopped, why := s.stoppedAtOnce(ctx, r.Agent, began); stopped {
			if matrix {
				s.Units.Run(ctx, "systemctl", "stop", name.Bridge()+"@"+r.Agent+".service",
					name.KeyHolder()+"@"+r.Agent+".service", name.KeyHolder()+"@"+r.Agent+".socket")
				s.stopJudge(ctx, d, *a)
			}
			return fail("%s stopped as soon as it started: %s; %s logs %s shows more, and %s doctor checks the machine",
				r.Agent, why, name.Command(), r.Agent, name.Command())
		}
		// A key holder from before there were shared rooms records its own
		// identity only now that it runs, and the others need it.
		if matrix && len(shares) > 0 {
			_, more := s.writeShared(ctx, shares)
			warnings = append(warnings, more...)
		}
		return Response{OK: true, Changed: true, Warnings: warnings}

	case "stop":
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		if s.Units != nil && a.inMatrix() && (!d.looking() || s.servicesUp(ctx, a.Name)) {
			d.do(fmt.Sprintf("stop the key holder and the bridge of %s", r.Agent), func() error {
				s.Units.Run(ctx, "systemctl", "stop", name.Bridge()+"@"+r.Agent+".service",
					name.KeyHolder()+"@"+r.Agent+".service", name.KeyHolder()+"@"+r.Agent+".socket")
				return nil
			})
		}
		if s.Units != nil && a.inMatrix() {
			s.stopJudge(ctx, d, *a)
		}
		running, _ := s.Engine.Running(ctx, name.Machine(r.Agent))
		if !running {
			return Response{OK: true}
		}
		if err := d.do(fmt.Sprintf("stop the box of %s, and every process in it", r.Agent), func() error {
			if err := s.Engine.Stop(ctx, name.BoxUnit(r.Agent)); err != nil {
				return err
			}
			os.RemoveAll(filepath.Join(s.RunDir, "boxes", r.Agent))
			return nil
		}); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Changed: true}

	case "model":
		// The agent's own model, from its next start; empty asks only.
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		if a.Program != nil {
			return fail("%s", noMatrix(a, "it has no model here to show or change"))
		}
		if r.Value == "" || r.Value == a.Model {
			return Response{OK: true, Model: s.ModelOf(*a)}
		}
		if !modelName.MatchString(r.Value) {
			return fail("%q is not a model's name, such as team-a/devstral", r.Value)
		}
		was := s.ModelOf(*a)
		a.Model = r.Value
		if err := d.do(fmt.Sprintf("have %s use the model %s from its next start, where it uses %s now", a.Name, a.Model, orNone(was)),
			func() error { return s.writeAgent(*a) }); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Changed: true, Model: a.Model}

	case "judge":
		// How the agent's judge is set, from its next start; no Value asks
		// only, and says what the judge has recorded.
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		return s.judgeOp(ctx, d, a, r.Value)

	case "pin":
		// The agent's pin, from its next start; no Kind asks only.
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		if a.Program != nil {
			return fail("%s", noMatrix(a, "it has no model here to pin"))
		}
		var p *Pin
		switch r.Kind {
		case "":
			return Response{OK: true, Pin: a.Pin}
		case "off":
		default:
			if p, err = newPin(r.Kind, r.Value, r.Precision); err != nil {
				return fail("%v", err)
			}
		}
		if reflect.DeepEqual(a.Pin, p) {
			return Response{OK: true, Pin: a.Pin}
		}
		a.Pin = p
		words := fmt.Sprintf("end the pin of the model of %s from its next start", a.Name)
		if p != nil {
			words = fmt.Sprintf("pin the model of %s to %s, from its next start", a.Name, p)
		}
		if err := d.do(words, func() error { return s.writeAgent(*a) }); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Changed: true, Pin: a.Pin}

	case "program":
		// What an agent runs in place of OpenCode, from its next start; no
		// Program asks only.
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		return s.setProgram(d, a, r.Program)

	case "enable", "disable":
		if _, err := s.readAgent(r.Agent); err != nil {
			return fail("%v", err)
		}
		if s.Units == nil {
			return fail("units are not managed here")
		}
		words := map[string]string{"enable": "have %s start when this machine does", "disable": "no longer have %s start when this machine does"}[r.Op]
		if err := d.do(fmt.Sprintf(words, r.Agent), func() error {
			if out, err := s.Units.Run(ctx, "systemctl", r.Op, units.AgentUnit(r.Agent)); err != nil {
				return fmt.Errorf("%s %s: %v: %s", r.Op, r.Agent, err, strings.TrimSpace(string(out)))
			}
			return nil
		}); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Changed: true}

	case "remove":
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		if running, _ := s.Engine.Running(ctx, name.Machine(r.Agent)); running {
			return fail("%s is running; stop it first", r.Agent)
		}
		// A judge left running would keep its account from being removed.
		s.stopJudge(ctx, d, *a)
		// Left enabled, it would fail at every boot, and a new agent of the
		// same name would start at boot unasked.
		if s.Units != nil {
			d.do(fmt.Sprintf("no longer have %s start when this machine does, if it did", r.Agent), func() error {
				if out, err := s.Units.Run(ctx, "systemctl", "disable", units.AgentUnit(r.Agent)); err != nil {
					log.Printf("ending %s's start at boot: %v: %s", r.Agent, err, strings.TrimSpace(string(out)))
				}
				return nil
			})
		}
		shares := s.sharedOf(r.Agent)
		// The command line has signed the agent's device out of Matrix.
		if err := d.do(fmt.Sprintf("delete the record of %s, %s, with %s", r.Agent, s.agentDir(r.Agent), kept(a)),
			func() error { return os.RemoveAll(s.agentDir(r.Agent)) }); err != nil {
			return fail("%v", err)
		}
		// The agents it shared a room with no longer take it for one of
		// the owner's.
		if len(shares) > 0 {
			d.do(fmt.Sprintf("take %s off the lists of the agents that it shares a room with", r.Agent), func() error {
				s.writeShared(ctx, shares)
				return nil
			})
		}
		accounts := fmt.Sprintf("remove the accounts on this machine that the key holder and the bridge of %s run as", r.Agent)
		if _, err := os.Lstat(s.judgeDir(r.Agent)); err == nil {
			accounts = fmt.Sprintf("remove the accounts on this machine that the key holder, the bridge and the judge of %s run as", r.Agent)
		}
		if s.Accounts != nil && (!d.looking() || a.inMatrix()) {
			if err := d.do(accounts, func() error {
				for _, u := range []string{units.KeyHolderUser(r.Agent), units.BridgeUser(r.Agent), units.JudgeUser(r.Agent)} {
					if err := s.Accounts.Remove(ctx, u); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return fail("%v", err)
			}
		}
		if !d.looking() {
			os.RemoveAll(filepath.Join(s.RunDir, "boxes", r.Agent))
			os.RemoveAll(s.judgeRunDir(r.Agent))
			os.RemoveAll(s.sshDir(r.Agent))
			os.RemoveAll(s.attachDir(r.Agent))
			os.RemoveAll(s.serverDir(r.Agent))
		}
		return Response{OK: true, Changed: true}

	case "export":
		return s.export(ctx, d, r)

	case "import":
		return s.importAgent(ctx, d, c, r)

	case "status":
		entries, _ := os.ReadDir(filepath.Join(s.StateDir, "agents"))
		var out []AgentStatus
		for _, e := range entries {
			a, err := s.readAgent(e.Name())
			if err != nil {
				continue
			}
			running, _ := s.Engine.Running(ctx, name.Machine(a.Name))
			st := AgentStatus{Name: a.Name, Running: running, Folder: a.Folder, Owner: s.OwnerOf(*a),
				Model: s.ModelOf(*a), Stopped: len(s.roomChanges(a.Name)), Versions: map[string]string{},
				Moved: a.Moved, Importing: a.Importing, Judge: a.Judge}
			if a.Pin != nil {
				st.Pin = a.Pin.String()
			}
			if a.Program != nil {
				s.programStatus(*a, &st)
			}
			for part, dir := range map[string]string{"key holder": "keyholder", "bridge": "bridge"} {
				if b, err := readPlain(filepath.Join(s.agentDir(a.Name), dir, "version")); err == nil {
					st.Versions[part] = strings.TrimSpace(string(b))
				}
			}
			if s.Units != nil {
				state := func(unit string) string {
					o, _ := s.Units.Run(ctx, "systemctl", "is-active", unit)
					return strings.TrimSpace(string(o))
				}
				if a.inMatrix() {
					st.KeyHolder = state(name.KeyHolder() + "@" + a.Name + ".service")
					st.Bridge = state(name.Bridge() + "@" + a.Name + ".service")
				}
				if a.Judge != "" {
					st.JudgeRunning = state(units.JudgeUnit(a.Name))
				}
				o, _ := s.Units.Run(ctx, "systemctl", "is-enabled", units.AgentUnit(a.Name))
				st.Enabled = strings.TrimSpace(string(o)) == "enabled"
			}
			if a.inMatrix() {
				st.SelfCheck = s.selfCheck(a.Name, st.KeyHolder)
			}
			if _, err := os.Lstat(filepath.Join(s.agentDir(a.Name), "keyholder", "identity-changed")); err == nil {
				st.IdentityChanged = true
			}
			if running {
				st.Open = s.open(ctx, *a)
			}
			out = append(out, st)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return Response{OK: true, Agents: out}

	case "requests":
		return s.countRequests(r.Agent)

	case "account":
		// Kind "check" asks, before a login, whether another agent uses the
		// account; "set" records the id the homeserver reported after it.
		a, err := s.readAgent(r.Agent)
		if d.looking() && r.Kind == "check" && nameProblem(r.Agent) == "" {
			a, err = &Agent{Name: r.Agent}, nil // it would have been made, or joined to Matrix, by now
		}
		if err != nil {
			return fail("%v", err)
		}
		if !a.inMatrix() {
			return fail("%s", noMatrix(a, "no account is recorded for it"))
		}
		if other := s.accountUser(r.Agent, r.Value); other != "" {
			return fail("the account %s is already used by the agent %s; each agent needs an account of its own", r.Value, other)
		}
		if r.Kind == "set" {
			if !matrixID.MatchString(r.Value) {
				return fail("%q is not a Matrix id such as @agent:example.org", r.Value)
			}
			if d.looking() && a.Account == r.Value {
				return Response{OK: true}
			}
			a.Account = r.Value
			if err := d.do(fmt.Sprintf("record that the Matrix account of %s is %s", a.Name, a.Account), func() error { return s.writeAgent(*a) }); err != nil {
				return fail("%v", err)
			}
			return Response{OK: true, Changed: true}
		}
		return Response{OK: true}

	case "changes":
		if _, err := s.readAgent(r.Agent); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Changes: s.roomChanges(r.Agent)}

	case "invited":
		if _, err := s.readAgent(r.Agent); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Invited: s.invited(r.Agent)}

	case "accept":
		// Value is the digest of the state the owner was shown; only that
		// state is accepted.
		if _, err := s.readAgent(r.Agent); err != nil {
			return fail("%v", err)
		}
		for _, c := range s.roomChanges(r.Agent) {
			if c.Digest == r.Value {
				if err := d.do(fmt.Sprintf("accept the change to the room %s, so that %s acts there again", strconv.QuoteToGraphic(c.Room), r.Agent),
					func() error { return s.accept(r.Agent, c) }); err != nil {
					return fail("%v", err)
				}
				return Response{OK: true, Changed: true}
			}
		}
		return fail("that change is no longer the one waiting; run %s accept %s again to see the room as it is now", name.Command(), r.Agent)

	case "pass-on":
		// Value is the agent that confirmed the owner's identity.
		changed, err := s.passOn(ctx, d, r.Value, r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Changed: changed}

	case "grants":
		if _, err := s.readAgent(r.Agent); err != nil {
			return fail("%v", err)
		}
		all, err := s.grantsOf(d, r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		resp := Response{OK: true}
		for _, g := range all {
			resp.Grants = append(resp.Grants, g.String())
		}
		return resp

	case "grant", "revoke":
		a, err := s.readAgent(r.Agent)
		if err != nil {
			return fail("%v", err)
		}
		g, err := grants.Parse(r.Kind, r.Value)
		if err != nil {
			return fail("%v", err)
		}
		if r.Op == "grant" && s.misplaced(r.Kind, r.Value) {
			return fail("what was given looks like a token itself, and not the name of the file in %s that holds it; nothing was recorded", s.TokensDir)
		}
		if why := programGrant(a, g); why != "" && r.Op == "grant" {
			return fail("%s", why)
		}
		if o, err := s.owner(*a); err == nil && r.Op == "grant" && a.Program != nil && a.Program.Kind == ClaudeCode &&
			g.Kind == "bind" && g.Folder() == filepath.Join(o.Home, ".claude") {
			return fail("in the box, %s has a folder of its own for Claude Code in the place of %s; grant the folders in it that the agent needs, such as %s/skills",
				a.Name, g.Folder(), g.Folder())
		}
		if g.Kind == "bind" {
			path, _, _ := strings.Cut(g.Value, ":")
			if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
				return fail("%s is not a folder on this machine", path)
			}
		}
		add := r.Op == "grant"
		before, _ := s.grantsOf(d, r.Agent)
		if why := otherRoomGrant(a.Name, before, g); why != "" && add {
			return fail("%s", why)
		}
		if g.Kind == "hide" && add {
			if why := hideable(*a, before, g.Value); why != "" {
				return fail("%s", why)
			}
		}
		if path := granted(g); add && path != "" {
			if _, err := s.realPath(path); err != nil {
				return fail("%v; give the path that it leads to", err)
			}
		}
		if add && slices.Contains(grants.Single, g.Kind) {
			// One of these to an agent: the new value replaces the old.
			for _, old := range before {
				if old.Kind == g.Kind && old != g {
					if err := d.do(fmt.Sprintf("take %s from %s, which %s replaces", old, r.Agent, g), func() error {
						_, err := s.record(r.Agent).Change(false, old, fmt.Sprintf("replaced by %s, by uid %d", g, c.UID))
						return err
					}); err != nil {
						return fail("%v", err)
					}
				}
			}
		}
		after, changed := grants.With(before, add, g)
		if !d.looking() {
			if changed, err = s.record(r.Agent).Change(add, g, fmt.Sprintf("%s by uid %d", r.Op, c.UID)); err != nil {
				return fail("%v", err)
			}
		}
		replaced := add && slices.ContainsFunc(before, func(x grants.Grant) bool { return grants.SameFolder(x, g) })
		live, warnings := s.applyLive(ctx, d, r.Agent, after, g, add, changed, replaced)
		if add && changed && g.Kind == "bind" {
			warnings = append(warnings, s.sharedFolders(r.Agent, g)...)
		}
		if changed && d.looking() {
			d.would = append(d.would, grantWords(r.Agent, g, add, live))
		} else if changed {
			s.writeView(r.Agent)
		}
		// The lists are written again even if the grant was there already,
		// so that granting a room again brings them up to date.
		var notes []string
		if g.Kind == sharedKind && !d.looking() {
			var more []string
			notes, more = s.writeShared(ctx, []string{g.Value}, r.Agent)
			warnings = append(warnings, more...)
		}

		return Response{OK: true, Changed: changed, Live: live, Warnings: warnings, Notes: notes}
	}
	return fail("unknown request %q", r.Op)
}

// misplaced reports whether a grant gives a secret itself where the name of
// its file belongs, as far as its form shows, and no file has that name.
func (s *Server) misplaced(kind, value string) bool {
	if !grants.Secret(kind, value) {
		return false
	}
	_, err := os.Lstat(filepath.Join(s.TokensDir, strings.TrimPrefix(value[strings.Index(value, "=")+1:], "token:")))
	return err != nil
}

// applyLive applies a grant to a running box where the system allows:
// folders through systemd-machined, files and variables at once, rooms when
// the key holder next reads its list, standing permissions when the bridge
// next reads them, within seconds. Others wait for the next start. replaced
// says that a granted folder had the other mode until now.
//
// all are the agent's grants with the change made. In a look, each kind
// stops short of its deed, and answers as if that had succeeded.
func (s *Server) applyLive(ctx context.Context, d *deeds, agent string, all []grants.Grant, g grants.Grant, add, changed, replaced bool) (bool, []string) {
	if !changed {
		return false, nil
	}
	running, _ := s.Engine.Running(ctx, name.Machine(agent))
	running = running && !d.stopped()
	switch g.Kind {
	case "room", sharedKind:
		return true, nil
	case "allow":
		// The bridge reads them within seconds.
		return running, nil
	case "ssh-key":
		// The ssh filter reads the list at every request; the box's ~/.ssh
		// is rewritten in place.
		if !running {
			return false, nil
		}
		if d.looking() {
			return true, nil
		}
		return s.applySSHLive(agent)
	case "token", "env", "aws", "gcp", "gh", "glab":
		if !running {
			return false, nil
		}
		live, warnings := s.applySecretsLive(ctx, d, agent, all, g, add)
		if a, err := s.readAgent(agent); err == nil && a.Program != nil && live && slices.Contains([]string{"env", "aws", "gcp"}, g.Kind) {
			// These are given as variables. OpenCode's commands load them
			// afresh, each as it starts; a program of the owner's got them
			// when it started, and what it runs has them from it.
			return false, append(warnings, fmt.Sprintf("the program that is running keeps the variables it was started with, and so does what it runs, until you restart the agent: %s restart %s",
				name.Command(), agent))
		}
		return live, warnings
	case "memory", "cpus":
		// systemd changes a running service's limits at once.
		if !running || s.Units == nil {
			return false, nil
		}
		if d.looking() {
			return true, nil
		}
		if out, err := s.Units.Run(ctx, "systemctl", "set-property", "--runtime", name.BoxUnit(agent), limitProperty(g, add)); err != nil {
			log.Printf("applying %s to the running box of %s: %v: %s", g, agent, err, strings.TrimSpace(string(out)))
			return false, nil
		}
		return true, nil
	case "bind", "hide":
		if !running {
			return false, nil
		}
		a, err := s.readAgent(agent)
		if err != nil {
			return false, nil
		}
		if g.Kind == "bind" {
			err = s.applyFolderLive(ctx, d, *a, all, g, add, replaced)
		} else if !d.looking() {
			err = s.applyHideLive(ctx, *a, all, g, add)
		}
		if err != nil {
			log.Printf("applying %s to the running box of %s: %v", g, agent, err)
			return false, notLive(agent, err)
		}
		return true, nil
	case "gpu":
		if !running {
			return false, nil
		}
		return s.applyGPULive(ctx, d, agent, add)
	case "claude-login":
		// Granted, there is nothing to change in a running box: a login
		// made there from now on is kept. Revoked, the login kept is
		// deleted at once.
		if add {
			return running, nil
		}
		return s.revokeClaudeLogin(ctx, d, agent)
	}
	return false, nil
}

// gpuNodes are the host's NVIDIA device files a box is given, as the box
// launcher gives them: the control node, each card, and the unified-memory
// nodes CUDA opens; not nvidia-modeset, which is a display's, nor
// nvidia-caps, for partitioned cards. Without the control node and a card,
// none.
func gpuNodes(dev string) []string {
	cards, _ := filepath.Glob(filepath.Join(dev, "nvidia[0-9]*"))
	ctl := filepath.Join(dev, "nvidiactl")
	if _, err := os.Stat(ctl); err != nil || len(cards) == 0 {
		return nil
	}
	out := append([]string{ctl}, cards...)
	for _, n := range []string{"nvidia-uvm", "nvidia-uvm-tools"} {
		if _, err := os.Stat(filepath.Join(dev, n)); err == nil {
			out = append(out, filepath.Join(dev, n))
		}
	}
	return out
}

// devDir is where the host's device files are.
func (s *Server) devDir() string {
	if s.DevDir != "" {
		return s.DevDir
	}
	return "/dev"
}

// applyGPULive gives a running box the card, or takes it away. A grant
// binds each node and allows it on the box's service, which systemd adds to
// nspawn's own list. A revoke covers each node with an empty file nothing
// may open: a device file bound into a box cannot be unmounted from it
// (umount answers "No such file or directory", found in testing), and a later
// grant binds the node over the cover. The allowance stays until the box
// stops, and opens nothing, because the box cannot make a device node.
func (s *Server) applyGPULive(ctx context.Context, d *deeds, agent string, add bool) (bool, []string) {
	nodes := gpuNodes(s.devDir())
	if len(nodes) == 0 {
		return false, []string{"this machine has no NVIDIA device files; the box gets no card"}
	}
	if d.looking() {
		return true, nil
	}
	if !add {
		for _, n := range nodes {
			if err := s.cover(ctx, agent, n); err != nil {
				return false, notLive(agent, err)
			}
		}
		return true, nil
	}
	// Every allowance first: if the service refuses one, nothing is bound.
	if s.Units != nil {
		for _, n := range nodes {
			if out, err := s.Units.Run(ctx, "systemctl", "set-property", "--runtime", name.BoxUnit(agent), "DeviceAllow="+n+" rw"); err != nil {
				log.Printf("allowing the card %s on the running box of %s: %v: %s", n, agent, err, strings.TrimSpace(string(out)))
				return false, []string{"the box's service refused the card's devices, so none was given; it is given at the next start"}
			}
		}
	}
	for _, n := range nodes {
		if err := s.Engine.Bind(ctx, name.Machine(agent), n, n, false); err != nil {
			log.Printf("giving the card %s to the running box of %s: %v", n, agent, err)
			return false, notLive(agent, err)
		}
	}
	return true, nil
}

// ownersSocket says why a path is not the owner's Wayland socket, or
// returns "".
func ownersSocket(path string, o box.Owner) string {
	if path == "" {
		return "the session that started it has no Wayland display"
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return path + " is not a socket"
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != o.UID {
		return path + " is not the owner's"
	}
	return ""
}

// hideable says why a path cannot be hidden from an agent, or returns "":
// it must lie inside the agent's folder or a folder granted to it, exist,
// and not be a link, which a cover would follow out of the folder.
func hideable(a Agent, all []grants.Grant, path string) string {
	folders := []string{a.Folder}
	for _, g := range all {
		if g.Kind == "bind" {
			folders = append(folders, g.Folder())
		}
	}
	inside := false
	for _, f := range folders {
		if path == f {
			return fmt.Sprintf("%s is a granted folder itself; revoke it instead of hiding it", path)
		}
		inside = inside || strings.HasPrefix(path, strings.TrimSuffix(f, "/")+"/")
	}
	if !inside {
		return fmt.Sprintf("%s is not inside %s's folder or a folder granted to it", path, a.Name)
	}
	fi, err := os.Lstat(path)
	switch {
	case err != nil:
		return fmt.Sprintf("%s does not exist on this machine; make it first", path)
	case fi.Mode()&os.ModeSymlink != 0:
		return fmt.Sprintf("%s is a link; hide what it leads to instead", path)
	}
	return ""
}

// cover covers a path in a running box with an empty node of its kind that
// nothing in the box may open, as nspawn's --inaccessible does at a start,
// and reports whether it did.
func (s *Server) cover(ctx context.Context, agent, path string) error {
	fi, err := os.Lstat(path)
	if err == nil {
		var node string
		if node, err = s.emptyNode(fi.IsDir()); err == nil {
			err = s.bindLive(ctx, agent, node, path, true)
		}
	}
	if err != nil {
		log.Printf("covering %s in the running box of %s: %v", path, agent, err)
	}
	return err
}

// notLive says that a change could not be made to a running box, and so
// waits for its next start. On a machine whose SELinux confines
// systemd-machined, as Fedora's does, nothing in a home folder can be bound
// into a running box at all.
func notLive(agent string, err error) []string {
	return []string{fmt.Sprintf("the running box could not be changed (%v); this applies from its next start: %s restart %s",
		err, name.Command(), agent)}
}

// emptyNode is an empty folder or file that nobody but root may open, for
// covering a path of that kind.
func (s *Server) emptyNode(dir bool) (string, error) {
	parent := filepath.Join(s.RunDir, "inaccessible")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(parent, "file")
	if dir {
		p = filepath.Join(parent, "folder")
	}
	if _, err := os.Lstat(p); err != nil {
		if dir {
			err = os.Mkdir(p, 0)
		} else {
			err = os.WriteFile(p, nil, 0)
		}
		if err != nil {
			return "", err
		}
	}
	return p, os.Chmod(p, 0)
}

// sharedFolders warns when a folder is granted to another agent too, or
// lies inside or around one granted to another agent.
func (s *Server) sharedFolders(agent string, g grants.Grant) []string {
	var out []string
	entries, _ := os.ReadDir(filepath.Join(s.StateDir, "agents"))
	for _, e := range entries {
		if e.Name() == agent {
			continue
		}
		all, err := s.record(e.Name()).Read()
		if err != nil {
			continue
		}
		for _, x := range all {
			if x.Kind == "bind" && overlaps(x.Folder(), g.Folder()) {
				out = append(out, fmt.Sprintf("%s is also granted to %s (as %s); agents should not share folders unnecessarily", g.Folder(), e.Name(), x.Folder()))
			}
		}
	}
	return out
}

func overlaps(a, b string) bool {
	inside := func(x, y string) bool { return x == y || strings.HasPrefix(x, y+"/") }
	return inside(a, b) || inside(b, a)
}

// owner is the account an agent's box runs as.
func (s *Server) owner(a Agent) (box.Owner, error) {
	lookup := user.Lookup
	if s.OwnerAccount != nil {
		lookup = s.OwnerAccount
	}
	u, err := lookup(a.User)
	if err != nil {
		return box.Owner{}, fmt.Errorf("the agent's account %s: %w", a.User, err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return box.Owner{Name: u.Username, UID: uid, GID: gid, Home: u.HomeDir}, nil
}

// spec builds the box for a start: a fresh root, the granted folders and
// files, and the granted variables. It returns a warning for each grant it
// could not give.
func (s *Server) spec(a Agent, display string) (box.Spec, []string, error) {
	owner, err := s.owner(a)
	if err != nil {
		return box.Spec{}, nil, err
	}
	runDir := filepath.Join(s.RunDir, "boxes", a.Name)
	root := filepath.Join(runDir, "root")
	os.RemoveAll(runDir)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return box.Spec{}, nil, err
	}
	hostBinds, err := box.BuildRoot(root, owner, "/")
	if err != nil {
		return box.Spec{}, nil, err
	}
	if err := homeFolders(root, owner); err != nil {
		return box.Spec{}, nil, err
	}
	if err := shellHooks(root); err != nil {
		return box.Spec{}, nil, err
	}
	var binds []box.Bind
	for _, h := range hostBinds {
		binds = append(binds, box.Bind{Source: h, ReadOnly: true})
	}
	all, err := s.record(a.Name).Read()
	if err != nil {
		return box.Spec{}, nil, err
	}
	given, hidden, warnings, err := s.folderBinds(a, owner, all)
	if err != nil {
		return box.Spec{}, nil, err
	}
	binds = append(binds, given...)
	extra, missing := s.grantBinds(a.Name, owner, all)
	binds = append(binds, extra...)
	warnings = append(warnings, missing...)
	var props []string
	for _, g := range all {
		if p := limitProperty(g, true); p != "" {
			props = append(props, p)
		}
	}
	devs := s.devices(owner, all, display)
	binds = append(binds, devs.binds...)
	props = append(props, devs.props...)
	warnings = append(warnings, devs.warnings...)
	// The box's ~/.ssh and ~/.gitconfig, and the agent's own signing key.
	signingPub, err := s.signingKey(a.Name, owner, all)
	if err != nil {
		return box.Spec{}, nil, err
	}
	sshWarnings, err := writeSSHDir(filepath.Join(runDir, "ssh"), owner, all, signingPub)
	if err != nil {
		return box.Spec{}, nil, err
	}
	warnings = append(warnings, sshWarnings...)
	binds = append(binds, box.Bind{Source: filepath.Join(runDir, "ssh"), Target: filepath.Join(owner.Home, ".ssh"), ReadOnly: true})
	if fi, err := os.Stat(filepath.Join(owner.Home, ".gitconfig")); err == nil && fi.Mode().IsRegular() {
		binds = append(binds, box.Bind{Source: filepath.Join(owner.Home, ".gitconfig"), Target: filepath.Join(owner.Home, ".gitconfig"), ReadOnly: true})
	}
	// The ssh filter's folder, where it listens whenever it runs.
	if err := s.makeSSHDir(a.Name, owner); err != nil {
		return box.Spec{}, nil, err
	}
	binds = append(binds, box.Bind{Source: s.sshDir(a.Name), Target: boxSSH, ReadOnly: true})
	// The supervisor's folder for attached terminals.
	if err := makeOwnerDir(filepath.Join(s.RunDir, "attach"), a.Name, owner); err != nil {
		return box.Spec{}, nil, err
	}
	binds = append(binds, box.Bind{Source: s.attachDir(a.Name), Target: boxAttach})
	// The owner's files, which the bridge puts there; the box only reads.
	if _, err := os.Stat(s.inboxDir(a.Name)); err == nil {
		binds = append(binds, box.Bind{Source: s.inboxDir(a.Name), Target: box.Inbox, ReadOnly: true})
	}
	// Where the agent puts a file for the owner, for the bridge to take.
	if _, err := os.Stat(s.outboxDir(a.Name)); err == nil {
		binds = append(binds, box.Bind{Source: s.outboxDir(a.Name), Target: box.Outbox})
	}
	spec := box.Spec{
		Machine: name.Machine(a.Name), Unit: name.BoxUnit(a.Name), Root: root, Owner: owner,
		Workdir: a.Folder, Binds: binds, Hidden: hidden, SystemCalls: devs.calls, Properties: props, Env: devs.env,
	}
	if w := s.wordsNotGiven(a, all); w != "" {
		warnings = append(warnings, w)
	}
	if s.Command != nil {
		spec.Command = s.Command(a)
		return spec, warnings, nil
	}
	var ocBinds []box.Bind
	var env []string
	if a.Program != nil {
		ocBinds, env, err = s.prepareProgram(a, owner, runDir, root, all)
	} else {
		ocBinds, env, err = s.prepareOpenCode(a, owner, runDir)
	}
	if err != nil {
		return box.Spec{}, nil, err
	}
	more, err := writeSecrets(filepath.Join(runDir, "secrets"), owner, all)
	if err != nil {
		return box.Spec{}, nil, err
	}
	if err := s.writeLeakCheck(a.Name, owner, all); err != nil {
		return box.Spec{}, nil, err
	}
	spec.Binds = append(spec.Binds, ocBinds...)
	spec.Env = append(append(env, gitSettings(owner.Home, signGrant(all))...), spec.Env...)
	spec.Command = []string{s.Supervisor}
	return spec, append(warnings, more...), nil
}

// folderBinds are the folders a box is given, and the paths covered in it,
// with a warning for each folder that is not given. It fails where the
// agent is not to start: without its own folder, or with a hidden path that
// it might read. It only looks, and changes nothing.
func (s *Server) folderBinds(a Agent, owner box.Owner, all []grants.Grant) (binds []box.Bind, hidden, warnings []string, err error) {
	for _, g := range all {
		if g.Kind != "bind" {
			continue
		}
		path, mode, _ := strings.Cut(g.Value, ":")
		real, err := s.realPath(path)
		switch {
		case err != nil && path == a.Folder:
			return nil, nil, nil, fmt.Errorf("the folder of %s cannot be given to it: %w", a.Name, err)
		case err != nil:
			warnings = append(warnings, fmt.Sprintf("%s is not given: %v", path, err))
			continue
		}
		binds = append(binds, box.Bind{Source: real, Target: claudePlace(a, owner, all, path), ReadOnly: mode == "ro"})
	}
	// What the owner hides inside the granted folders, covered at the start.
	// A path that is not where it was may lie elsewhere in the folder, where
	// the agent could read it, so the agent does not start without it.
	for _, g := range all {
		if g.Kind != "hide" {
			continue
		}
		why := hideable(a, all, g.Value)
		if _, ok := holder(a, all, g.Value); !ok || slices.ContainsFunc(folders(a, all), func(f folder) bool { return f.path == g.Value }) {
			warnings = append(warnings, "not hidden: "+why)
			continue
		}
		if _, err := s.realPath(g.Value); why == "" && err != nil {
			why = err.Error()
		}
		if why != "" {
			return nil, nil, nil, fmt.Errorf("%s does not start: %s is hidden from it, and may have been moved to where it can be read (%s). Hide it where it is now, or, if it is gone, run %s revoke %s hide %s",
				a.Name, g.Value, why, name.Command(), a.Name, g.Value)
		}
		hidden = append(hidden, claudePlace(a, owner, all, g.Value))
	}
	for _, d := range anchors(a, all, all) {
		real, err := s.realPath(d)
		if err != nil {
			return nil, nil, nil, err
		}
		binds = append(binds, box.Bind{Source: real, Target: claudePlace(a, owner, all, d)})
	}
	return binds, hidden, warnings, nil
}

// grantedDevices are the graphics card, the display and perf, each off
// until granted.
type grantedDevices struct {
	binds                       []box.Bind
	props, calls, env, warnings []string
}

// devices are what a box is given of them. It only looks.
func (s *Server) devices(owner box.Owner, all []grants.Grant, display string) (v grantedDevices) {
	for _, g := range all {
		switch g.Kind {
		case "gpu":
			nodes := gpuNodes(s.devDir())
			if len(nodes) == 0 {
				v.warnings = append(v.warnings, "gpu is granted, but this machine has no NVIDIA device files; the box gets no card")
			}
			for _, n := range nodes {
				v.binds = append(v.binds, box.Bind{Source: n, Target: n})
				v.props = append(v.props, "DeviceAllow="+n+" rw")
			}
		case "perf":
			v.calls = append(v.calls, "perf_event_open")
		case "wayland":
			if why := ownersSocket(display, owner); why != "" {
				v.warnings = append(v.warnings, "wayland is granted, but "+why+"; start the agent from your desktop session to give it the display")
				continue
			}
			target := filepath.Join(owner.Home, ".wayland-host")
			v.binds = append(v.binds, box.Bind{Source: display, Target: target})
			v.env = append(v.env, "WAYLAND_DISPLAY="+target)
		}
	}
	return v
}

// DefaultStartCheck is how long a real box is watched after it starts. A
// box is seldom watched for so long: it shows within a moment that it stays
// up or that it has stopped.
const DefaultStartCheck = 10 * time.Second

// provedSign is the supervisor's socket for attached terminals, as the host
// sees it. The supervisor opens it only once it has proved the restriction,
// so a new one shows that the box stays up.
func (s *Server) provedSign(agent string) string {
	return filepath.Join(s.attachDir(agent), units.AttachSocketName)
}

// stoppedAtOnce reports whether an agent's box, started at began, stopped
// as soon as it started, and what its log last said. It watches until the
// box stops, the supervisor shows that it stays up, or StartCheck has
// passed.
func (s *Server) stoppedAtOnce(ctx context.Context, agent string, began time.Time) (bool, string) {
	deadline := time.Now().Add(s.StartCheck)
	for {
		if running, _ := s.Engine.Running(ctx, name.Machine(agent)); !running {
			return true, s.boxSaid(ctx, agent, began)
		}
		if _, err := os.Lstat(s.provedSign(agent)); err == nil || !time.Now().Before(deadline) {
			return false, ""
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// boxSaid is the last thing the supervisor in an agent's box has logged
// since a time, or failing that the box's last line, for a failure's
// reason.
func (s *Server) boxSaid(ctx context.Context, agent string, since time.Time) string {
	nothing := "its log says nothing"
	if s.Units == nil {
		return nothing
	}
	// A second is allowed for, since the time is given in whole seconds.
	out, _ := s.Units.Run(ctx, "journalctl", "--no-pager", "-o", "cat", "-n", "20", "-u", name.BoxUnit(agent),
		"--since", fmt.Sprintf("@%d", since.Unix()-1))
	last := ""
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.Contains(line, name.Supervisor()+": "):
			last = line
		case !strings.Contains(last, name.Supervisor()+": "):
			last = line
		}
	}
	// A line that ends at a colon had nothing more to say after it.
	if last = strings.TrimRight(last, ": "); last == "" {
		return nothing
	}
	if len(last) > 400 {
		last = last[:400] + "…"
	}
	return last
}

// Allowed checks a caller: root, or a member of the program's group, and never a
// process inside a box, because the agent runs with the owner's user id.
func (s *Server) Allowed(c Caller) error {
	if s.InBox(c.PID) {
		return errors.New("refused: requests from inside a box are not accepted")
	}
	if c.UID == 0 || int(c.GID) == s.GroupID || inGroup(c.PID, s.GroupID) {
		return nil
	}
	return fmt.Errorf("refused: join the group %s to use this service", name.Group())
}

// inGroup reads a process's supplementary groups.
func inGroup(pid int32, gid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(l, "Groups:"); ok {
			for _, f := range strings.Fields(rest) {
				if f == strconv.Itoa(gid) {
					return true
				}
			}
		}
	}
	return false
}

// InBox reports whether a process runs inside a box: every process in a box
// belongs to the machines' control groups.
func InBox(pid int32) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return true // a caller that cannot be checked is refused
	}
	return strings.Contains(string(b), "/machine.slice/")
}

// Serve accepts connections until ctx ends. Each connection carries one
// request and its answer. Every request is logged, without secrets.
func (s *Server) Serve(ctx context.Context, l *net.UnixListener) error {
	go func() { <-ctx.Done(); l.Close() }()
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		go s.serveConn(ctx, conn)
	}
}

func (s *Server) serveConn(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	c, err := peer(conn)
	reply := func(r Response) {
		b, _ := json.Marshal(r)
		conn.Write(append(b, '\n'))
	}
	if err != nil {
		reply(Response{Error: "refused: the caller could not be identified"})
		return
	}
	if err := s.Allowed(c); err != nil {
		log.Printf("refused a request from uid %d, process %d: %v", c.UID, c.PID, err)
		reply(Response{Error: err.Error()})
		return
	}
	rd := bufio.NewReader(conn)
	line, err := rd.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var r Request
	if err := json.Unmarshal(line, &r); err != nil {
		reply(Response{Error: "the request is not JSON"})
		return
	}
	// A command of another version, as after an upgrade that did not
	// restart this service, is refused, saying what to do. A request with
	// no version, as from a test's own client, is taken as it is.
	if r.Version != "" && r.Version != version.Version && r.Op != "version" {
		msg := fmt.Sprintf("the command is version %s but the root service is version %s, as after an upgrade that did not restart it; "+
			"restart it: sudo systemctl restart %s.service", r.Version, version.Version, name.RootService())
		log.Printf("refused %s by uid %d: the command is version %s", r.Op, c.UID, r.Version)
		if r.Op == "keyholder" {
			b, _ := json.Marshal(map[string]any{"type": "exit", "code": -1, "error": msg})
			conn.Write(append(b, '\n'))
			return
		}
		reply(Response{Error: msg})
		return
	}
	if r.Op == "keyholder" {
		verb := ""
		if len(r.Args) > 0 {
			verb = r.Args[0]
		}
		log.Printf("%skeyholder %s %s by uid %d", onlyLooked(r), r.Agent, verb, c.UID)
		s.streamKeyholder(ctx, conn, rd, r)
		return
	}
	var resp Response
	if r.Op == "install" && r.Value == "" && r.Look == nil {
		resp = s.install(r, patient{conn, rd})
	} else {
		resp = s.Handle(ctx, c, r)
	}
	result := "done"
	if !resp.OK {
		result = "failed: " + resp.Error
	} else if !resp.Changed && (r.Op == "grant" || r.Op == "revoke") {
		result = "nothing to change"
	}
	what := r.Kind + " " + r.Value
	if r.Op == "grant" || r.Op == "revoke" {
		// What is no grant may be a secret, written where its name belongs.
		if _, err := grants.Parse(r.Kind, r.Value); err != nil || s.misplaced(r.Kind, r.Value) {
			what = "(not a grant)"
		}
	}
	log.Printf("%s%s %s %s by uid %d: %s", onlyLooked(r), r.Op, r.Agent, what, c.UID, result)
	reply(resp)
}

func peer(conn *net.UnixConn) (Caller, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return Caller{}, err
	}
	var cred *syscall.Ucred
	var credErr error
	err = raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err != nil {
		return Caller{}, err
	}
	if credErr != nil {
		return Caller{}, credErr
	}
	return Caller{UID: cred.Uid, GID: cred.Gid, PID: cred.Pid}, nil
}

// Call sends one request to the service at path.
func Call(path string, r Request) (Response, error) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	return exchange(conn, r)
}

// exchange sends a request on a connection and reads its answer. A caller
// the service refuses is answered at once, and the service may hang up
// before the request is written: the answer is read all the same, so that
// the caller learns why.
func exchange(conn net.Conn, r Request) (Response, error) {
	b, _ := json.Marshal(r)
	_, werr := conn.Write(append(b, '\n'))
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		if werr != nil {
			return Response{}, werr
		}
		return Response{}, err
	}
	var resp Response
	return resp, json.Unmarshal(line, &resp)
}

// selfCheck reads the key holder's last self-check, and marks it late if
// it has not run for three of its intervals, and a minute more, while the
// key holder is active.
func (s *Server) selfCheck(agent, keyHolder string) *SelfCheck {
	b, err := readPlain(filepath.Join(s.agentDir(agent), "keyholder", "audit.json"))
	if err != nil {
		return nil
	}
	var c SelfCheck
	if json.Unmarshal(b, &c) != nil {
		return nil
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	every := time.Duration(max(c.EverySecs, 1)) * time.Second
	// Lateness runs from the later of the last self-check and the key
	// holder's start, which wrote its version file: its first self-check
	// comes only after it has started, so an older record is not late.
	since := time.UnixMilli(c.CheckedAtMS)
	if fi, err := os.Stat(filepath.Join(s.agentDir(agent), "keyholder", "version")); err == nil && fi.ModTime().After(since) {
		since = fi.ModTime()
	}
	c.Late = keyHolder == "active" && now().Sub(since) > 3*every+time.Minute
	return &c
}

// limitProperty is the box service's setting for a limit grant:
// memory becomes MemoryMax= and cpus CPUQuota=, at 100% a processor; lifted,
// the setting is cleared. Other grants give "".
func limitProperty(g grants.Grant, set bool) string {
	switch g.Kind {
	case "memory":
		if !set {
			return "MemoryMax=infinity"
		}
		return "MemoryMax=" + g.Value
	case "cpus":
		if !set {
			return "CPUQuota="
		}
		n, _ := strconv.ParseFloat(g.Value, 64)
		return fmt.Sprintf("CPUQuota=%d%%", int(math.Round(n*100)))
	}
	return ""
}
