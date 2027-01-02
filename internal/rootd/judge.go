package rootd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"smith/internal/config"
	"smith/internal/judge"
	"smith/internal/name"
	"smith/internal/units"
)

// An agent may have a judge: a program beside its bridge that records what
// it would have decided about each of the agent's permission requests, and
// decides none. It runs only for an agent whose owner has set it to record,
// under an account of its own, and only while the agent runs. An agent
// without one has nothing of it: no account, no folder, no service.
//
// The judge is started as a temporary service, because its limits are made
// for each start: it may reach the addresses of the configured endpoint
// and no other place on any network, and the endpoint is the owner's to
// change.

// JudgeRecord is the one setting of an agent's judge beside none: it
// records. There is no setting that lets it decide.
const JudgeRecord = "record"

// JudgeStatus is what the op "judge" says of an agent's judge.
type JudgeStatus struct {
	Mode    string `json:"mode"`              // JudgeRecord, or "" for none
	Running string `json:"running,omitempty"` // its service's state, such as active
	// AgentRunning says whether the agent itself runs, without which its
	// judge does not.
	AgentRunning bool `json:"agent_running,omitempty"`
	// Comparison sets the judge's verdicts beside the owner's answers, and
	// Spent is the month's tokens, of Budget.
	Comparison judge.Comparison `json:"comparison"`
	Spent      judge.Spent      `json:"spent"`
	Budget     int              `json:"budget"`
	// Model is the model it asks, and Endpoint where.
	Model    string `json:"model,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

// judged reports whether an agent's judge is to run: it is set to record,
// and the configuration names a model for it.
func (s *Server) judged(a Agent) bool {
	return a.Judge == JudgeRecord && a.inMatrix() && s.Config != nil && s.Config.Judge.Model != ""
}

// judgeDir is the judge's own folder in an agent's record, and judgeRunDir
// the folder of its socket.
func (s *Server) judgeDir(agent string) string { return filepath.Join(s.agentDir(agent), "judge") }

func (s *Server) judgeRunDir(agent string) string { return filepath.Join(s.RunDir, "judge", agent) }

func (s *Server) judgeSocket(agent string) string {
	return filepath.Join(s.judgeRunDir(agent), units.JudgeSocketName)
}

func (s *Server) judgeEnvFile(agent string) string {
	return filepath.Join(s.agentDir(agent), "judge.env")
}

// setUpJudge makes what an agent's judge needs: its account, its folder,
// the folder of its socket, which only it and the agent's bridge can enter,
// its own copy of its key, and its settings. It returns the settings that
// the agent's bridge is given for it. For an agent without a judge it
// removes the key and the settings, and returns none; the record of an
// earlier judge is kept, for the owner to read.
func (s *Server) setUpJudge(ctx context.Context, a Agent, bridgeUID, bridgeGID int) ([]string, error) {
	dir := s.agentDir(a.Name)
	key := filepath.Join(dir, "judge-token")
	if !s.judged(a) {
		os.Remove(key)
		os.Remove(s.judgeEnvFile(a.Name))
		return nil, nil
	}
	user := units.JudgeUser(a.Name)
	if err := s.Accounts.Create(ctx, user); err != nil {
		return nil, err
	}
	uid, gid, err := s.Accounts.Lookup(user)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.judgeDir(a.Name), 0o700); err != nil {
		return nil, err
	}
	if err := ownedBy(s.judgeDir(a.Name), uid, gid, 0o700); err != nil {
		return nil, err
	}
	// The socket takes the folder's group, which is the bridge's.
	if err := os.MkdirAll(filepath.Dir(s.judgeRunDir(a.Name)), 0o711); err != nil {
		return nil, err
	}
	if err := os.Chmod(filepath.Dir(s.judgeRunDir(a.Name)), 0o711); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.judgeRunDir(a.Name), 0o750); err != nil {
		return nil, err
	}
	if err := ownedBy(s.judgeRunDir(a.Name), uid, bridgeGID, os.ModeSetgid|0o750); err != nil {
		return nil, err
	}
	cfg := s.Config.Judge
	env := []string{
		"JUDGE_AGENT=" + a.Name,
		"JUDGE_STATE_DIR=" + s.judgeDir(a.Name),
		"JUDGE_SOCKET=" + s.judgeSocket(a.Name),
		"JUDGE_BRIDGE_UID=" + strconv.Itoa(bridgeUID),
		"JUDGE_ENDPOINT=" + s.Config.JudgeEndpoint(),
		"JUDGE_API=" + cfg.API,
		"JUDGE_MODEL=" + cfg.Model,
		"JUDGE_BUDGET=" + strconv.Itoa(cfg.BudgetTokens),
		"JUDGE_DEADLINE=" + strconv.Itoa(cfg.DeadlineSeconds),
	}
	// The judge's key is its own: a copy for the judge's account alone, in
	// the agent's record, where the judge cannot put another in its place.
	// It is replaced whole, since a judge may be running that reads it.
	if cfg.TokenFile == "" {
		os.Remove(key)
	} else {
		token, err := os.ReadFile(cfg.TokenFile)
		if err != nil {
			os.Remove(key)
			return nil, fmt.Errorf("reading the judge's key: %w", err)
		}
		if err := replaceFile(key, token, 0, gid, 0o440); err != nil {
			return nil, err
		}
		env = append(env, "JUDGE_KEY_FILE="+key)
	}
	if err := os.WriteFile(s.judgeEnvFile(a.Name), []byte(strings.Join(env, "\n")+"\n"), 0o644); err != nil {
		return nil, err
	}
	return []string{"BRIDGE_JUDGE_SOCKET=" + s.judgeSocket(a.Name)}, nil
}

var hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// maxAddresses is the most addresses taken for an endpoint.
const maxAddresses = 16

// judgeAddresses are the addresses of the endpoint's host, which are the
// only places the judge may reach. An address is taken as it is written.
// A name is looked up by the judge's own program, run as the judge's own
// account: the root service itself makes no connection to any network.
func (s *Server) judgeAddresses(ctx context.Context, agent string) ([]string, error) {
	u, err := url.Parse(s.Config.JudgeEndpoint())
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("the judge's endpoint %q is not an address", config.Shown(s.Config.JudgeEndpoint()))
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return []string{ip.String()}, nil
	}
	if host == "localhost" {
		return []string{"127.0.0.1", "::1"}, nil
	}
	if !hostName.MatchString(host) {
		return nil, fmt.Errorf("the judge's endpoint names the host %q, which is not a host's name", host)
	}
	user := units.JudgeUser(agent)
	out, err := s.Units.Run(ctx, "systemd-run", "--pipe", "--wait", "--quiet", "--collect", "--uid="+user, "--gid="+user,
		"--property=NoNewPrivileges=yes", "--property=ProtectSystem=strict", "--property=ProtectHome=yes", "--property=PrivateTmp=yes",
		"--", filepath.Join(s.LibDir, name.Judge()), "addresses", host)
	var found []string
	for _, line := range strings.Split(string(out), "\n") {
		if ip := net.ParseIP(strings.TrimSpace(line)); ip != nil && len(found) < maxAddresses {
			found = append(found, ip.String())
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("the address of the judge's endpoint, %s, could not be looked up (%v)", host, err)
	}
	return found, nil
}

// judgeArgv is the systemd-run command that starts an agent's judge as a
// temporary service: as its own account, able to write only its own folder
// and the folder of its socket, and to reach only the endpoint's addresses.
func (s *Server) judgeArgv(agent, session string, addresses []string) []string {
	user := units.JudgeUser(agent)
	props := []string{
		"EnvironmentFile=" + s.judgeEnvFile(agent),
		"Restart=on-failure", "RestartSec=5",
		// 78: its settings are wrong; restarting will not help.
		"RestartPreventExitStatus=78",
		"ReadWritePaths=" + s.judgeDir(agent) + " " + s.judgeRunDir(agent),
		"CapabilityBoundingSet=",
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6",
		// Every address is refused but the endpoint's, by the kernel, for
		// everything that runs in the service.
		"IPAddressDeny=any",
	}
	if len(addresses) > 0 {
		props = append(props, "IPAddressAllow="+strings.Join(addresses, " "))
	}
	props = append(props, units.Hardening...)
	argv := []string{"systemd-run", "--unit=" + units.JudgeUnit(agent), "--description=" + fmt.Sprintf("%s judge for %s: what it would have decided", name.Name, agent),
		"--collect", "--quiet", "--uid=" + user, "--gid=" + user,
		"--setenv=JUDGE_SESSION=" + session, "--setenv=JUDGE_ADDRESSES=" + strings.Join(addresses, ",")}
	for _, p := range props {
		argv = append(argv, "--property="+p)
	}
	return append(argv, "--", filepath.Join(s.LibDir, name.Judge()))
}

// startJudge starts an agent's judge, if it has one, for this run of the
// agent. A judge that cannot be started is a warning and no more: the agent
// starts without it, and its requests come to the owner as ever.
func (s *Server) startJudge(ctx context.Context, d *deeds, a Agent) []string {
	// One left from an earlier run is stopped first, whether or not this run
	// has a judge: its box may have stopped by itself, and it would go on
	// under settings that no longer hold, or keep the new one from starting.
	s.stopJudge(ctx, d, a)
	if a.Judge == JudgeRecord && !s.judged(a) {
		return []string{fmt.Sprintf("%s is set to have its requests judged, but the configuration names no model for the judge, so nothing is recorded; add a [judge] section to %s and run %s setup --keep",
			a.Name, name.ConfigFile(), name.Command())}
	}
	if !s.judged(a) || s.Units == nil || s.Accounts == nil {
		return nil
	}
	if d.looking() {
		if key := s.Config.Judge.TokenFile; key != "" {
			if _, err := os.ReadFile(key); err != nil {
				return []string{judgeNotStarted(a.Name, fmt.Errorf("reading the judge's key: %w", err))}
			}
		}
		d.would = append(d.would, fmt.Sprintf("start the judge of %s, which records what it would have decided", a.Name))
		return nil
	}
	if why, bad := s.judgeTrouble.Load(a.Name); bad {
		return []string{judgeNotStarted(a.Name, why)}
	}
	addresses, err := s.judgeAddresses(ctx, a.Name)
	if err != nil {
		return []string{fmt.Sprintf("the judge of %s is not started: %v; nothing is recorded until %s is restarted", a.Name, err, a.Name)}
	}
	session := make([]byte, 8)
	rand.Read(session)
	if out, err := s.Units.Run(ctx, s.judgeArgv(a.Name, hex.EncodeToString(session), addresses)...); err != nil {
		return []string{fmt.Sprintf("the judge of %s did not start: %v: %s; nothing is recorded until %s is restarted",
			a.Name, err, strings.TrimSpace(string(out)), a.Name)}
	}
	log.Printf("%s: its judge records what it would have decided, and may reach %s", a.Name, strings.Join(addresses, ", "))
	return nil
}

// judgeNotStarted says that what a judge needs could not be set up.
func judgeNotStarted(agent string, why any) string {
	return fmt.Sprintf("the judge of %s is not started: %v; nothing is recorded until that is mended and %s is restarted", agent, why, agent)
}

// stopJudge stops an agent's judge, if one may be running. Its folder says
// so: that is made with an agent's first judge and goes with the agent, while
// the setting may have been changed, and the judge's settings been removed,
// since this judge was started.
func (s *Server) stopJudge(ctx context.Context, d *deeds, a Agent) {
	if s.Units == nil {
		return
	}
	if _, err := os.Lstat(s.judgeDir(a.Name)); a.Judge == "" && err != nil {
		return
	}
	if d.looking() {
		out, _ := s.Units.Run(ctx, "systemctl", "is-active", units.JudgeUnit(a.Name))
		if strings.TrimSpace(string(out)) == "active" && !d.stopped() {
			d.would = append(d.would, fmt.Sprintf("stop the judge of %s", a.Name))
		}
		return
	}
	s.Units.Run(ctx, "systemctl", "stop", units.JudgeUnit(a.Name))
}

// maxJudgeRecord is the most read of a judge's record: it is kept to half
// of this.
const maxJudgeRecord = 2 * judge.RecordBytes

// judgeOp answers the op "judge": with no value it says how an agent's
// judge is set and what it has recorded, and with one it sets it, from the
// agent's next start.
func (s *Server) judgeOp(ctx context.Context, d *deeds, a *Agent, value string) Response {
	fail := func(f string, args ...any) Response { return Response{Error: fmt.Sprintf(f, args...)} }
	switch value {
	case "":
	case "off", JudgeRecord:
		if !a.inMatrix() {
			return fail("%s", noMatrix(a, "no request of its comes through here to be judged"))
		}
		if value == JudgeRecord && (s.Config == nil || s.Config.Judge.Model == "") {
			return fail("the configuration names no model for the judge; add a [judge] section with a model to %s, run %s setup --keep, and then this again",
				name.ConfigFile(), name.Command())
		}
		if value == "off" {
			value = ""
		}
		if a.Judge == value {
			break
		}
		a.Judge = value
		words := fmt.Sprintf("have a judge record what it would have decided about each request of %s, from its next start", a.Name)
		if value == "" {
			words = fmt.Sprintf("have no judge record the requests of %s, from its next start", a.Name)
		}
		if err := d.do(words, func() error { return s.writeAgent(*a) }); err != nil {
			return fail("%v", err)
		}
		return Response{OK: true, Changed: true, Judge: &JudgeStatus{Mode: a.Judge}}
	default:
		return fail("a judge is set to %s or to off: there is no setting that lets it decide", JudgeRecord)
	}
	st := &JudgeStatus{Mode: a.Judge, Budget: judge.DefaultBudget}
	if s.Config != nil {
		st.Model, st.Endpoint = s.Config.Judge.Model, config.Shown(s.Config.JudgeEndpoint())
		if s.Config.Judge.BudgetTokens > 0 {
			st.Budget = s.Config.Judge.BudgetTokens
		}
	}
	if s.Units != nil && a.Judge != "" {
		out, _ := s.Units.Run(ctx, "systemctl", "is-active", units.JudgeUnit(a.Name))
		st.Running = strings.TrimSpace(string(out))
	}
	st.AgentRunning, _ = s.Engine.Running(ctx, name.Machine(a.Name))
	// The record and the state are the judge's own writing, and are read
	// as such: no link is followed, and nothing in them is believed that
	// is not one of the few words and numbers they may hold.
	record, err := readLimited(filepath.Join(s.judgeDir(a.Name), judge.RecordFile), maxJudgeRecord)
	if err != nil {
		return fail("reading the judge's record: %v", err)
	}
	st.Comparison = judge.Compare(judge.ParseRecord(record))
	if state, err := readLimited(filepath.Join(s.judgeDir(a.Name), judge.StateFile), 64<<10); err == nil {
		st.Spent = judge.ReadSpent(state)
	}
	return Response{OK: true, Judge: st}
}
