package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"smith/internal/archive"
	"smith/internal/config"
	"smith/internal/creds"
	"smith/internal/name"
	"smith/internal/rootd"
)

// Every command that changes something can first be asked only what it
// would do, with one option that means the same everywhere. The command
// then runs as it always does, and is refused for the same reasons, but
// each thing that it would do is said and not done: the root service is
// asked with a Look (package rootd), and what this side does goes through
// Env.do. Nothing is asked of the owner, no password is taken, and nothing
// reaches the homeserver.

// lookOption is that option. It is the name that git, rsync, systemd and
// many other programs give the same thing, so that it is the one to try.
const lookOption = "--dry-run"

// commands are all that Run takes, each with whether it changes anything.
// One that changes nothing runs with the option as it does without. A
// command that is not here is refused with the option, and does not run,
// so that one added later cannot do what it was only to show.
var commands = map[string]bool{
	"setup": true, "new": true, "start": true, "stop": true, "restart": true, "enable": true, "disable": true, "remove": true,
	"export": true, "import": true, "grant": true, "revoke": true, "share": true, "profile": true, "model": true, "pin": true, "judge": true, "verify": true, "accept": true,
	// What is done at the terminal that these open, or by the command that
	// they run, is not theirs to foretell; that they open or run it is.
	"attach": true, "shell": true,
	"status": false, "requests": false, "grants": false, "creds": false, "bundles": false, "doctor": false, "logs": false, "keys": false,
	"version": false, "--version": false, "help": false, "--help": false, "-h": false,
}

// optionless are the commands that take no option but that one. They
// would pass over a word such as -n, and do what the owner had meant only
// to look at.
var optionless = []string{"start", "stop", "restart", "enable", "disable", "remove", "grant", "revoke", "model", "pin", "judge", "accept", "verify"}

// onlyLook takes the option out of a command's words, wherever it stands
// before a --, after which every word is another program's. With it, the
// command is to run in the environment returned, which does nothing.
func onlyLook(args []string, e *Env) ([]string, *Env, error) {
	own := len(args)
	if i := slices.Index(args, "--"); i >= 0 {
		own = i
	}
	var words []string
	found := false
	for _, w := range args[:own] {
		option, _, _ := strings.Cut(w, "=") // without its value
		switch {
		case w == lookOption:
			found = true
			continue
		case strings.HasPrefix(w, "-") && strings.Contains(strings.ToLower(option), "dry"):
			return args, e, fail(w+" is not an option; nothing was done", "to be shown only what a command would do, write "+lookOption)
		}
		words = append(words, w)
	}
	if len(words) > 0 && slices.Contains(optionless, words[0]) {
		for i, w := range words[1:] {
			value := i == 2 && (words[0] == "grant" || words[0] == "revoke")
			from := i == 0 && words[0] == "verify" && w == "--from"
			if strings.HasPrefix(w, "-") && !value && !from {
				return args, e, fail(fmt.Sprintf("%s takes no option %s; nothing was done", words[0], w), "see "+name.Command()+" help")
			}
		}
	}
	words = append(words, args[own:]...)
	if !found || len(words) == 0 {
		return words, e, nil
	}
	changes, known := commands[words[0]]
	if !known {
		return args, e, fail(fmt.Sprintf("%s cannot be run with %s; nothing was done", words[0], lookOption), "see "+name.Command()+" help")
	}
	if !changes {
		return words, e, nil
	}
	look := *e
	look.look = &rootd.Look{}
	// Nothing below should come to these in a look; if it does, they do
	// nothing.
	look.Password = func(string) (string, error) { return "", errors.New("no password is taken with " + lookOption) }
	look.UserCtl = func(args ...string) ([]byte, error) {
		if len(args) == 0 || args[0] != "is-active" {
			return nil, errors.New("nothing is started or stopped with " + lookOption)
		}
		if e.UserCtl != nil {
			return e.UserCtl(args...)
		}
		return systemctlUser(args...)
	}
	return words, &look, nil
}

// looking says that the command is only to say what it would do.
func (e *Env) looking() bool { return e.look != nil }

// do does one thing, or, in a look, only says what it is. The words go
// after "Would".
func (e *Env) do(words string, deed func() error) error {
	if e.looking() {
		e.would(words)
		return nil
	}
	return deed()
}

