package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"smith/internal/name"
	"smith/internal/register"
	"smith/internal/rootd"
)

// newAgent makes an agent: its record and box, its Matrix login with
// encryption set up, the owner's room granted and the emoji compared, then
// the agent started. Each step is skipped if it
// was done before, so the command is safe to repeat; it stops at the first
// failure with what to do.
func newAgent(args []string, e *Env) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fail("missing the agent's name", "run "+name.Command()+" new AGENT --folder PATH --account @agent:server")
	}
	agent := args[0]
	fs := flag.NewFlagSet("new", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	folder := fs.String("folder", "", "the agent's working folder")
	account := fs.String("account", "", "the agent's Matrix account, such as @agent:example.org")
	ownerFlag := fs.String("owner", "", "the agent's owner, if not the installation's, such as @you:example.org")
	token := fs.String("model-token", "", "the agent's own model token: a file of that name in "+name.ConfigDir()+"/tokens")
	model := fs.String("model", "", "the agent's model at the endpoint, such as team-a/devstral")
	secretFile := fs.String("registration-secret", "", "a file holding the homeserver's registration secret, to make the agent's account if it does not exist; read once, never kept")
	claude := fs.Bool("claude", false, "run Claude Code in the agent's box, in place of OpenCode; with --account it is joined to Matrix; its own arguments follow --")
	program := fs.String("program", "", "run this program of yours in the agent's box, in place of OpenCode, with no Matrix account; its arguments follow --")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *folder == "" {
		return fail("missing --folder", "give the agent's working folder: --folder PATH")
	}
	abs, err := filepath.Abs(*folder)
	if err != nil {
		return err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	own, err := programFlags(*claude, *program, fs.Args(), given)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(e)
	if err != nil {
		return err
	}
	if own != nil && !own.Matrix {
		// One that was joined to Matrix before is finished as one.
		if own.Matrix, err = joined(e, agent); err != nil {
			return err
		}
	}
	if own != nil && !own.Matrix {
		for _, f := range []string{"owner", "registration-secret"} {
			if given[f] {
				return fail("--"+f+" is for an agent in Matrix", "name the agent's Matrix account with --account, or leave --"+f+" out")
			}
		}
		return newProgram(e, agent, abs, own)
	}
	n := 0
	step := func(text string) { n++; fmt.Fprintf(e.Out, "\n%d. %s\n", n, text) }
	e.margin = "   "

	if own != nil {
		if _, err := recordProgram(e, step, agent, abs, *ownerFlag, own); err != nil {
			return err
		}
	} else if err := recordAgent(e, step, rootd.Request{Op: "new", Agent: agent, Folder: abs, Owner: *ownerFlag, Token: *token, Model: *model}); err != nil {
		return err
	}
	// The agent's owner: its own, as recorded, or the installation's.
	owner := cfg.Owner
	a, made, err := known(e, agent)
	if err == nil && a.Owner != "" {
		owner = a.Owner
	}
	// In a look, a new agent is not there to be asked about, nor is one yet
	// in Matrix that would be joined to it.
	unmade := e.looking() && (!made || !inMatrix(a))
	if unmade && *ownerFlag != "" {
		owner = *ownerFlag
	}

	var who identity
	if !unmade {
		if who, err = whoami(e, agent); err != nil {
			return err
		}
	}
	step("Logging in to Matrix and setting up encryption.")
	if who.LoggedIn {
		fmt.Fprintf(e.Out, "   Already logged in as %s; carrying on.\n", who.UserID)
		if _, err := call(e, rootd.Request{Op: "account", Kind: "set", Agent: agent, Value: who.UserID}); err != nil {
			return err
		}
	} else if e.looking() {
		if err := wouldLogIn(e, agent, *account, *secretFile); err != nil {
			return err
		}
		who.UserID = *account
	} else {
		if *account == "" {
			*account = ask(e, "   The agent's Matrix account (@agent:server): ")
		}
		// Refused before logging in, so that no device is made.
		if err := accountFree(e, agent, *account); err != nil {
			return err
		}
		pw := ""
		if *secretFile != "" {
			if pw, err = makeAccount(e, cfg.Homeserver, *secretFile, *account); err != nil {
				return err
			}
		}
		if pw == "" {
			if pw, err = e.Password("   The agent's Matrix password (used once, not kept): "); err != nil {
				return err
			}
		}
		var result map[string]any
		var logged []string
		hasIdentity := false
		code, err := keyholder(e, agent, []string{"login", *account, name.DeviceName(agent, "key holder")}, pw,
			func(m map[string]any) string {
				if l, ok := m["log"].(string); ok {
					logged = append(logged, l)
				} else if _, ok := m["recovery_key"]; ok {
					result = m
				} else if m["has_identity"] == true {
					hasIdentity = true
				}
				return ""
			})
		switch {
		case hasIdentity:
			// Made before, as after removing the agent or moving it to
			// another machine: its identity is recovered with its key.
			if result, err = recoverIdentity(e, agent, *account, owner, pw); err != nil {
				return err
			}
		case err != nil || code != 0 || result == nil:
			return fail("logging in failed: "+strings.Join(logged, "; "),
				"check the account and password, then run "+name.Command()+" new again")
		default:
			fmt.Fprintf(e.Out, "   Logged in as %s on device %s.\n\n   The agent's recovery key, shown only now. Keep it in your password store:\n\n      %s\n",
				result["user_id"], result["device_id"], result["recovery_key"])
		}
		userID, _ := result["user_id"].(string)
		who.UserID = userID
		if _, err := call(e, rootd.Request{Op: "account", Kind: "set", Agent: agent, Value: userID}); err != nil {
			return err
		}
	}
	respelt := *account != who.UserID && strings.EqualFold(*account, who.UserID)
	if respelt {
		fmt.Fprintf(e.Out, "\n   The homeserver writes this account's name as %s, not %s. In Matrix, capital and small letters make different names, so use the homeserver's in Element.\n",
			who.UserID, *account)
	}

	// The key holder's commands for the next steps need it stopped; a
	// running agent is stopped once, and started again at the last step.
	paused := false
	pause := func() error {
		if paused {
			return nil
		}
		paused = true
		st, err := call(e, rootd.Request{Op: "status"})
		if err != nil {
			return err
		}
		for _, a := range st.Agents {
			if a.Name == agent && a.Running {
				if e.looking() {
					e.would(fmt.Sprintf("stop %s to finish setting it up, and start it again at the end", agent))
				} else {
					fmt.Fprintf(e.Out, "   Stopping %s to finish setting it up; it starts again at the end.\n", agent)
				}
				_, err := call(e, rootd.Request{Op: "stop", Agent: agent})
				if e.looking() {
					e.look.Stopped = true
				}
				return err
			}
		}
		return nil
	}

	step("Granting the room you share with the agent.")
	var have rootd.Response
	if !unmade {
		if have, err = call(e, rootd.Request{Op: "grants", Agent: agent}); err != nil {
			return err
		}
	}
	hasRoom := false
	for _, g := range have.Grants {
		hasRoom = hasRoom || strings.HasPrefix(g, "room=")
	}
	if hasRoom {
		fmt.Fprintln(e.Out, "   A room is already granted; carrying on.")
	} else if e.looking() {
		if err := pause(); err != nil {
			return err
		}
		e.would("wait for you to start a direct chat with the agent in Element, and ask you whether to grant it that room")
	} else {
		if err := pause(); err != nil {
			return err
		}
		// It must be a direct chat: Element sends its request to verify there,
		// making one if there is none, and the key holder joins only granted
		// rooms.
		exactly := ""
		if respelt {
			exactly = ", written exactly so"
		}
		fmt.Fprintf(e.Out, "   In Element, start a direct chat with %s%s. Waiting for the invitation …\n", who.UserID, exactly)
		granted := false
		var refused error
		err := waitFor(30*time.Minute, 5*time.Second, func() (bool, error) {
			_, err := keyholder(e, agent, []string{"invites", owner}, "", func(m map[string]any) string {
				if granted || refused != nil || m["from_owner"] != true {
					return ""
				}
				room, _ := m["room"].(string)
				if m["encrypted"] == "no" {
					fmt.Fprintf(e.Out, "   The room %s is not encrypted, so it is refused. Start a direct chat with the agent in Element, which encrypts it.\n", room)
					return ""
				}
				label := room
				if n, ok := m["name"].(string); ok && n != "" {
					label = fmt.Sprintf("%q (%s)", n, room)
				}
				if strings.HasPrefix(strings.ToLower(ask(e, fmt.Sprintf("   Grant the room %s? [y/N] ", label))), "y") {
					if _, err := call(e, rootd.Request{Op: "grant", Agent: agent, Kind: "room", Value: room}); err != nil {
						refused = err
					} else {
						granted = true
					}
				}
				return ""
			})
			if err == nil {
				err = refused
			}
			return granted, err
		})
		if err != nil {
			return fail("no room was granted: "+err.Error(), "invite the agent from Element, then run "+name.Command()+" new again")
		}
	}

	step("Comparing emoji, so that you and the agent trust each other.")
	if !e.looking() {
		if who, err = whoami(e, agent); err != nil {
			return err
		}
	}
	if who.Owner == owner {
		fmt.Fprintln(e.Out, "   Already done; carrying on.")
	} else if e.looking() {
		if err := pause(); err != nil {
			return err
		}
		e.would(fmt.Sprintf("have you compare emoji with %s in Element%s", agent, map[bool]string{true: "", false: ", unless you have done that"}[unmade]))
	} else {
		if err := pause(); err != nil {
			return err
		}
		if err := compareEmoji(e, agent, owner); err != nil {
			return err
		}
		fmt.Fprintln(e.Out, "   Verified.")
	}

	step("Starting the agent.")
	if e.looking() {
		return wouldStart(e, agent, unmade, true)
	}
	if _, err := call(e, rootd.Request{Op: "start", Agent: agent}); err != nil && !strings.Contains(err.Error(), "already running") {
		return err
	}
	sshFilter(e, agent, "start")
	if own != nil {
		fmt.Fprintf(e.Out, "\n%s is ready. Claude Code asks you to log in the first time, at its terminal: %s attach %s\n", agent, name.Command(), agent)
		fmt.Fprintln(e.Out, "The login is kept for this agent alone. Then say hello in the room; it should answer.")
		return nil
	}
	fmt.Fprintf(e.Out, "\n%s is ready. Say hello in the room; it should answer.\n", agent)
	return nil
}

// recordAgent makes the record of an agent that runs OpenCode. For one that
// is there already, it changes its model if one is named.
func recordAgent(e *Env, step func(string), r rootd.Request) error {
	step("Making the agent's record and accounts.")
	if _, err := call(e, r); err != nil {
		if !strings.Contains(err.Error(), "already an agent called") {
			return err
		}
		fmt.Fprintln(e.Out, "   Already made; carrying on.")
		if r.Model != "" {
			if _, err := call(e, rootd.Request{Op: "model", Agent: r.Agent, Value: r.Model}); err != nil {
				return err
			}
		}
	}
	return nil
}

// joined reports whether there is an agent of that name that runs Claude
// Code and is joined to Matrix.
func joined(e *Env, agent string) (bool, error) {
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return false, err
	}
	for _, a := range st.Agents {
		if a.Name == agent {
			return a.Matrix, nil
		}
	}
	return false, nil
}

