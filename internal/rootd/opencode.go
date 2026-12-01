package rootd

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"smith/internal/box"
	"smith/internal/name"
	"smith/internal/opencode"
	"smith/internal/units"
)

// Ports on 127.0.0.1 from which each agent's OpenCode server gets its own.
const firstPort, lastPort = 41000, 41999

// allocatePort finds a port no other agent has and nothing listens on.
func (s *Server) allocatePort() (int, error) {
	used := map[int]bool{}
	entries, _ := os.ReadDir(filepath.Join(s.StateDir, "agents"))
	for _, e := range entries {
		if a, err := s.readAgent(e.Name()); err == nil {
			used[a.Port] = true
		}
	}
	for p := firstPort; p <= lastPort; p++ {
		if used[p] {
			continue
		}
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			continue
		}
		l.Close()
		return p, nil
	}
	return 0, fmt.Errorf("no free port between %d and %d", firstPort, lastPort)
}

// Inside every box, under the program's own folders.
var (
	boxSecrets = name.RuntimeDir() + "/secrets"
	boxConfig  = name.RuntimeDir() + "/config"
	boxData    = name.StateDir() + "/opencode"
	// boxSSH holds the agent's ssh filter's socket.
	boxSSH = name.RuntimeDir() + "/ssh"
	// boxAttach holds the supervisor's socket for attached terminals.
	boxAttach = name.RuntimeDir() + "/attach"
)

// BridgePassword is where the root service leaves OpenCode's password for
// the agent's bridge, which loads it as a systemd credential.
func (s *Server) BridgePassword(agent string) string {
	return filepath.Join(s.RunDir, "agents", agent, "opencode-password")
}

// prepareOpenCode writes what OpenCode needs for one start and returns the
// folders to bind and the supervisor's settings:
//   - a fresh password, as a file in the box and a copy for the bridge, never
//     on a command line;
//   - the model token as a file in the box;
//   - OpenCode's settings and the standing context, read-only, with project
//     settings switched off, so the agent cannot change them; the
//     settings are checked for remote access before every start;
//   - OpenCode's own lasting state, and the programs, read-only.
func (s *Server) prepareOpenCode(a Agent, owner box.Owner, runDir string) ([]box.Bind, []string, error) {
	if s.Config == nil {
		return nil, nil, fmt.Errorf("the root service has no configuration")
	}
	pwBytes := make([]byte, 24)
	if _, err := rand.Read(pwBytes); err != nil {
		return nil, nil, err
	}
	pw := hex.EncodeToString(pwBytes)

	secrets := filepath.Join(runDir, "secrets")
	if err := os.MkdirAll(secrets, 0o750); err != nil {
		return nil, nil, err
	}
	if err := ownedBy(secrets, 0, owner.GID, 0o750); err != nil {
		return nil, nil, err
	}
	if err := writeFor(filepath.Join(secrets, "opencode-password"), pw, owner.GID); err != nil {
		return nil, nil, err
	}
	bridgePw := s.BridgePassword(a.Name)
	// The folder also holds the key holder's socket, which the bridge must
	// reach; the password itself is root's alone.
	if err := os.MkdirAll(filepath.Dir(bridgePw), 0o711); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(bridgePw, []byte(pw), 0o400); err != nil {
		return nil, nil, err
	}

	model := s.ModelOf(a)
	if model == "" {
		return nil, nil, fmt.Errorf("the agent has no model and there is no default; set one with the model command")
	}
	settings := opencode.Settings{BaseURL: s.Config.Model.Endpoint, Model: model, APIKey: "none",
		Instructions: []string{boxConfig + "/standing.md"}}
	tokenFile := s.Config.Model.TokenFile
	if a.ModelToken != "" {
		tokenFile = filepath.Join(s.TokensDir, a.ModelToken)
	}
	if tokenFile != "" {
		token, err := os.ReadFile(tokenFile)
		if err != nil {
			return nil, nil, fmt.Errorf("reading the agent's model token: %w", err)
		}
		if err := writeFor(filepath.Join(secrets, "model-token"), strings.TrimSpace(string(token)), owner.GID); err != nil {
			return nil, nil, err
		}
		settings.TokenFile = boxSecrets + "/model-token"
	}

	cfgDir := filepath.Join(runDir, "config")
	if err := os.MkdirAll(filepath.Join(cfgDir, "opencode"), 0o755); err != nil {
		return nil, nil, err
	}
	b, err := settings.JSON()
	if err != nil {
		return nil, nil, err
	}
	if err := opencode.CheckSettings(b); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode", "opencode.jsonc"), b, 0o644); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "standing.md"), []byte(s.standing(a)), 0o644); err != nil {
		return nil, nil, err
	}

	data := filepath.Join(s.StateDir, "agents", a.Name, "opencode")
	if err := os.MkdirAll(data, 0o700); err != nil {
		return nil, nil, err
	}
	if err := ownedBy(data, owner.UID, owner.GID, 0o700); err != nil {
		return nil, nil, err
	}

	binds := []box.Bind{
		{Source: secrets, Target: boxSecrets, ReadOnly: true},
		{Source: cfgDir, Target: boxConfig, ReadOnly: true},
		{Source: data, Target: boxData},
		{Source: s.Config.OpenCode.Binary, ReadOnly: true},
		{Source: s.Supervisor, ReadOnly: true},
	}
	env := []string{
		"SUPERVISOR_OPENCODE=" + s.Config.OpenCode.Binary,
		"SUPERVISOR_PORT=" + strconv.Itoa(a.Port),
		"SUPERVISOR_PASSWORD_FILE=" + boxSecrets + "/opencode-password",
		"SUPERVISOR_WORKDIR=" + a.Folder,
		"SUPERVISOR_ATTACH_SOCKET=" + boxAttach + "/" + units.AttachSocketName,
		"SUPERVISOR_SESSION=" + name.Session(a.Name),
		"XDG_CONFIG_HOME=" + boxConfig,
		"OPENCODE_CONFIG_DIR=" + boxConfig + "/opencode",
		"XDG_DATA_HOME=" + boxData + "/data",
		"XDG_STATE_HOME=" + boxData + "/state",
		"XDG_CACHE_HOME=" + boxData + "/cache",
		// bash loads the granted variables before each command.
		"BASH_ENV=" + envFile,
		"SSH_AUTH_SOCK=" + boxSSH + "/" + units.SSHSocketName,
	}
	return binds, env, nil
}

