package restrict

import (
	"errors"
	"os"
	"strings"

	"smith/internal/box"
)

// The ports on 127.0.0.1 from which each agent's OpenCode server gets its
// own.
const FirstPort, LastPort = 41000, 41999

// Wrapped are the programs a box's restriction is mounted over: the shells
// OpenCode runs the agent's commands with, and git, which OpenCode also
// runs itself.
var Wrapped = []string{"bash", "sh", "git"}

// PATH is the box's search path, where Wrapped are looked for.
var PATH = []string{"/usr/local/bin", "/usr/bin", "/bin"}

// Commands is the restriction on every command the agent runs: it hides
// OpenCode's password, its database, its settings and standing context,
// the folders of the supervisor's sockets, the terminal interface's folder
// and the model key, none of which a command needs. The ports are closed by OpenCode's
// restriction, which every command inherits.
func Commands() Policy {
	return Policy{Root: "/", Hide: []string{
		box.PasswordFile, box.ModelTokenFile, box.Config, box.Data, box.Attach, box.Server, box.Terminal,
	}}
}

// OpenCode is the restriction on OpenCode itself, and so on everything it
// starts: it hides the password file, which OpenCode is given at start,
// the folders of the supervisor's sockets, and the terminal interface's
// folder, where the interface would load whatever OpenCode's tools wrote as
// its own settings and plugins; it refuses connections to every agent's
// OpenCode server, which only the bridge may reach, and listening on any
// agent's port but port, OpenCode's own (0 for none), since a program that
// listened there would be taken for that agent's OpenCode; and it refuses
// abstract Unix sockets outside the box's restriction, such as the host's.
func OpenCode(port int) Policy {
	return Policy{
		Root:            "/",
		Hide:            []string{box.PasswordFile, box.Attach, box.Server, box.Terminal},
		FirstPort:       FirstPort,
		LastPort:        LastPort,
		ListenPort:      port,
		AbstractSockets: true,
	}
}

// CommandsRestricted reports whether the calling process is already
// inside the commands' restriction: the standing context, which every box
// has and only that restriction hides, cannot be read.
func CommandsRestricted() bool {
	f, err := os.Open(box.StandingFile)
	if err == nil {
		f.Close()
		return false
	}
	return errors.Is(err, os.ErrPermission)
}

// CommandEnv returns env without the settings that point a command into
// OpenCode's own folders, which the command cannot use: programs then fall
// back to their usual folders in the home folder.
func CommandEnv(env []string) []string {
	var out []string
	for _, e := range env {
		_, v, _ := strings.Cut(e, "=")
		if inside(v, box.Config) || inside(v, box.Data) {
			continue
		}
		out = append(out, e)
	}
	return out
}

func inside(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+"/")
}
