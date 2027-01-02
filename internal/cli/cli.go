// Package cli is the command line: setting up the machine,
// making an agent, starting, stopping and inspecting it, and its grants.
// Every error names what failed and the command or setting that fixes it.
package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"smith/internal/config"
	"smith/internal/creds"
	"smith/internal/doctor"
	grantrec "smith/internal/grants"
	"smith/internal/name"
	"smith/internal/rootd"
	"smith/internal/sshfilter"
	"smith/internal/units"
	"smith/internal/version"
)

// Env is what a command reads and writes; tests replace it.
type Env struct {
	In     *bufio.Reader
	Out    io.Writer
	Err    io.Writer
	Socket string // the root service's socket
	Config string // the configuration file
	// Password reads a password without showing it.
	Password func(prompt string) (string, error)
	// Root reports whether the command runs as root.
	Root func() bool
	// UserCtl runs systemctl --user with these arguments, for the owner's
	// ssh filter; nil runs it for real.
	UserCtl func(args ...string) ([]byte, error)
	// Machine checks the machine; nil checks this one.
	Machine func() []doctor.Finding
	// Group says whether the machine has a group, and which accounts are in
	// it; nil asks this machine.
	Group func(group string) (there bool, accounts []string)
	// StateDir is where set-up puts OpenCode and looks for Claude Code;
	// empty is its place on this machine.
	StateDir string
	// Get fetches a web address and returns its status code; nil fetches it.
	Get func(url string) (int, error)
	// SigningDir is the folder of an agent's own signing key; nil is its
	// place in the agent's record.
	SigningDir func(agent string) string
	// AttachSocket is an agent's terminal service, PeerCheck checks the
	// process at its other end, and Stdin is the command's input; nil are
	// the real ones.
	AttachSocket func(agent string) string
	PeerCheck    func(c *net.UnixConn, agent string) error
	Stdin        io.Reader
	// ClaudeDir is the folder of an agent's Claude Code; nil is its place
	// in the agent's record.
	ClaudeDir func(agent string) string
	// AgentDir is an agent's record, of which the owner's parts are read
	// by an export and written by an import; nil is its place on this
	// machine.
	AgentDir func(agent string) string

	// look, if set, has the command only say what it would do (look.go);
	// said counts the things said, and margin goes before each.
	look   *rootd.Look
	said   int
	margin string
}

func (e *Env) attachSocket(agent string) string {
	if e.AttachSocket != nil {
		return e.AttachSocket(agent)
	}
	return units.AttachSocket(agent)
}

func (e *Env) peerCheck(c *net.UnixConn, agent string) error {
	if e.PeerCheck != nil {
		return e.PeerCheck(c, agent)
	}
	return peerInBox(c, agent)
}

func (e *Env) stdin() io.Reader {
	if e.Stdin != nil {
		return e.Stdin
	}
	return os.Stdin
}

// signingDir is the folder of an agent's own signing key.
func (e *Env) signingDir(agent string) string {
	if e.SigningDir != nil {
		return e.SigningDir(agent)
	}
	return units.SigningDir(agent)
}

