// Package units writes the systemd units that run the program's parts,
// with every name taken from internal/name: the root service and its socket, and for each agent its key
// holder, the key holder's socket, its bridge, and the unit that starts the
// agent at boot. Boxes are temporary services the root service starts.
package units

import (
	"fmt"
	"path/filepath"
	"strings"

	"smith/internal/name"
)

// KeyHolderUser and BridgeUser are an agent's two system accounts.
func KeyHolderUser(agent string) string { return name.Name + "-k-" + agent }
func BridgeUser(agent string) string    { return name.Name + "-b-" + agent }

// JudgeUser is the account of an agent's judge, which only an agent whose
// requests are judged has.
func JudgeUser(agent string) string { return name.Name + "-j-" + agent }

// JudgeUnit is the temporary service that runs an agent's judge while the
// agent runs. The root service starts it, with limits made for that start,
// so no unit file is written for it.
func JudgeUnit(agent string) string { return name.Unit(name.Judge(), agent) }

// JudgeSocketName is the socket of an agent's judge, in a folder of its own
// that only the agent's bridge can enter.
const JudgeSocketName = "judge.sock"

// AgentDir is an agent's folder of records, readable by its key holder and
// bridge only where they need.
func AgentDir(agent string) string { return filepath.Join(name.StateDir(), "agents", agent) }

// Socket paths.
func RootSocket() string { return filepath.Join(name.RuntimeDir(), name.RootService()+".sock") }
func KeyHolderSocket(agent string) string {
	return filepath.Join(name.RuntimeDir(), "agents", agent, "keyholder.sock")
}

// SSHDir is the folder where an agent's ssh filter listens, made by the
// root service for the owner and bound read-only into the agent's box.
func SSHDir(agent string) string { return filepath.Join(name.RuntimeDir(), "ssh", agent) }

// SSHSocketName is the filter's socket in that folder.
const SSHSocketName = "agent.sock"

// SigningDir is the folder of an agent's own signing key, in its record
// and outside its box, the owner's alone.
func SigningDir(agent string) string { return filepath.Join(AgentDir(agent), "signing-key") }

// AttachDir is the folder where an agent's supervisor serves attached
// terminals, made by the root service for the owner and bound into the box.
func AttachDir(agent string) string { return filepath.Join(name.RuntimeDir(), "attach", agent) }

// ServerDir is the folder where an agent's supervisor serves OpenCode to the
// agent's bridge, and ServerSocketName its socket there.
func ServerDir(agent string) string { return filepath.Join(name.RuntimeDir(), "server", agent) }

const ServerSocketName = "opencode.sock"

// AttachSocketName is the supervisor's socket in that folder.
const AttachSocketName = "attach.sock"

// AttachSocket is where the command line connects to attach a terminal.
func AttachSocket(agent string) string { return filepath.Join(AttachDir(agent), AttachSocketName) }

// SSHUnit is an agent's ssh filter, a user service of the owner's.
func SSHUnit(agent string) string { return name.Unit(name.SSHFilter(), agent) }

// UserFiles returns the user unit files: the ssh filter, which runs as the
// owner so that it can reach the owner's own ssh agent.
func UserFiles(libDir string) map[string]string {
	return map[string]string{
		name.SSHFilter() + "@.service": fmt.Sprintf(`[Unit]
Description=%[1]s ssh filter for the agent %%i: only its granted keys

[Service]
ExecStart=%[2]s %%i
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
`, name.Name, filepath.Join(libDir, name.SSHFilter())),
	}
}

// AgentUnit is the unit that starts an agent at boot, when enabled.
func AgentUnit(agent string) string { return name.Unit(name.Name+"-agent", agent) }

// Hardening is what every service of an agent's is kept from, whatever
// else it may do.
var Hardening = []string{
	"NoNewPrivileges=yes", "ProtectSystem=strict", "ProtectHome=yes", "PrivateTmp=yes",
	"PrivateDevices=yes", "ProtectKernelTunables=yes", "ProtectKernelModules=yes",
	"ProtectControlGroups=yes", "RestrictSUIDSGID=yes", "LockPersonality=yes",
	"RestrictNamespaces=yes", "SystemCallArchitectures=native",
}

