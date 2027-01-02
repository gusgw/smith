package rootd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"smith/internal/creds"
	"smith/internal/grants"
	"smith/internal/name"
	"smith/internal/signing"
)

// A command can be asked only what it would do. Its requests then
// carry a Look, and this service does nothing of what they ask: it checks
// them as it always does, refuses what it would refuse, and answers with
// what it would have done, in words.
//
// So that the words cannot drift from the deeds, both are given in one
// place: each thing that a request does to the machine is done through
// deeds.do, which takes the words for it and the deed, and does one or says
// the other.

// Look asks only what a request would do. What a command has looked at
// before, in the same run, has not been done: the rest of it says what the
// request is to take as done.
type Look struct {
	// Stopped takes the agent as stopped, as after the first half of a
	// restart.
	Stopped bool `json:"stopped,omitempty"`
	// Ready takes the agent as ready to start, as at the end of its making:
	// logged in to Matrix, its emoji compared with its owner's, and its
	// Claude Code fetched.
	Ready bool `json:"ready,omitempty"`
	// Changes are changes to the agent's grants, in order, each +KIND=VALUE
	// or -KIND=VALUE, as when a bundle is granted line by line.
	Changes []string `json:"changes,omitempty"`
}

// looked are the requests that can be asked only what they would do. One
// that is not here is refused when it is asked so, and is not done: a
// request added later is safe until it has been made to answer.
var looked = []string{"version", "new", "start", "stop", "model", "pin", "program", "enable", "disable", "remove", "export", "import",
	"status", "account", "requests", "judge", "invited", "changes", "accept", "pass-on", "grants", "grant", "revoke", "install"}

// deeds are the things that one request does to the machine.
type deeds struct {
	look  *Look
	would []string
}

// do does one thing, or, in a look, only says what it is. The words go
// after "Would", and name the agent.
func (d *deeds) do(words string, deed func() error) error {
	if d.looking() {
		d.would = append(d.would, words)
		return nil
	}
	return deed()
}

func (d *deeds) looking() bool { return d.look != nil }

// stopped says that the agent is to be taken as stopped, though it runs.
func (d *deeds) stopped() bool { return d.look != nil && d.look.Stopped }

// grantsOf are an agent's grants: those of its record, and in a look those
// that the command would have changed by now.
func (s *Server) grantsOf(d *deeds, agent string) ([]grants.Grant, error) {
	all, err := s.record(agent).Read()
	if err != nil || !d.looking() {
		return all, err
	}
	for _, c := range d.look.Changes {
		add := strings.HasPrefix(c, "+")
		kind, value, _ := strings.Cut(strings.TrimLeft(c, "+-"), "=")
		g, err := grants.Parse(kind, value)
		if err != nil {
			return nil, err
		}
		if add && slices.Contains(grants.Single, kind) {
			all = slices.DeleteFunc(all, func(x grants.Grant) bool { return x.Kind == kind })
		}
		all, _ = grants.With(all, add, g)
	}
	return all, nil
}

// readyByRecord is notReady for a look, which goes by the agent's record:
// to ask its key holder would be to run it, and it writes in its store even
// to answer. A key holder that has ever run as a service was ready to, and
// has left its version. Of one that has not, only the login is on record;
// doubt then says what is not known.
func (s *Server) readyByRecord(d *deeds, a *Agent) (why, doubt string) {
	login, ran := s.loginByRecord(a)
	switch {
	case d.look.Ready || ran:
		return "", ""
	case !login:
		return "it is not logged in to Matrix", ""
	}
	return "", fmt.Sprintf("%s has never run, and only its key holder, which is not asked here, knows whether it has compared emoji with you; if it has not, it is not started", a.Name)
}

// loginByRecord says whether an agent's record shows that it has logged in
// to Matrix, and whether its key holder has run.
func (s *Server) loginByRecord(a *Agent) (login, ran bool) {
	_, err := os.Lstat(filepath.Join(s.agentDir(a.Name), "keyholder", "version"))
	return err == nil || a.Account != "", err == nil
}