// userCtl runs systemctl --user. A unit file installed since the owner's
// service manager started is not known to it until it reloads, so a
// failure is retried once after a reload.
func (e *Env) userCtl(args ...string) error {
	run := e.UserCtl
	if run == nil {
		run = systemctlUser
	}
	if _, err := run(args...); err == nil {
		return nil
	}
	run("daemon-reload")
	if out, err := run(args...); err != nil {
		return fmt.Errorf("systemctl --user %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}

// systemctlUser runs systemctl --user. Without a desktop or login session,
// as under sudo or in a script, XDG_RUNTIME_DIR may be unset; the owner's
// service manager is still found in its usual place.
func systemctlUser(args ...string) ([]byte, error) {
	cmd := exec.Command("systemctl", append([]string{"--user"}, args...)...)
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		dir := fmt.Sprintf("/run/user/%d", os.Getuid())
		if _, err := os.Stat(dir); err == nil {
			cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+dir)
		}
	}
	return cmd.CombinedOutput()
}

// sshFilter starts, stops, enables or disables the agent's ssh filter, a
// user service of the owner's. Run as root, as at boot, there is no owner's
// service manager to ask; the filter then starts when the owner logs in, if
// enabled.
func sshFilter(e *Env, agent string, args ...string) {
	if e.Root() {
		return
	}
	if e.looking() {
		words := map[string]string{"start": "start the ssh filter of %s, a service of your own account", "stop": "stop the ssh filter of %s",
			"enable": "have the ssh filter of %s start when you log in", "disable": "no longer have the ssh filter of %s start when you log in"}[args[0]]
		if slices.Contains(args, "--now") {
			words += ", and stop it now"
		}
		e.would(fmt.Sprintf(words, agent))
		return
	}
	// setup may have rewritten the unit file since the owner's service
	// manager last read it.
	if args[0] == "start" || args[0] == "enable" {
		run := e.UserCtl
		if run == nil {
			run = systemctlUser
		}
		run("daemon-reload")
	}
	if err := e.userCtl(append(args, units.SSHUnit(agent))...); err != nil {
		fmt.Fprintf(e.Err, "warning: %v; ssh keys will not reach %s until the filter runs: systemctl --user start %s\n", err, agent, units.SSHUnit(agent))
	}
}

// Fail is an error that says what to do.
type Fail struct{ What, Fix string }

func (f *Fail) Error() string {
	if f.Fix == "" {
		return f.What
	}
	return f.What + "\n  To fix it: " + f.Fix
}

func fail(what, fix string) error { return &Fail{What: what, Fix: fix} }

// Run runs one command and returns the exit code.
func Run(args []string, e *Env) int {
	args, e, err := onlyLook(args, e)
	if err != nil {
		fmt.Fprintf(e.Err, "%s: %v\n", name.Command(), err)
		return 1
	}
	if len(args) == 0 {
		usage(e.Err)
		return 2
	}
	switch args[0] {
	case "--version", "version":
		fmt.Fprintf(e.Out, "%s %s\n", name.Command(), version.Version)
	case "setup":
		err = setup(args[1:], e)
	case "new":
		err = newAgent(args[1:], e)
	case "start", "stop", "enable", "disable", "remove":
		err = simple(args[0], args[1:], e)
	case "export":
		err = exportAgent(args[1:], e)
	case "import":
		err = importAgent(args[1:], e)
	case "restart":
		if err = simple("stop", args[1:], e); err == nil {
			err = simple("start", args[1:], e)
		}
	case "status":
		err = status(e)
	case "requests":
		err = requests(args[1:], e)
	case "grant", "revoke":
		err = grant(args[0], args[1:], e)
	case "grants":
		err = grants(args[1:], e)
	case "creds":
		err = credsCmd(args[1:], e)
	case "bundles":
		err = bundles(e)
	case "model":
		err = modelCmd(args[1:], e)
	case "pin":
		err = pinCmd(args[1:], e)
	case "judge":
		err = judgeCmd(args[1:], e)
	case "doctor":
		err = doctorCmd(e)
	case "profile":
		err = profile(args[1:], e)
	case "logs":
		err = logs(args[1:], e)
	case "attach":
		err = attachTo(args[1:], e)
	case "shell":
		err = shellIn(args[1:], e)
	case "keys":
		err = keys(e)
	case "verify":
		err = verify(args[1:], e)
	case "accept":
		err = acceptChanges(args[1:], e)
	case "share":
		err = share(args[1:], e)
	case "help", "--help", "-h":
		usage(e.Out)
	default:
		usage(e.Err)
		return 2
	}
	var status ExitStatus
	if errors.As(err, &status) {
		return int(status)
	}
	if err != nil {
		fmt.Fprintf(e.Err, "%s: %v\n", name.Command(), err)
		e.lookEnded(err)
		return 1
	}
	e.lookEnded(nil)
	return 0
}

func usage(w io.Writer) {
	c := name.Command()
	fmt.Fprintf(w, `usage:
  sudo %[1]s setup --homeserver URL --owner @you:server --endpoint URL [--model NAME] [--token-file PATH]
  %[1]s new AGENT --folder PATH --account @agent:server --model NAME [--owner @you:server] [--model-token NAME]
                                          [--registration-secret FILE], to make the account as well
  %[1]s new AGENT --folder PATH --claude [--account @agent:server] [-- ARGS...]
                                          an agent that runs Claude Code in its box in place of OpenCode,
                                          in a Matrix room only with --account; ARGS are Claude Code's own
  %[1]s new AGENT --folder PATH --program PATH [-- ARGS...]
                                          an agent that runs a program of yours there instead; run again,
                                          either changes what the agent runs, from its next start
  %[1]s model AGENT [NAME]                the agent's model, or change it from its next start
  %[1]s pin AGENT [off | SERVICE HOST[,HOST...] [PRECISION]]
                                          keep the agent's model to these hosts behind openrouter or
                                          vercel (alpha), from its next start; or show or end the pin
  %[1]s judge AGENT [record | off]        have a judge record what it would have decided about the agent's
                                          requests, from its next start, while you answer them all as
                                          before; or end that; or show how its verdicts compare with yours
  %[1]s start AGENT | stop AGENT | restart AGENT | status | logs AGENT
  %[1]s requests [AGENT]                  how often an agent asked you for leave, against the work it did
  %[1]s attach AGENT                      OpenCode's own interface on the agent's session, or the terminal
                                          of an agent's own program, left with Ctrl-] pressed three times
  %[1]s shell AGENT [-- COMMAND [ARGS]]   a shell in the agent's box, restricted as its commands are,
                                          or one command run there without a terminal
  %[1]s verify AGENT                      compare emoji with the agent again, as after resetting your identity;
                                          your other agents here then trust it too
  %[1]s verify --from AGENT               your other agents here take your identity from AGENT, without emoji
  %[1]s accept AGENT                      accept a change to the agent's room, which stops it acting there
  %[1]s share AGENT AGENT...              share a room between these agents: the one that you have invited
                                          them all to in Element
  %[1]s enable AGENT | disable AGENT     start an agent at boot, or stop doing so
  %[1]s grant AGENT KIND VALUE | revoke AGENT KIND VALUE | grants AGENT
  %[1]s grant AGENT bundle WORD | revoke AGENT bundle WORD | bundles
                                          a named group of grants, ~/.config/%[1]s/bundles/WORD
  %[1]s profile AGENT [FILE] [--replace]  every grant in ~/.config/%[1]s/profiles/AGENT, or FILE;
                                          --replace also revokes the rest but the agent's folder and rooms,
                                          and the grant of Claude Code's login
  %[1]s creds [AGENT]                     what an agent may use, and whether each grant is in order
  %[1]s keys                              each agent's own signing key, to register on a forge
  %[1]s doctor                            check the machine, the installation and every agent
  %[1]s remove AGENT
  %[1]s export AGENT FILE [--max-file SIZE]
                                          stop an agent and write it and its project into one file, to
                                          move it to another machine; it is then marked as moved, and
                                          not started here. --undo instead of FILE keeps it here after all
  %[1]s import FILE [--folder PATH] [--owner @you:server] [--model NAME] [--model-token NAME]
                                          make the agent of such a file on this machine, asking first

  Any command that changes something says what it would do, and does nothing, if you add --dry-run to
  it, before any --

grants (KIND VALUE):
  bind PATH[:ro]            a folder, at the same place in the box
  room !ID:SERVER           a Matrix room
  shared-room !ID:SERVER    a Matrix room that the agent shares with your other agents here that
                            hold the same grant: each takes what you address to it there, and
                            they write to each other only after that, within a budget
  allow ACTION:PATTERN      a standing permission, such as 'shell:make *'
  ssh-key NAME              a key in your ssh agent, named by ~/.ssh/id_ed25519-NAME.pub
                            (or id_rsa-NAME, id_NAME, NAME); the private half never enters the box
  token NAME                ~/.config/%[1]s/tokens/NAME, read-only in the box
  env VAR=token:NAME        VAR set to that token in the agent's shells, and for a program of yours
                            that the agent runs in place of OpenCode
  aws PROFILE               that profile from ~/.aws, and AWS_PROFILE
  gcp NAME                  the service-account key ~/.config/%[1]s/gcp/NAME.json
  gh true | glab true       the GitHub or GitLab command line's settings;
                            of glab's, a copy made at each start
  memory SIZE | cpus N      a limit on the box's memory (8G, 512M, 50%%) or processors (2, 1.5);
                            a new value replaces the old
  sign yes | sign always    a key of its own for signing commits, made at its next start;
                            git signs when asked (git commit -S), or every commit
  hide PATH                 a file or folder inside a granted folder, covered in the box
                            so that the agent cannot open it
  gpu true                  the host's NVIDIA card, at once
  wayland true              your Wayland display and clipboard, from a start in your session
  perf true                 the system call perf needs, from the next start
  claude-login true         lets an agent that runs Claude Code keep the login you make in its box;
                            revoking it deletes the login
`, c)
}

// call sends one request to the root service.
func call(e *Env, r rootd.Request) (rootd.Response, error) {
	r.Version, r.Look = version.Version, e.look
	resp, err := rootd.Call(e.Socket, r)
	if err != nil {
		return resp, unreachable(e, err)
	}
	if !resp.OK {
		return resp, errors.New(resp.Error)
	}
	for _, w := range resp.Warnings {
		fmt.Fprintf(e.Err, "warning: %s\n", w)
	}
	for _, w := range resp.Would {
		e.would(w)
	}
	return resp, nil
}

func unreachable(e *Env, err error) error {
	var op *net.OpError
	if errors.As(err, &op) && errors.Is(err, os.ErrPermission) {
		return fail(fmt.Sprintf("you may not use the root service at %s", e.Socket),
			fmt.Sprintf("join the group: sudo usermod -aG %s $USER, then log in again", name.Group()))
	}
	return fail(fmt.Sprintf("the root service is not reachable at %s (%v)", e.Socket, err),
		fmt.Sprintf("run sudo %s setup, or check it with systemctl status %s.socket", name.Command(), name.RootService()))
}

func need(args []string, n int, what string) error {
	if len(args) < n {
		return fail("missing "+what, "see "+name.Command()+" help")
	}
	return nil
}

func simple(op string, args []string, e *Env) error {
	if err := need(args, 1, "the agent's name"); err != nil {
		return err
	}
	signedOut, moved, own := false, false, false
	if op == "remove" {
		// An agent that runs a program of its own has no device in Matrix
		// to sign out.
		var running bool
		var err error
		if own, running, err = runsAlone(e, args[0]); err != nil {
			return err
		}
		if own && running {
			return fail(args[0]+" is running", "stop it first: "+name.Command()+" stop "+args[0])
		}
		if !own {
			if signedOut, moved, err = removeDevice(e, args[0]); err != nil {
				return err
			}
		}
		sshFilter(e, args[0], "disable", "--now")
	}
	req := rootd.Request{Op: op, Agent: args[0]}
	if op == "start" {
		req.Display = creds.WaylandSocket()
	}
	resp, err := call(e, req)
	if err != nil {
		if op == "start" && strings.Contains(err.Error(), "already running") {
			// Its filter may still need starting, as after the owner logs in.
			sshFilter(e, args[0], "start")
		}
		return err
	}
	switch op {
	case "start", "enable", "disable":
		sshFilter(e, args[0], op)
	case "stop":
		sshFilter(e, args[0], "stop")
	}
	if e.looking() {
		if op == "stop" && !resp.Changed {
			fmt.Fprintf(e.Out, "%s is not running.\n", args[0])
		}
		// What the command goes on to, it finds the agent stopped.
		e.look.Stopped = e.look.Stopped || op == "stop"
		return nil
	}
	switch {
	case op == "start" && resp.Changed:
		fmt.Fprintf(e.Out, "%s started.\n", args[0])
	case op == "stop" && !resp.Changed:
		fmt.Fprintf(e.Out, "%s was not running.\n", args[0])
	case op == "stop":
		fmt.Fprintf(e.Out, "%s stopped.\n", args[0])
	case op == "enable":
		fmt.Fprintf(e.Out, "%s will start at boot.\n", args[0])
	case op == "disable":
		fmt.Fprintf(e.Out, "%s will no longer start at boot.\n", args[0])
	case op == "remove" && own:
		fmt.Fprintf(e.Out, "%s is removed, with everything %s kept for it. Its working folder is as it was.\n", args[0], name.Command())
	case op == "remove":
		device := "Its device could not be signed out of Matrix; sign it out in Element, under Settings, Sessions."
		if signedOut {
			device = "Its device is signed out of Matrix."
		}
		fmt.Fprintf(e.Out, "%s is removed. %s Its account remains on the homeserver; to make the agent again with it, keep its password and recovery key.\n", args[0], device)
		if moved {
			fmt.Fprintf(e.Out, "It had moved to another machine, where it goes on. Its folder here is kept, as any agent's is: remove it yourself once you no longer want it.\n")
		}
	}
	return nil
}

func status(e *Env) error {
	resp, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return err
	}
	if len(resp.Agents) == 0 {
		fmt.Fprintf(e.Out, "No agents yet. Make one with %s new.\n", name.Command())
		return nil
	}
	for _, a := range resp.Agents {
		state := "stopped"
		if a.Running {
			state = "running"
		}
		if !inMatrix(a) {
			// It has no key holder, bridge or model to show: what it runs
			// stands in their place.
			parts := a.Program
			if a.Running && !e.Root() {
				if why := sshProblem(e, a.Name); why != "" {
					parts += ", " + why
				}
			}
			if old := olderParts(a); a.Running && old != "" {
				parts += ", runs " + old + ": restart it"
			}
			if a.Enabled {
				parts += ", starts at boot"
			}
			fmt.Fprintf(e.Out, "%-20s %-9s %s (%s)\n", a.Name, state, a.Folder, parts)
			continue
		}
		parts := fmt.Sprintf("key holder %s, bridge %s", orDash(a.KeyHolder), orDash(a.Bridge))
		if note := movingText(a); note != "" {
			state, parts = movingState(a), note
		}
		if a.Running && a.KeyHolder != "" && (a.KeyHolder != "active" || a.Bridge != "active") {
			state = "not ready"
		}
		boot := ""
		if a.Enabled && a.Moved == nil {
			boot = ", starts at boot"
		}
		if a.Running && !e.Root() {
			if why := sshProblem(e, a.Name); why != "" {
				parts += ", " + why
			}
		}
		if a.Stopped > 0 {
			parts += fmt.Sprintf(", %d room changed: see %s accept %s", a.Stopped, name.Command(), a.Name)
		}
		if a.IdentityChanged {
			parts += fmt.Sprintf(", your identity has changed: run %s verify %s", name.Command(), a.Name)
		}
		parts += selfCheckText(a)
		parts += judgeText(a)
		if a.Running {
			if old := olderParts(a); old != "" {
				parts += ", runs " + old + ": restart it"
			}
		}
		model := a.Model
		if a.Program != "" {
			model = a.Program
		}
		if a.Pin != "" {
			model += " pinned to " + a.Pin
		}
		fmt.Fprintf(e.Out, "%-20s %-9s %s (%s, %s%s)\n", a.Name, state, a.Folder, model, parts, boot)
	}
	return nil
}

