package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"smith/internal/creds"
	"smith/internal/name"
	"smith/internal/rootd"
	"smith/internal/signing"
	"smith/internal/sshfilter"
)

// boxView is where, inside a box, the root service leaves the box's view of
// its grants (rootd.ViewFile); it is not there on the host.
var boxView = filepath.Join(name.RuntimeDir(), "secrets", rootd.ViewFile)

// credsCmd says what an agent may use and whether each grant is in order,
// never with a value.
func credsCmd(args []string, e *Env) error {
	if len(args) == 0 {
		if _, err := os.Stat(boxView); err == nil {
			return credsInBox(e)
		}
		return credsAll(e)
	}
	return credsAgent(args[0], e)
}

func ownerEnv() (creds.Env, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return creds.Env{}, err
	}
	return creds.Local(home, creds.OwnerKeys()), nil
}

func agentGrants(e *Env, agent string) ([]creds.State, error) {
	resp, err := call(e, rootd.Request{Op: "grants", Agent: agent})
	if err != nil {
		return nil, err
	}
	env, err := ownerEnv()
	if err != nil {
		return nil, err
	}
	env.SigningPublic = func() (string, error) { return signing.PublicLine(e.signingDir(agent)) }
	env.ClaudeDir = e.claudeDir(agent)
	var out []creds.State
	for _, g := range resp.Grants {
		kind, value, _ := strings.Cut(g, "=")
		out = append(out, creds.Check(kind, value, env))
	}
	return out, nil
}

func credsAgent(agent string, e *Env) error {
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return err
	}
	state := ""
	for _, a := range st.Agents {
		if a.Name == agent {
			state = "stopped"
			if a.Running {
				state = "running"
			}
		}
	}
	if state == "" {
		return fail("there is no agent called "+agent, "see "+name.Command()+" status")
	}
	states, err := agentGrants(e, agent)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Out, "%s (%s): what it may use\n", agent, state)
	for _, s := range states {
		fmt.Fprintln(e.Out, s.Line())
	}
	if len(states) == 0 {
		fmt.Fprintln(e.Out, creds.None)
	}
	var held []string
	for _, s := range states {
		held = append(held, s.Grant)
	}
	if b := heldBundles(agent, held); len(b) > 0 {
		fmt.Fprintf(e.Out, "Bundles held in full: %s\n", strings.Join(b, " "))
	}
	fmt.Fprintln(e.Out, creds.Footer)
	return nil
}

func credsAll(e *Env) error {
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return err
	}
	if len(st.Agents) == 0 {
		fmt.Fprintf(e.Out, "No agents yet. Make one with %s new.\n", name.Command())
		return nil
	}
	fmt.Fprintf(e.Out, "%-20s %-8s %s\n", "AGENT", "STATE", "GRANTS")
	for _, a := range st.Agents {
		state := "stopped"
		if a.Running {
			state = "running"
		}
		states, err := agentGrants(e, a.Name)
		if err != nil {
			return err
		}
		var ok, bad []string
		for _, s := range states {
			if s.State == creds.OK {
				ok = append(ok, s.Grant)
			} else {
				bad = append(bad, fmt.Sprintf("%s (%s)", s.Grant, s.State))
			}
		}
		line := strings.Join(append(ok, bad...), " ")
		if line == "" {
			line = "(none)"
		}
		fmt.Fprintf(e.Out, "%-20s %-8s %s\n", a.Name, state, line)
	}
	fmt.Fprintf(e.Out, "Details: %s creds AGENT\n", name.Command())
	return nil
}

// credsInBox prints the host's view of this box, then checks what works in
// the box itself.
func credsInBox(e *Env) error {
	b, err := os.ReadFile(boxView)
	if err != nil {
		return err
	}
	view, grantList, _ := strings.Cut(string(b), "grants:\n")
	for _, l := range strings.Split(strings.TrimRight(view, "\n"), "\n") {
		if !strings.HasPrefix(l, "#") {
			fmt.Fprintln(e.Out, l)
		}
	}
	home, _ := os.UserHomeDir()
	fmt.Fprintln(e.Out, "\nLive checks, in this box:")
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock == "" {
		fmt.Fprintln(e.Out, "  ssh agent: no socket (SSH_AUTH_SOCK is not set)")
	} else if keys, err := sshfilter.AgentFingerprints(sock); err != nil {
		fmt.Fprintf(e.Out, "  ssh agent: %v\n", err)
	} else {
		fmt.Fprintf(e.Out, "  ssh agent: %d key(s) offered\n", len(keys))
	}
	for _, g := range strings.Split(grantList, "\n") {
		kind, value, _ := strings.Cut(strings.TrimSpace(g), "=")
		switch kind {
		case "token":
			p := filepath.Join(creds.Config(home), "tokens", value)
			if f, err := os.Open(p); err == nil {
				f.Close()
				fmt.Fprintf(e.Out, "  token file readable: %s\n", p)
			} else {
				fmt.Fprintf(e.Out, "  token file NOT readable: %s\n", p)
			}
		case "env":
			v, _, _ := strings.Cut(value, "=token:")
			if os.Getenv(v) != "" {
				fmt.Fprintf(e.Out, "  %s is set (value not shown)\n", v)
			} else {
				fmt.Fprintf(e.Out, "  %s is NOT set in this shell\n", v)
			}
		case "gpu":
			cards, _ := filepath.Glob(filepath.Join(creds.DevDir, "nvidia[0-9]*"))
			if _, err := os.Stat(filepath.Join(creds.DevDir, "nvidiactl")); err == nil && len(cards) > 0 {
				fmt.Fprintf(e.Out, "  the card's device files are here: %d card(s)\n", len(cards))
			} else {
				fmt.Fprintln(e.Out, "  the card's device files are NOT here: they come at the agent's next start, if the host has a card")
			}
		}
	}
	for _, d := range []string{".aws", ".config/gcloud", ".config/gh", ".config/glab-cli"} {
		if entries, err := os.ReadDir(filepath.Join(home, d)); err == nil && len(entries) > 0 {
			fmt.Fprintf(e.Out, "  present: ~/%s\n", d)
		}
	}
	fmt.Fprintf(e.Out, "\nTo change what this agent may use, on the host: %s grant|revoke AGENT KIND VALUE\n", name.Command())
	return nil
}

// keys prints each agent's own signing key, made under its sign grant, to
// register on a forge so that its signatures show as verified there.
func keys(e *Env) error {
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return err
	}
	n := 0
	for _, a := range st.Agents {
		line, err := signing.PublicLine(e.signingDir(a.Name))
		if err != nil {
			continue
		}
		fmt.Fprintf(e.Out, "%s: %s\n", a.Name, strings.TrimSpace(line))
		n++
	}
	if n == 0 {
		fmt.Fprintf(e.Out, "No agent has a signing key. Grant one with %s grant AGENT sign yes; it is made at the agent's next start.\n", name.Command())
	}
	return nil
}