// lookAtSpec says what a start would say of an agent's grants, and why it
// would not start, by the checks of spec, and builds nothing.
func (s *Server) lookAtSpec(d *deeds, a Agent, display string) ([]string, error) {
	owner, err := s.owner(a)
	if err != nil {
		return nil, err
	}
	all, err := s.record(a.Name).Read()
	if err != nil {
		return nil, err
	}
	_, _, warnings, err := s.folderBinds(a, owner, all)
	if err != nil {
		return nil, err
	}
	for _, g := range all {
		if _, ok, err := s.grantSource(owner, g); ok && err != nil {
			warnings = append(warnings, fmt.Sprintf("%s is not given: %v", g, err))
		}
	}
	warnings = append(warnings, s.devices(owner, all, display).warnings...)
	if signGrant(all) != "" {
		if _, err := signing.PublicLine(s.signingDir(a.Name)); err != nil {
			d.would = append(d.would, fmt.Sprintf("make %s a key of its own for signing commits", a.Name))
		}
	}
	_, missing := readSSH(owner, all)
	warnings = append(warnings, missing...)
	if w := s.wordsNotGiven(a, all); w != "" {
		warnings = append(warnings, w)
	}
	if s.Command != nil {
		return warnings, nil
	}
	switch {
	case a.Program == nil:
		if s.ModelOf(a) == "" {
			return nil, errNoModel
		}
		if _, err := s.modelToken(a); err != nil {
			return nil, err
		}
	case a.Program.Kind == ClaudeCode:
		if _, err := s.claudeHere(); err != nil && !d.look.Ready {
			return nil, err
		}
		if !keepsLogin(all) && s.claudeLoggedIn(a.Name) {
			d.would = append(d.would, fmt.Sprintf("delete the login that the Claude Code of %s has kept, since the grant claude-login is gone", a.Name))
		}
	}
	return append(warnings, readSecrets(owner, all).warnings...), nil
}

// claudeLoggedIn reports whether an agent's Claude Code has kept a login.
func (s *Server) claudeLoggedIn(agent string) bool {
	return creds.Check("claude-login", "true", creds.Env{ClaudeDir: s.claudeDir(agent)}).State == creds.OK
}

// servicesUp reports whether an agent's key holder or its bridge runs.
func (s *Server) servicesUp(ctx context.Context, agent string) bool {
	if s.Units == nil {
		return false
	}
	for _, unit := range []string{name.KeyHolder(), name.Bridge()} {
		out, _ := s.Units.Run(ctx, "systemctl", "is-active", unit+"@"+agent+".service")
		if slices.Contains([]string{"active", "activating", "reloading", "deactivating"}, strings.TrimSpace(string(out))) {
			return true
		}
	}
	return false
}

// whoamiByRecord answers a look that asks an agent's key holder who it is,
// from the agent's record, as far as that says.
func (s *Server) whoamiByRecord(a *Agent, send func(any)) {
	login, ran := s.loginByRecord(a)
	said := map[string]any{"logged_in": login, "user_id": a.Account}
	if ran {
		said["owner"] = s.OwnerOf(*a)
	}
	b, _ := json.Marshal(said)
	send(json.RawMessage(b))
	send(map[string]any{"type": "exit", "code": 0})
}

// newAccounts are the words for setting up a new agent's services.
func newAccounts(agent string) string {
	return fmt.Sprintf("make the accounts on this machine that the key holder and the bridge of %s run as, and their folders", agent)
}

// kept is what an agent's record holds, for the words about deleting it.
func kept(a *Agent) string {
	switch {
	case a.Program == nil:
		return "its conversation, its grants, its files and its encryption store"
	case a.Program.Kind == ClaudeCode && a.Program.Matrix:
		return "what its Claude Code keeps, its grants, its files and its encryption store"
	case a.Program.Kind == ClaudeCode:
		return "what its Claude Code keeps and its grants"
	}
	return "its grants"
}

// grantWords are the words for a grant given or taken, and when that
// reaches the agent.
func grantWords(agent string, g grants.Grant, add, live bool) string {
	when := "from its next start"
	if live {
		when = "at once"
		// These go through systemd-machined, which some machines keep out of
		// home folders, and only the deed shows it.
		if g.Kind == "bind" || g.Kind == "hide" || g.Kind == "gpu" {
			when = "at once if this machine lets a running box be changed, and otherwise from its next start"
		}
	}
	if add {
		return fmt.Sprintf("grant %s %s, %s", agent, g, when)
	}
	return fmt.Sprintf("take %s from %s, %s", g, agent, when)
}

func orNone(model string) string {
	if model == "" {
		return "none"
	}
	return model
}

// onlyLooked marks a request in the log that was asked only what it would
// do.
func onlyLooked(r Request) string {
	if r.Look != nil {
		return "only looking at: "
	}
	return ""
}