// selfCheckText says what the key holder's self-check found, if anything
// is wrong, for the status line.
func selfCheckText(a rootd.AgentStatus) string {
	c := a.SelfCheck
	if c == nil {
		return ""
	}
	var t string
	switch {
	case c.Late:
		t = fmt.Sprintf(", self-check has not run since %s: see %s logs %s",
			time.UnixMilli(c.CheckedAtMS).Format("2 Jan 15:04"), name.Command(), a.Name)
	case len(c.Stuck) > 0:
		longest := int64(0)
		for _, f := range c.Stuck {
			longest = max(longest, f.WaitedSecs)
		}
		t = fmt.Sprintf(", %d message(s) not yet delivered after %d min: see %s logs %s", len(c.Stuck), longest/60, name.Command(), a.Name)
	case c.Error != "":
		t = ", self-check failed: " + c.Error
	}
	if c.MissingTotal > 0 {
		t += fmt.Sprintf(", self-check has found %d missing message(s) in all, each passed on", c.MissingTotal)
	}
	return t
}

// sshProblem says why an agent with ssh keys or signing granted cannot use
// them, or returns "".
func sshProblem(e *Env, agent string) string {
	resp, err := rootd.Call(e.Socket, rootd.Request{Op: "grants", Agent: agent})
	if err != nil {
		return ""
	}
	has := func(kind string) bool {
		return slices.ContainsFunc(resp.Grants, func(g string) bool { return strings.HasPrefix(g, kind+"=") })
	}
	// The filter holds the agent's own signing key too, and needs no ssh
	// agent of the owner's for it.
	keys := has("ssh-key")
	if !keys && !has("sign") {
		return ""
	}
	run := e.UserCtl
	if run == nil {
		run = systemctlUser
	}
	if out, _ := run("is-active", units.SSHUnit(agent)); strings.TrimSpace(string(out)) != "active" {
		return "its ssh filter is not running: systemctl --user start " + units.SSHUnit(agent)
	}
	if _, err := sshfilter.OwnerAgent(); err != nil && keys {
		return "no ssh keys: " + err.Error()
	}
	return ""
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func grant(op string, args []string, e *Env) error {
	if err := need(args, 3, "AGENT KIND VALUE"); err != nil {
		return err
	}
	if args[1] == "bundle" {
		return grantBundle(op, args[0], args[2], e)
	}
	value := args[2]
	if args[1] == "bind" {
		path, mode, _ := strings.Cut(value, ":")
		if abs, err := filepath.Abs(path); err == nil {
			value = abs
			if mode != "" {
				value += ":" + mode
			}
		}
	}
	resp, err := call(e, rootd.Request{Op: op, Agent: args[0], Kind: args[1], Value: value})
	if err != nil {
		return err
	}
	if !resp.Changed && grantrec.Secret(args[1], value) {
		fmt.Fprintf(e.Out, "%s does not have that grant; nothing changed.\n", args[0])
		return nil
	}
	switch {
	case !resp.Changed && op == "grant":
		fmt.Fprintf(e.Out, "%s already has %s=%s; nothing changed.\n", args[0], args[1], value)
	case !resp.Changed:
		fmt.Fprintf(e.Out, "%s does not have %s=%s; nothing changed.\n", args[0], args[1], value)
	case e.looking():
	case resp.Live:
		fmt.Fprintf(e.Out, "Done; it applies now.\n")
	default:
		fmt.Fprintf(e.Out, "Done; it applies from the agent's next start.\n")
	}
	for _, n := range resp.Notes {
		fmt.Fprintf(e.Out, "%s.\n", n)
	}
	return nil
}

func grants(args []string, e *Env) error {
	if err := need(args, 1, "the agent's name"); err != nil {
		return err
	}
	resp, err := call(e, rootd.Request{Op: "grants", Agent: args[0]})
	if err != nil {
		return err
	}
	for _, g := range resp.Grants {
		fmt.Fprintln(e.Out, g)
	}
	return nil
}

func logs(args []string, e *Env) error {
	if err := need(args, 1, "the agent's name"); err != nil {
		return err
	}
	a := args[0]
	cmd := exec.Command("journalctl", "--no-pager", "-n", "200", "-o", "short-iso",
		"-u", name.KeyHolder()+"@"+a+".service", "-u", name.Bridge()+"@"+a+".service", "-u", name.BoxUnit(a), "-u", units.JudgeUnit(a))
	cmd.Stdout, cmd.Stderr = e.Out, e.Err
	if err := cmd.Run(); err != nil {
		return fail("reading the logs failed: "+err.Error(), "join the group systemd-journal to read system logs, or run it with sudo")
	}
	return nil
}

func loadConfig(e *Env) (*config.Config, error) {
	c, err := config.Load(e.Config)
	if err != nil {
		return nil, fail(err.Error(), "run sudo "+name.Command()+" setup")
	}
	return c, nil
}

// keyholder runs a key holder command through the root service. Lines from
// it go to onLine, which may answer with a line to send back.
func keyholder(e *Env, agent string, args []string, input string, onLine func(map[string]any) string) (int, error) {
	conn, err := net.Dial("unix", e.Socket)
	if err != nil {
		return 0, unreachable(e, err)
	}
	defer conn.Close()
	req, _ := json.Marshal(rootd.Request{Op: "keyholder", Agent: agent, Args: args, Version: version.Version, Look: e.look})
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return 0, err
	}
	if input != "" {
		if _, err := conn.Write([]byte(input + "\n")); err != nil {
			return 0, err
		}
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch m["type"] {
		case "exit":
			code, _ := m["code"].(float64)
			if msg, ok := m["error"].(string); ok {
				return int(code), errors.New(msg)
			}
			return int(code), nil
		case "log":
			if text, ok := m["text"].(string); ok {
				m["log"] = text
			}
		}
		if reply := onLine(m); reply != "" {
			conn.Write([]byte(reply + "\n"))
		}
	}
	return -1, errors.New("the root service closed the connection")
}