// would says one thing that the command would do.
func (e *Env) would(words string) {
	e.said++
	fmt.Fprintf(e.Out, "%sWould %s.\n", e.margin, words)
}

// changedBy notes a change to the agent's grants that the command would
// have made by now, for what it asks next.
func (e *Env) changedBy(sign string, l grantLine) {
	e.look.Changes = append(e.look.Changes, sign+l.String())
}

// lookEnded ends a look by saying that it was one, and whether the command
// would have come to its end.
func (e *Env) lookEnded(err error) {
	switch {
	case !e.looking():
	case err != nil:
		fmt.Fprintf(e.Err, "Nothing was changed. Without %s, the command would stop here too.\n", lookOption)
	case e.said == 0:
		fmt.Fprintln(e.Out, "Nothing was changed, and nothing would be.")
	default:
		fmt.Fprintf(e.Out, "Nothing was changed. To do this, run the command without %s.\n", lookOption)
	}
}

// known asks whether there is an agent of that name, and returns it.
func known(e *Env, agent string) (rootd.AgentStatus, bool, error) {
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return rootd.AgentStatus{}, false, err
	}
	for _, a := range st.Agents {
		if a.Name == agent {
			return a, true, nil
		}
	}
	return rootd.AgentStatus{}, false, nil
}

// wouldLogIn says what new would do to log a new agent in to Matrix, and
// fails where new would before it had reached the homeserver.
func wouldLogIn(e *Env, agent, account, secretFile string) error {
	who := account
	if account == "" {
		who = "that account"
		e.would("ask for the agent's Matrix account")
	} else if err := accountFree(e, agent, account); err != nil {
		return err
	}
	password := "ask for the password of " + who
	if secretFile != "" {
		if account != "" {
			if _, _, err := accountToMake(e, secretFile, account); err != nil {
				return err
			}
		}
		e.would(fmt.Sprintf("make %s on the homeserver, choose its password and show it once; if the account is there already, %s", who, password))
	} else {
		e.would(password)
	}
	e.would(fmt.Sprintf("log in as %s on a new device, set up its encryption, and show its recovery key once; for an account that has an identity already, ask for the recovery key instead", who))
	return nil
}

// wouldStart says what the last step of new would do: start the agent,
// which in a look may not be there yet.
func wouldStart(e *Env, agent string, unmade, matrix bool) error {
	e.look.Ready = true
	if unmade {
		parts := "the box of " + agent
		if matrix {
			parts += ", its key holder and its bridge"
		}
		e.would("start " + parts)
	} else if _, err := call(e, rootd.Request{Op: "start", Agent: agent, Display: creds.WaylandSocket()}); err != nil {
		if !strings.Contains(err.Error(), "already running") {
			return err
		}
		fmt.Fprintf(e.Out, "   %s is running already, and would go on with what it runs now.\n", agent)
	}
	sshFilter(e, agent, "start")
	return nil
}

// wouldVerify says what verify would do for an agent, and for the owner's
// others here, which take the identity from it afterwards.
func wouldVerify(e *Env, agent string) error {
	a, there, err := known(e, agent)
	switch {
	case err != nil:
		return err
	case !there:
		return fail("there is no agent called "+agent, "see "+name.Command()+" status")
	case !inMatrix(a):
		return noEmoji(agent)
	case a.Running:
		if _, err := call(e, rootd.Request{Op: "stop", Agent: agent}); err != nil {
			return err
		}
		e.look.Stopped = true
	}
	e.would(fmt.Sprintf("have you compare emoji with %s in Element", agent))
	if a.Running {
		e.look.Ready = true
		if _, err := call(e, rootd.Request{Op: "start", Agent: agent}); err != nil {
			return err
		}
		sshFilter(e, agent, "start")
	}
	return passOn(e, agent)
}

