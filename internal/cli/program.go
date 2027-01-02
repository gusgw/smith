package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"smith/internal/creds"
	"smith/internal/name"
	"smith/internal/pin"
	"smith/internal/rootd"
	"smith/internal/units"
	"smith/internal/version"
)

// An agent may run a program of its owner's in its box in place of
// OpenCode: Claude Code, chosen by name, or any program the owner names.
// Such an agent is made without a Matrix account, a model or
// a room: the command makes its record, fetches Claude Code if that is the
// program and the machine has not got it, and starts it. The owner then
// attaches a terminal to the program's own. Claude Code can also be joined to
// Matrix, with --account, and is then made as an OpenCode agent is.

// newProgram makes an agent that runs p and is not in Matrix.
func newProgram(e *Env, agent, folder string, p *rootd.Program) error {
	n := 0
	step := func(text string) { n++; fmt.Fprintf(e.Out, "\n%d. %s\n", n, text) }
	e.margin = "   "
	changed, err := recordProgram(e, step, agent, folder, "", p)
	if err != nil {
		return err
	}
	step("Starting the agent.")
	if e.looking() {
		_, made, err := known(e, agent)
		if err != nil {
			return err
		}
		return wouldStart(e, agent, !made, false)
	}
	_, err = call(e, rootd.Request{Op: "start", Agent: agent, Display: creds.WaylandSocket()})
	running := err != nil && strings.Contains(err.Error(), "already running")
	if err != nil && !running {
		return err
	}
	sshFilter(e, agent, "start")
	if running && changed {
		fmt.Fprintf(e.Out, "   %s is running, with what it ran before. Restart it to run the new: %s restart %s\n", agent, name.Command(), agent)
	}
	fmt.Fprintf(e.Out, "\n%s is ready. Attach your terminal to its program: %s attach %s\n", agent, name.Command(), agent)
	if p.Kind == rootd.ClaudeCode {
		fmt.Fprintln(e.Out, "Claude Code asks you to log in the first time; the login is kept for this agent alone.")
	}
	return nil
}

// recordProgram makes the record of an agent that runs p, and fetches Claude
// Code if that is p and the machine has not got it. For an agent that is
// there already, it changes what the agent runs, from its next start, and
// reports whether it did.
func recordProgram(e *Env, step func(string), agent, folder, owner string, p *rootd.Program) (bool, error) {
	step("Making the agent's record.")
	changed := false
	if _, err := call(e, rootd.Request{Op: "new", Agent: agent, Folder: folder, Owner: owner, Program: p}); err != nil {
		if !strings.Contains(err.Error(), "already an agent called") {
			return false, err
		}
		fmt.Fprintln(e.Out, "   Already made; carrying on.")
		resp, err := call(e, rootd.Request{Op: "program", Agent: agent, Program: p})
		if err != nil {
			return false, err
		}
		if changed = resp.Changed; changed && !e.looking() {
			fmt.Fprintf(e.Out, "   From its next start it runs %s.\n", resp.Program)
		}
	}
	if p.Kind == rootd.ClaudeCode {
		step("Fetching Claude Code, if this machine has not got it.")
		have, err := call(e, rootd.Request{Op: "install", Kind: rootd.ClaudeCode, Value: "check"})
		if err != nil {
			return false, err
		}
		if have.Installed {
			fmt.Fprintf(e.Out, "   %s is here already; carrying on.\n", have.Program)
		} else if e.looking() {
			e.would(fmt.Sprintf("fetch %s, about %d MB, and check it against its checksum", have.Program, have.Release.Size>>20))
		} else {
			fmt.Fprintf(e.Out, "   Fetching %s, about %d MB, and checking it against its checksum …\n", have.Program, have.Release.Size>>20)
			if err := fetchClaudeCode(e, *have.Release); err != nil {
				return false, fail("fetching "+have.Program+" failed: "+err.Error(), "check this machine's network, then run the same command again")
			}
			fmt.Fprintln(e.Out, "   Fetched, and its checksum is the pinned one.")
		}
	}
	return changed, nil
}

// fetchTime is how long the download of Claude Code may take.
const fetchTime = 30 * time.Minute