func ask(e *Env, prompt string) string {
	if e.looking() {
		return "" // a look asks nothing
	}
	fmt.Fprint(e.Out, prompt)
	line, _ := e.In.ReadString('\n')
	return strings.TrimSpace(line)
}

// waitFor polls until done returns true or the time runs out.
func waitFor(d time.Duration, every time.Duration, done func() (bool, error)) error {
	deadline := time.Now().Add(d)
	for {
		ok, err := done()
		if err != nil || ok {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("timed out")
		}
		time.Sleep(every)
	}
}

// DefaultEnv is the environment of a real run.
func DefaultEnv() *Env {
	return &Env{In: bufio.NewReader(os.Stdin), Out: os.Stdout, Err: os.Stderr,
		Socket: units.RootSocket(), Config: name.ConfigFile(), Root: func() bool { return os.Getuid() == 0 }}
}

// acceptChanges shows each room the agent has stopped acting on, and how it
// changed, and accepts the change if the owner agrees.
func acceptChanges(args []string, e *Env) error {
	// The names in a change come from the homeserver.
	plain := func(s string) string {
		q := strconv.QuoteToGraphic(s)
		return strings.ReplaceAll(q[1:len(q)-1], `\"`, `"`)
	}
	if err := need(args, 1, "the agent's name"); err != nil {
		return err
	}
	agent := args[0]
	resp, err := call(e, rootd.Request{Op: "changes", Agent: agent})
	if err != nil {
		return err
	}
	if len(resp.Changes) == 0 {
		fmt.Fprintf(e.Out, "No room of %s has changed.\n", agent)
		return nil
	}
	for _, c := range resp.Changes {
		fmt.Fprintf(e.Out, "The room %s has changed: %s.\n", plain(c.Room), plain(c.Changes))
		fmt.Fprintf(e.Out, "%s holds your messages there and sends nothing there until you accept this.\n", agent)
		if e.looking() {
			e.would("ask you whether to accept it; the next line is what follows if you do")
			if _, err := call(e, rootd.Request{Op: "accept", Agent: agent, Value: c.Digest}); err != nil {
				return err
			}
			continue
		}
		if !strings.HasPrefix(strings.ToLower(ask(e, "Accept it? [y/N] ")), "y") {
			fmt.Fprintln(e.Out, "Not accepted. To leave the room instead, revoke it: "+name.Command()+" revoke "+agent+" room "+plain(c.Room))
			continue
		}
		if _, err := call(e, rootd.Request{Op: "accept", Agent: agent, Value: c.Digest}); err != nil {
			return err
		}
		fmt.Fprintln(e.Out, "Accepted; held messages are passed on.")
	}
	return nil
}