// inMatrix reports whether an agent has a Matrix account of the program's
// making.
func inMatrix(a rootd.AgentStatus) bool { return a.Program == "" || a.Matrix }

type identity struct {
	LoggedIn bool   `json:"logged_in"`
	UserID   string `json:"user_id"`
	DeviceID string `json:"device_id"`
	Owner    string `json:"owner"`
}

func whoami(e *Env, agent string) (identity, error) {
	var id identity
	_, err := keyholder(e, agent, []string{"whoami"}, "", func(m map[string]any) string {
		if _, ok := m["logged_in"]; ok {
			b, _ := json.Marshal(m)
			json.Unmarshal(b, &id)
		}
		return ""
	})
	return id, err
}

// powerWarning warns when the agent's power in its room is a moderator's or
// more: it could then remove people or change the room's settings. Element's
// direct chats give the invited account the creator's power, and from room
// version 12 make it one of the creators, whose power cannot be lowered.
func powerWarning(level any) string {
	n, isNumber := level.(float64)
	if isNumber && n < 50 {
		return ""
	}
	if !isNumber {
		return "Note: the agent is one of the room's creators, as Element makes it in a direct chat, so it could remove people or change the room's settings, " +
			"and a creator's power cannot be lowered. Only " + name.Command() + " acts for the agent in Matrix, and the agent stops acting in the room if its members or settings change."
	}
	return fmt.Sprintf("Note: the agent has power level %d in the room, so it could remove people or change the room's settings. "+
		"If you would rather it could not, in Element open the room's settings, choose Roles & Permissions, and lower its level to 0.", int(n))
}

