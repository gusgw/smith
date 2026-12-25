package cli

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"smith/internal/creds"
	"smith/internal/doctor"
	"smith/internal/name"
	"smith/internal/rootd"
	"smith/internal/version"
)

// doctorCmd checks the machine, the installation and every agent, and says
// every problem at once, each with what fixes it. It fails if there is any
// problem, so that a script can rely on it.
func doctorCmd(e *Env) error {
	var problems, warnings int
	report := func(f doctor.Finding) {
		switch {
		case f.OK:
			fmt.Fprintf(e.Out, "  ok       %s\n", f.What)
		case f.Warn:
			warnings++
			fmt.Fprintf(e.Out, "  WARNING  %s\n           To fix it: %s.\n", f.What, f.Fix)
		default:
			problems++
			fmt.Fprintf(e.Out, "  PROBLEM  %s\n           To fix it: %s.\n", f.What, f.Fix)
		}
	}

	fmt.Fprintln(e.Out, "The machine")
	check := e.Machine
	if check == nil {
		check = func() []doctor.Finding { return doctor.Machine(doctor.Local()) }
	}
	for _, f := range check() {
		report(f)
	}

	fmt.Fprintln(e.Out, "The installation")
	for _, f := range installation(e) {
		report(f)
	}

	if st, err := call(e, rootd.Request{Op: "status"}); err == nil {
		if len(st.Agents) > 0 {
			fmt.Fprintln(e.Out, "The agents")
		}
		for _, a := range st.Agents {
			for _, f := range agentFindings(e, a) {
				report(f)
			}
		}
	}

	switch {
	case problems > 0:
		return fail(fmt.Sprintf("%d problem(s) and %d warning(s), above", problems, warnings), "fix each as it says, then run "+name.Command()+" doctor again")
	case warnings > 0:
		fmt.Fprintf(e.Out, "No problems, but %d warning(s), above.\n", warnings)
	default:
		fmt.Fprintln(e.Out, "No problems.")
	}
	return nil
}

// fine and trouble make findings of the installation and the agents.
func fine(what string) doctor.Finding         { return doctor.Finding{OK: true, What: what} }
func trouble(what, fix string) doctor.Finding { return doctor.Finding{What: what, Fix: fix} }

// installation checks the configuration, the root service, and whether the
// homeserver and the model endpoint answer.
func installation(e *Env) []doctor.Finding {
	var out []doctor.Finding
	cfg, err := loadConfig(e)
	if err != nil {
		f, _ := err.(*Fail)
		out = append(out, trouble("the configuration "+e.Config+" is not in order: "+f.What, f.Fix))
	} else {
		out = append(out, fine("the configuration is in order, with OpenCode "+cfg.OpenCode.Version))
	}

	if v, err := rootd.Call(e.Socket, rootd.Request{Op: "version"}); err == nil && v.Version != "" && v.Version != version.Version {
		out = append(out, trouble("the root service is version "+v.Version+" and this command "+version.Version+", as after an upgrade that did not restart it",
			"restart it: sudo systemctl restart "+name.RootService()+".service"))
	} else if err == nil {
		out = append(out, fine("every part of the installation is version "+version.Version))
	}
	if _, err := call(e, rootd.Request{Op: "status"}); err != nil {
		f, isFail := err.(*Fail)
		if isFail {
			out = append(out, trouble(f.What, f.Fix))
		} else {
			out = append(out, trouble("the root service: "+err.Error(), "see sudo journalctl -u "+name.RootService()+", or systemctl status "+name.RootService()))
		}
	} else {
		out = append(out, fine("the root service answers"))
	}

	if cfg == nil {
		return out
	}
	get := e.Get
	if get == nil {
		get = httpGet
	}
	hs := strings.TrimRight(cfg.Homeserver, "/") + "/_matrix/client/versions"
	if code, err := get(hs); err != nil || code != http.StatusOK {
		out = append(out, trouble("the homeserver does not answer at "+cfg.Homeserver+": "+why(code, err),
			"check the address, and this machine's network; change it with sudo "+name.Command()+" setup"))
	} else {
		out = append(out, fine("the homeserver answers at "+cfg.Homeserver))
	}
	// The endpoint may ask for a key, which only the boxes have: any answer
	// at all shows it is there.
	models := strings.TrimRight(cfg.Model.Endpoint, "/") + "/models"
	if code, err := get(models); err != nil || code >= 500 {
		out = append(out, trouble("the model endpoint does not answer at "+cfg.Model.Endpoint+": "+why(code, err),
			"check the address, and this machine's network; change it with sudo "+name.Command()+" setup"))
	} else {
		out = append(out, fine("the model endpoint answers at "+cfg.Model.Endpoint))
	}
	return out
}