// wouldFinish says what an import would do once it has made the agent's
// record. What it finds then, the seal above all, cannot be known before the
// agent's identity is recovered.
func (in *imported) wouldFinish(e *Env, step func(int, string)) error {
	account := archive.Shown(in.c.Manifest.Agent.Account)
	loggedIn := false
	if in.resumed {
		who, err := whoami(e, in.agent)
		if err != nil {
			return err
		}
		loggedIn = who.LoggedIn
	}
	if loggedIn {
		e.would(fmt.Sprintf("ask for the password of %s, to sign out its other devices", account))
	} else {
		if err := in.accountFree(e); err != nil {
			return err
		}
		e.would(fmt.Sprintf("ask for the password and the recovery key of %s, log in on a new device and recover the agent's identity", account))
	}
	e.would(fmt.Sprintf("have the key holder of %s try the archive's seal, and if the archive has been changed, refuse it and take back what was made", in.agent))
	step(3, "Unpacking its project and its conversation.")
	project := in.c.Parts[archive.PartProject]
	e.would(fmt.Sprintf("unpack the project into %s: %s, %s", in.folder, filesText(project.Files), sizeText(project.Bytes)))
	if db := in.c.Parts[archive.PartOpenCode]; db.Files > 0 {
		e.would("unpack the conversation, " + sizeText(db.Bytes))
	}
	step(4, "Signing out every other copy of the agent.")
	e.would("sign out every other device of " + account)
	step(5, "Starting the agent.")
	if hidden := in.stillHidden(); len(hidden) > 0 {
		e.would(fmt.Sprintf("leave %s stopped until you have put back what was hidden from it, which does not travel: %s", in.agent, strings.Join(hidden, ", ")))
		return nil
	}
	if err := wouldStart(e, in.agent, true, true); err != nil {
		return err
	}
	if in.c.Manifest.Agent.StartsAtBoot {
		e.would(fmt.Sprintf("have %s start when this machine does", in.agent))
	}
	return nil
}

// wouldOpen says what attach and shell would open in an agent's box, or
// run there, and fails if the agent does not run.
func wouldOpen(agent, verb string, words []string, e *Env) error {
	if err := ownersTerminal(agent, verb, e); err != nil {
		return err
	}
	// The socket of a box that has stopped may still lie there. The root
	// service knows whether the box runs; where it cannot be asked, the
	// command itself would not ask it either.
	if a, _, err := known(e, agent); err == nil && !a.Running {
		return notRunning(agent, errors.New("its box does not run"))
	}
	if _, err := os.Stat(e.attachSocket(agent)); err != nil {
		return notRunning(agent, err)
	}
	switch {
	case len(words) > 0:
		// Its arguments are not repeated: one may be a secret.
		e.would(fmt.Sprintf("run %s in the box of %s, and what it does there is its own affair", words[0], agent))
	case verb == "shell":
		e.would(fmt.Sprintf("open a shell in the box of %s", agent))
	default:
		e.would(fmt.Sprintf("join this terminal to what %s runs", agent))
	}
	return nil
}

// wouldExport says what an export would do. All that the archive would hold
// is read, counted and searched for secrets as it always is, and written
// nowhere, so that what would be left out of it is known. ask is the
// request that begins an export.
func wouldExport(e *Env, cfg *config.Config, file string, was rootd.AgentStatus, ask rootd.Request, maxFile int64) error {
	dir := filepath.Dir(file)
	if fi, err := os.Stat(dir); err != nil {
		return cannotWrite(err)
	} else if !fi.IsDir() {
		return cannotWrite(fmt.Errorf("%s is not a folder", dir))
	} else if err := unix.Access(dir, unix.W_OK|unix.X_OK); err != nil {
		return cannotWrite(fmt.Errorf("%s: %w", dir, err))
	}
	begin, err := call(e, ask)
	if err != nil && runsNow(err) {
		if err := simple("stop", []string{was.Name}, e); err != nil {
			return err
		}
		begin, err = call(e, ask)
	}
	if err != nil {
		return err
	}
	if begin.Export == nil {
		return errors.New("the root service gave nothing to export")
	}
	fmt.Fprintln(e.Out, "Reading what the archive would hold …")
	a, err := archiveOf(e, cfg, begin.Export, nil, maxFile, io.Discard)
	if err == nil {
		err = writeParts(a, e, begin.Export, nil, maxFile)
	}
	if err != nil {
		return fail("reading what the archive would hold: "+err.Error(), "")
	}
	e.would("write " + file + ", which only you could read, with this in it")
	archiveHolds(e, was.Name, "", a.End(), begin.Export, maxFile)
	e.would(fmt.Sprintf("have the key holder of %s seal it", was.Name))
	e.would(fmt.Sprintf("mark %s as moved, so that it cannot be started here", was.Name))
	return nil
}