// modelCmd shows an agent's model, or changes it from its next start: each
// agent has its own, since a gateway's model names decide which project pays.
func modelCmd(args []string, e *Env) error {
	if len(args) == 0 || len(args) > 2 {
		return fail("give the agent's name, and a model to change it", "run "+name.Command()+" model AGENT [NAME]")
	}
	r := rootd.Request{Op: "model", Agent: args[0]}
	if len(args) == 2 {
		r.Value = args[1]
	}
	resp, err := call(e, r)
	if err != nil {
		return err
	}
	switch {
	case !resp.Changed:
		fmt.Fprintf(e.Out, "%s uses %s.\n", args[0], resp.Model)
	case e.looking():
	default:
		fmt.Fprintf(e.Out, "%s will use %s from its next start: %s restart %s.\n",
			args[0], resp.Model, name.Command(), args[0])
	}
	return nil
}

// pinCmd shows an agent's pin, keeps its model to particular hosts behind
// a router from its next start, or ends the pin.
func pinCmd(args []string, e *Env) error {
	if len(args) == 0 || len(args) == 2 && args[1] != "off" || len(args) > 4 {
		return fail("give the agent's name, then off, or the service, the hosts and perhaps a precision",
			"run "+name.Command()+" pin AGENT [off | openrouter|vercel HOST[,HOST...] [PRECISION]]")
	}
	r := rootd.Request{Op: "pin", Agent: args[0]}
	switch len(args) {
	case 2:
		r.Kind = "off"
	case 3, 4:
		r.Kind, r.Value = args[1], args[2]
		if len(args) == 4 {
			r.Precision = args[3]
		}
	}
	resp, err := call(e, r)
	if err != nil {
		return err
	}
	agent, restart := args[0], name.Command()+" restart "+args[0]
	switch {
	case resp.Changed && e.looking():
	case resp.Changed && resp.Pin == nil:
		fmt.Fprintf(e.Out, "%s's model will no longer be pinned from its next start: %s.\n", agent, restart)
	case resp.Changed:
		fmt.Fprintf(e.Out, "%s's model will be pinned to %s from its next start: %s.\n", agent, resp.Pin, restart)
	case resp.Pin == nil:
		fmt.Fprintf(e.Out, "%s's model is not pinned.\n", agent)
	default:
		fmt.Fprintf(e.Out, "%s's model is pinned to %s.\n", agent, resp.Pin)
	}
	if resp.Changed && resp.Pin != nil && resp.Pin.Service == rootd.Vercel {
		fmt.Fprintln(e.Err, "warning: pinning through Vercel is alpha: it has been tested only by the shape of the request, never against Vercel itself.")
	}
	return nil
}