// compareEmoji has the owner and the agent compare emoji once, so that each
// trusts the other.
func compareEmoji(e *Env, agent, owner string) error {
	verified := false
	_, err := keyholder(e, agent, []string{"verify", owner}, "", func(m map[string]any) string {
		switch m["type"] {
		case "power":
			if w := powerWarning(m["level"]); w != "" {
				fmt.Fprintln(e.Out, "   "+w)
			}
		case "waiting":
			fmt.Fprintf(e.Out, "   %s\n", m["message"])
		case "refused":
			fmt.Fprintf(e.Out, "   %s\n", m["reason"])
		case "emoji":
			fmt.Fprintln(e.Out, "   The agent shows these emoji:")
			list, _ := m["emoji"].([]any)
			for _, x := range list {
				em, _ := x.(map[string]any)
				fmt.Fprintf(e.Out, "      %s  %s\n", em["symbol"], em["description"])
			}
			if strings.EqualFold(ask(e, "   Does Element show the same emoji, in the same order? Type yes or no: "), "yes") {
				return "yes"
			}
			return "no"
		case "verified":
			verified = true
		}
		return ""
	})
	if err != nil || !verified {
		return fail("the emoji comparison did not finish", "compare the emoji again: "+name.Command()+" verify "+agent)
	}
	return nil
}