// Files returns each unit file's name and contents. libDir is where the
// programs are installed.
func Files(libDir string) map[string]string {
	n := name.Name
	st := name.StateDir() + "/agents/%i"
	run := name.RuntimeDir() + "/agents/%i"
	prog := func(p string) string { return filepath.Join(libDir, p) }
	hardening := strings.Join(Hardening, "\n")
	return map[string]string{
		name.RootService() + ".socket": fmt.Sprintf(`[Unit]
Description=%[1]s root service socket

[Socket]
ListenStream=%[2]s
SocketMode=0660
SocketGroup=%[3]s
RemoveOnStop=yes

[Install]
WantedBy=sockets.target
`, n, RootSocket(), name.Group()),

		name.RootService() + ".service": fmt.Sprintf(`[Unit]
Description=%[1]s root service: starts and stops boxes and keeps grants
Requires=%[2]s.socket
After=%[2]s.socket

[Service]
ExecStart=%[3]s
Restart=on-failure
RestartSec=5
# 78: the configuration is wrong; restarting will not help.
RestartPreventExitStatus=78
# Where SELinux enforces, as on Fedora, the domain a service gets from an
# unlabelled program. From that of a labelled one, unconfined_service_t,
# the pipes it gives systemd-run for a key holder command cannot be read by
# the message bus, which drops the request. Ignored without SELinux.
SELinuxContext=-system_u:system_r:init_t:s0
`, n, name.RootService(), prog(name.RootService())),

		name.KeyHolder() + "@.socket": fmt.Sprintf(`[Unit]
Description=%[1]s key holder socket for %%i

[Socket]
ListenStream=%[2]s/keyholder.sock
SocketUser=%[3]s
SocketGroup=%[4]s
SocketMode=0660
DirectoryMode=0755
RemoveOnStop=yes
`, n, run, KeyHolderUser("%i"), BridgeUser("%i")),

		name.KeyHolder() + "@.service": fmt.Sprintf(`[Unit]
Description=%[1]s key holder for %%i: its Matrix identity and keys
Requires=%[2]s@%%i.socket
After=%[2]s@%%i.socket network-online.target
Wants=network-online.target

[Service]
User=%[3]s
Group=%[3]s
EnvironmentFile=%[4]s/keyholder.env
LoadCredential=passphrase:%[4]s/passphrase
ExecStart=%[5]s run
Restart=on-failure
RestartSec=5
# 74 store, 75 another copy, 77 device signed out, 78 configuration.
RestartPreventExitStatus=74 75 77 78
ReadWritePaths=%[4]s/keyholder -%[4]s/files-in -%[4]s/files-out
%[6]s
`, n, name.KeyHolder(), KeyHolderUser("%i"), st, prog(name.KeyHolder()), hardening),

		name.Bridge() + "@.service": fmt.Sprintf(`[Unit]
Description=%[1]s bridge for %%i: its rooms and OpenCode
Requires=%[2]s@%%i.socket
After=%[2]s@%%i.socket network-online.target

[Service]
User=%[3]s
Group=%[3]s
EnvironmentFile=%[4]s/bridge.env
LoadCredential=opencode-password:%[5]s/opencode-password
ExecStart=%[6]s
Restart=always
RestartSec=5
ReadWritePaths=%[4]s/bridge -%[4]s/files-in -%[4]s/inbox -%[4]s/files-out
%[7]s
`, n, name.KeyHolder(), BridgeUser("%i"), st, run, prog(name.Bridge()), hardening),

		name.Name + "-agent@.service": fmt.Sprintf(`[Unit]
Description=%[1]s: start the agent %%i at boot
Requires=%[2]s.socket
After=%[2]s.socket network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=%[3]s start %%i
ExecStop=%[3]s stop %%i

[Install]
WantedBy=multi-user.target
`, n, name.RootService(), prog(name.Command())),
	}
}