func why(code int, err error) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("it answered %d", code)
}

func httpGet(url string) (int, error) {
	c := &http.Client{Timeout: 10 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// agentFindings checks one agent: its box and its services, its
// self-check, rooms it stopped acting in, its ssh filter, its model, and
// each of its grants.
func agentFindings(e *Env, a rootd.AgentStatus) []doctor.Finding {
	var out []doctor.Finding
	who := a.Name + ": "
	if !a.Running && (a.KeyHolder == "active" || a.Bridge == "active") {
		// Stopped as a whole, an agent has no key holder or bridge either.
		out = append(out, trouble(who+"its box is not running, though its key holder or bridge is: the box stopped by itself",
			"see "+name.Command()+" logs "+a.Name+" for why, then "+name.Command()+" restart "+a.Name))
	} else if !a.Running {
		out = append(out, fine(who+"stopped; start it with "+name.Command()+" start "+a.Name))
	} else if a.KeyHolder != "" && (a.KeyHolder != "active" || a.Bridge != "active") {
		out = append(out, trouble(fmt.Sprintf("%srunning, but its key holder is %s and its bridge %s", who, orDash(a.KeyHolder), orDash(a.Bridge)),
			"see "+name.Command()+" logs "+a.Name+", then "+name.Command()+" restart "+a.Name))
	} else {
		out = append(out, fine(who+"running"))
	}
	if t := selfCheckText(a); t != "" {
		out = append(out, trouble(who+strings.TrimPrefix(t, ", "), "see "+name.Command()+" logs "+a.Name))
	}
	if a.Stopped > 0 {
		out = append(out, trouble(fmt.Sprintf("%sstopped acting in %d room(s) that changed", who, a.Stopped),
			"look at the change and accept it with "+name.Command()+" accept "+a.Name))
	}
	if a.IdentityChanged {
		out = append(out, trouble(who+"your Matrix identity is not the one you confirmed by emoji, so the agent takes nothing from you and says nothing in the room",
			"compare emoji again: "+name.Command()+" verify "+a.Name))
	}
	for _, p := range a.Open {
		out = append(out, trouble(who+p+" is hidden from it, but is open in its running box",
			"restart it: "+name.Command()+" restart "+a.Name))
	}
	if a.Running && !e.Root() {
		if s := sshProblem(e, a.Name); s != "" {
			out = append(out, trouble(who+s, "start it, or load the key in your ssh agent"))
		}
	}
	if old := olderParts(a); a.Running && old != "" {
		out = append(out, trouble(who+"runs "+old+", and this installation is "+version.Version+", as after an upgrade",
			"restart it: "+name.Command()+" restart "+a.Name))
	}
	if a.Model == "" {
		out = append(out, trouble(who+"has no model, and there is no default", "give it one: "+name.Command()+" model "+a.Name+" NAME"))
	}
	if states, err := agentGrants(e, a.Name); err == nil {
		for _, s := range states {
			if s.State != creds.OK {
				out = append(out, trouble(fmt.Sprintf("%s%s is %s: %s", who, s.Grant, s.State, s.Detail),
					"see "+name.Command()+" creds "+a.Name))
			}
		}
	}
	return out
}