// fetchClaudeCode downloads a release of Claude Code as the owner, and
// passes it on, as it comes, to the root service, which checks it and
// keeps it only if it is the pinned one.
func fetchClaudeCode(e *Env, release pin.Release) error {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTime)
	defer cancel()
	body, err := release.Open(ctx)
	if err != nil {
		return err
	}
	defer body.Close()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: e.Socket, Net: "unix"})
	if err != nil {
		return unreachable(e, err)
	}
	defer conn.Close()
	req, _ := json.Marshal(rootd.Request{Op: "install", Kind: rootd.ClaudeCode, Version: version.Version})
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return err
	}
	tell := progress(e, "fetched")
	passed := int64(0)
	buf := make([]byte, 256<<10)
	var cut, refused error
	for passed < release.Size && cut == nil && refused == nil {
		n, err := body.Read(buf[:min(int64(len(buf)), release.Size-passed)])
		if n > 0 {
			// A root service that has said no reads no further.
			_, refused = conn.Write(buf[:n])
			passed += int64(n)
			tell(int64(n))
		}
		cut = err
	}
	conn.CloseWrite()
	var resp rootd.Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return fmt.Errorf("the root service did not answer: %w", err)
	}
	switch {
	case resp.OK:
		return nil
	case passed < release.Size && cut != nil && cut != io.EOF:
		return fmt.Errorf("the download was cut short after %s: %w", sizeText(passed), cut)
	}
	return errors.New(resp.Error)
}

// programFlags is the program that the options of new choose, or nil for
// an agent that runs OpenCode. words are what followed the options, which
// are the program's arguments; given are the options that belong to an
// agent that runs OpenCode, by name, where they were given.
func programFlags(claude bool, program string, words []string, given map[string]bool) (*rootd.Program, error) {
	switch {
	case claude && program != "":
		return nil, fail("--claude and --program each choose what the agent runs", "give one of them")
	case !claude && program == "":
		if len(words) > 0 {
			return nil, fail(fmt.Sprintf("there are words after the options: %s", strings.Join(words, " ")),
				"a program's arguments follow --, and go with --claude or --program; otherwise leave them out")
		}
		return nil, nil
	}
	for _, f := range []string{"account", "owner", "model", "model-token", "registration-secret"} {
		if matrix := f != "model" && f != "model-token"; claude && matrix {
			continue
		}
		if given[f] {
			return nil, fail(fmt.Sprintf("--%s is for an agent that %s connects to Matrix and to a model; one that runs a program of its own has neither", f, name.Command()),
				"leave --"+f+" out")
		}
	}
	if claude {
		return &rootd.Program{Kind: rootd.ClaudeCode, Args: words, Matrix: given["account"]}, nil
	}
	return &rootd.Program{Kind: rootd.OwnProgram, Path: program, Args: words}, nil
}

// runsAlone asks whether an agent runs a program of its own and is not in
// Matrix, and whether it is running now.
func runsAlone(e *Env, agent string) (own, running bool, err error) {
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return false, false, err
	}
	for _, a := range st.Agents {
		if a.Name == agent {
			return !inMatrix(a), a.Running, nil
		}
	}
	return false, false, nil
}

// claudeDir is the folder of an agent's Claude Code, in its record.
func (e *Env) claudeDir(agent string) string {
	if e.ClaudeDir != nil {
		return e.ClaudeDir(agent)
	}
	return units.ClaudeDir(agent)
}

// keepClaudeCode brings a machine that has Claude Code, or an agent that
// runs it, up to the pinned release, as set-up does for OpenCode, so that
// an upgrade of the program leaves no Claude Code agent unable to start,
// and removes the releases it replaces: an agent that still runs one keeps
// it until it stops, since its box holds the file open. A machine that has
// never had a Claude Code agent is left without it.
func keepClaudeCode(e *Env, stateDir string, release pin.Release) error {
	if !rootd.ClaudeInstalled(stateDir) && !rootd.ClaudeAgents(stateDir) {
		return nil
	}
	bin := rootd.ClaudeBinary(stateDir, release)
	if _, err := os.Stat(bin); err != nil && e.looking() {
		e.would(fmt.Sprintf("download Claude Code %s, about %d MB, which this machine's Claude Code agents run", release.Version, release.Size>>20))
	} else if err != nil {
		fmt.Fprintf(e.Out, "Downloading Claude Code %s, which this machine's Claude Code agents run …\n", release.Version)
		ctx, cancel := context.WithTimeout(context.Background(), fetchTime)
		defer cancel()
		body, err := release.Open(ctx)
		if err == nil {
			defer body.Close()
			_, err = rootd.InstallClaudeCode(stateDir, release, body)
		}
		if err != nil {
			return fail("downloading Claude Code failed: "+err.Error(), "check the network, then run setup again")
		}
	}
	releases := filepath.Dir(filepath.Dir(bin))
	entries, _ := os.ReadDir(releases)
	for _, old := range entries {
		if old.Name() != release.Version && e.looking() {
			e.would(fmt.Sprintf("remove Claude Code %s, which %s replaces", old.Name(), release.Version))
		} else if old.Name() != release.Version {
			if err := os.RemoveAll(filepath.Join(releases, old.Name())); err == nil {
				fmt.Fprintf(e.Out, "Removed Claude Code %s, which %s replaces.\n", old.Name(), release.Version)
			}
		}
	}
	return nil
}