// verify compares emoji with the owner again, as after the owner resets
// their identity, when the agent holds the owner's messages until it does.
// The agent is stopped for the comparison and started again after it. The
// owner's other agents on the machine then take the identity from this one,
// so that one comparison serves them all; with --from, that is all it does.
func verify(args []string, e *Env) error {
	if len(args) > 0 && args[0] == "--from" {
		if len(args) != 2 {
			return fail("give the agent that has compared emoji with you", "run "+name.Command()+" verify --from AGENT")
		}
		return passOn(e, args[1])
	}
	if err := need(args, 1, "the agent's name"); err != nil {
		return err
	}
	agent := args[0]
	cfg, err := loadConfig(e)
	if err != nil {
		return err
	}
	if e.looking() {
		return wouldVerify(e, agent)
	}
	owner := cfg.Owner
	running := false
	if st, err := call(e, rootd.Request{Op: "status"}); err == nil {
		for _, a := range st.Agents {
			if a.Name == agent {
				// Said before anything is stopped for it.
				if !inMatrix(a) {
					return noEmoji(agent)
				}
				running = a.Running
				if a.Owner != "" {
					owner = a.Owner
				}
			}
		}
	}
	if running {
		fmt.Fprintf(e.Out, "Stopping %s for the comparison.\n", agent)
		if _, err := call(e, rootd.Request{Op: "stop", Agent: agent}); err != nil {
			return err
		}
	}
	if err := compareEmoji(e, agent, owner); err != nil {
		return err
	}
	fmt.Fprintln(e.Out, "   Verified.")
	if running {
		if _, err := call(e, rootd.Request{Op: "start", Agent: agent}); err != nil {
			return err
		}
		sshFilter(e, agent, "start")
		fmt.Fprintf(e.Out, "%s started again.\n", agent)
	}
	return passOn(e, agent)
}

// noEmoji says that an agent has no Matrix account to compare emoji with.
func noEmoji(agent string) error {
	return fail(agent+" runs a program of its own, and has no Matrix account of "+name.Command()+"'s to compare emoji with",
		"if the program has its own messaging, verify it there")
}

// passOn has the owner's other agents on this machine take the owner's
// identity from an agent that confirmed it. No running agent is stopped.
func passOn(e *Env, from string) error {
	cfg, err := loadConfig(e)
	if err != nil {
		return err
	}
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return err
	}
	ownerOf := func(a rootd.AgentStatus) string {
		if a.Owner != "" {
			return a.Owner
		}
		return cfg.Owner
	}
	owner := ""
	for _, a := range st.Agents {
		if a.Name == from && inMatrix(a) {
			owner = ownerOf(a)
		}
	}
	if owner == "" {
		return fail("there is no agent called "+from+" that talks to you in Matrix", "run "+name.Command()+" status, which lists them")
	}
	var problems []string
	took := 0
	for _, a := range st.Agents {
		// An agent that runs a program of the owner's has no Matrix keys.
		if a.Name == from || !inMatrix(a) || ownerOf(a) != owner {
			continue
		}
		resp, err := call(e, rootd.Request{Op: "pass-on", Agent: a.Name, Value: from})
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", a.Name, err))
		case e.looking():
		case resp.Changed:
			took++
			when := "at its next start"
			if a.Running {
				when = "within a minute"
			}
			fmt.Fprintf(e.Out, "%s takes your identity from %s, %s.\n", a.Name, from, when)
		default:
			fmt.Fprintf(e.Out, "%s trusts this identity already.\n", a.Name)
		}
	}
	if took > 0 {
		fmt.Fprintln(e.Out, "You need not compare emoji with them. "+afterPassOn)
	}
	if len(problems) > 0 {
		return fail(strings.Join(problems, "\n"), "compare emoji with each agent named above: "+name.Command()+" verify AGENT")
	}
	return nil
}