// olderParts names the parts of a running agent whose version is not this
// command's, as after an upgrade before the agent was restarted, or "". An
// agent that runs a program of its own has a supervisor to name, and no
// key holder or bridge.
func olderParts(a rootd.AgentStatus) string {
	var old []string
	for _, part := range []string{"key holder", "bridge", "supervisor"} {
		if v, ok := a.Versions[part]; ok && v != version.Version {
			old = append(old, part+" "+v)
		}
	}
	return strings.Join(old, " and ")
}

// removeDevice signs a stopped agent's device out of Matrix before the
// agent is removed, so that no dead device is left on its account, and
// reports whether it did, and whether the agent had moved to another
// machine. If the homeserver cannot be reached, the removal goes on, and
// says what to do.
func removeDevice(e *Env, agent string) (signedOut, moved bool, err error) {
	st, err := call(e, rootd.Request{Op: "status"})
	if err != nil {
		return false, false, err
	}
	for _, a := range st.Agents {
		if a.Name == agent && a.Running {
			return false, false, fail(agent+" is running", "stop it first: "+name.Command()+" stop "+agent)
		}
		moved = moved || a.Name == agent && a.Moved != nil
	}
	if e.looking() {
		if !slices.ContainsFunc(st.Agents, func(a rootd.AgentStatus) bool { return a.Name == agent }) {
			return false, false, nil // and so there is none to remove
		}
		who, err := whoami(e, agent)
		if err == nil && who.LoggedIn {
			e.would(fmt.Sprintf("sign the device of %s out of Matrix", agent))
		}
		return false, moved, err
	}
	var logged []string
	out := false
	code, err := keyholder(e, agent, []string{"logout"}, "", func(m map[string]any) string {
		if l, ok := m["log"].(string); ok {
			logged = append(logged, l)
		} else if _, ok := m["logged_out"]; ok {
			out = true
		}
		return ""
	})
	if err != nil || code != 0 || !out {
		if len(logged) > 0 {
			fmt.Fprintf(e.Err, "warning: signing the agent's device out: %s\n", strings.Join(logged, "; "))
		}
		return false, moved, nil
	}
	return true, moved, nil
}

// movingState is the one word that status gives an agent that has moved to
// another machine, or has not finished arriving from one.
func movingState(a rootd.AgentStatus) string {
	if a.Moved != nil {
		return "moved"
	}
	return "importing"
}

// movingText says, for the status line, that an agent has moved away or
// has not finished arriving, and what to do; it is "" for any other agent.
func movingText(a rootd.AgentStatus) string {
	c := name.Command()
	switch {
	case a.Moved != nil:
		return fmt.Sprintf("exported on %s to %s; once it answers on the other machine: %s remove %s",
			a.Moved.At.Local().Format("2 Jan 2006 at 15:04"), strconv.QuoteToGraphic(a.Moved.File), c, a.Name)
	case a.Importing != "":
		return fmt.Sprintf("its import was not finished: run the same %s import again, or %s remove %s", c, c, a.Name)
	}
	return ""
}