// standing is the standing context: where the agent's messages come from
// and how to answer, then the owner's standing instructions, if any.
func (s *Server) standing(a Agent) string {
	text := fmt.Sprintf(`# Where your messages come from

You are an agent called %s, run by %s. Your owner, %s, writes to you in
two ways. A message from a Matrix room begins with a line in square brackets
giving the sender, the room, the event and the time. Any other message was
typed by the owner at the terminal, in this program's own interface.

Answer each message where it came from. Answer a Matrix message with the
matrix_reply tool, giving the room it came from; text you write outside that
tool does not reach the room, although if your turn ends without a reply,
your last words are passed on. Answer a message from the terminal in your
ordinary text, which the owner reads there. When the owner asks you to report
somewhere else, for example in Matrix while they are away from the terminal,
do as they ask: matrix_reply reaches the room the owner last wrote from.

When you need permission for something, the owner is asked in the room, and
can answer there or at the terminal; you wait for the answer.
`, a.Name, name.Name, s.OwnerOf(a))
	if extra, err := os.ReadFile(filepath.Join(name.ConfigDir(), "standing.md")); err == nil {
		text += "\n# The owner's standing instructions\n\n" + string(extra)
	}
	return text
}

// writeFor writes a secret readable by root and the owner's group only.
func writeFor(path, content string, gid int) error {
	if err := os.WriteFile(path, []byte(content), 0o440); err != nil {
		return err
	}
	return ownedBy(path, 0, gid, 0o440)
}

// ownedBy sets a file's owner and mode. When not root, as in tests, the
// owner cannot change and only the mode is set.
func ownedBy(path string, uid, gid int, mode os.FileMode) error {
	if os.Getuid() == 0 {
		if err := os.Chown(path, uid, gid); err != nil {
			return err
		}
	}
	return os.Chmod(path, mode)
}