// afterPassOn says what the owner may still see in Element for each agent,
// as Element 1.12.38 showed it.
const afterPassOn = "In its chat, Element may say that its digital identity was reset, because your own is new. " +
	"Your messages reach it all the same; click Withdraw verification to be rid of the notice."

// accountFree fails if another agent uses a Matrix account already.
func accountFree(e *Env, agent, account string) error {
	if _, err := call(e, rootd.Request{Op: "account", Kind: "check", Agent: agent, Value: account}); err != nil {
		return fail(err.Error(), "make a new Matrix account for this agent, then run "+name.Command()+" new again with --account")
	}
	return nil
}

// accountToMake checks what makeAccount is given before the homeserver is
// asked for anything, and returns the new account's name there and the
// registration secret.
func accountToMake(e *Env, secretFile, account string) (user, secret string, err error) {
	user, err = register.Localpart(account)
	if low := strings.ToLower(account); err != nil && low != account {
		if _, lowErr := register.Localpart(low); lowErr == nil {
			return "", "", fail("a new account's name can have no capital letters, and "+account+" has some", "give --account "+low)
		}
	}
	if err != nil {
		return "", "", fail(err.Error(), "give --account as @agent:server")
	}
	secret, warning, err := register.ReadSecret(secretFile)
	if err != nil {
		// The secret itself may have been given in place of its file's path.
		var at *fs.PathError
		if errors.As(err, &at) {
			err = at.Err
		}
		return "", "", fail("reading the file given for the registration secret: "+err.Error(),
			"give a file holding the homeserver's registration_shared_secret, readable by you")
	}
	if warning != "" {
		fmt.Fprintf(e.Err, "warning: %s\n", warning)
	}
	return user, secret, nil
}

// makeAccount makes the agent's Matrix account with the homeserver's
// registration secret, and returns the password it chose, which it shows
// once. If the account exists already, it returns no password, so that
// the owner is asked for it.
func makeAccount(e *Env, homeserver, secretFile, account string) (string, error) {
	user, secret, err := accountToMake(e, secretFile, account)
	if err != nil {
		return "", err
	}
	pw := register.NewPassword()
	id, err := register.Account(context.Background(), homeserver, secret, user, pw)
	switch {
	case errors.Is(err, register.ErrInUse):
		fmt.Fprintf(e.Out, "   The account %s exists already.\n", account)
		return "", nil
	case err != nil && id == "":
		return "", fail("making the account "+account+": "+err.Error(), "check the secret and the homeserver's address")
	case id != account:
		return "", fail(fmt.Sprintf("the homeserver made %s, not %s", id, account),
			"give --account with the homeserver's own server name")
	}
	if err != nil {
		fmt.Fprintf(e.Err, "warning: %v\n", err)
	}
	fmt.Fprintf(e.Out, "   Made the account %s. Its password, shown only now; keep it in your password store:\n\n      %s\n\n", account, pw)
	return pw, nil
}

// recoverIdentity logs in to an account that has an identity already, as
// when the agent was made before, and recovers that identity with the
// recovery key shown then. Recovery also restores the agent's trust in its
// owner, so no new comparison of emoji is needed.
func recoverIdentity(e *Env, agent, account, owner, pw string) (map[string]any, error) {
	fmt.Fprintf(e.Out, "   The account %s already has an identity, from when the agent was made before.\n", account)
	key, err := e.Password("   Its recovery key, shown then: ")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	var logged []string
	code, err := keyholder(e, agent, []string{"recover", account, name.DeviceName(agent, "key holder"), owner}, pw+"\n"+strings.TrimSpace(key),
		func(m map[string]any) string {
			if l, ok := m["log"].(string); ok {
				logged = append(logged, l)
			} else if m["recovered"] == true {
				result = m
			}
			return ""
		})
	if err != nil || code != 0 || result == nil {
		return nil, fail("recovering the agent's identity failed: "+strings.Join(logged, "; "),
			"check the recovery key, then run "+name.Command()+" new again")
	}
	fmt.Fprintf(e.Out, "   Recovered the identity, as %s on device %s.\n", result["user_id"], result["device_id"])
	return result, nil
}
