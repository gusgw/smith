// Package name holds the program's name, defined once.
//
// Every other name the program uses (commands, services, folders, the
// group, container names and Matrix device names) is derived from Name, so
// that the program can be renamed by changing Default here, or at build
// time with
//
//	go build -ldflags "-X <module>/internal/name.Name=<other>"
//
// A full rename also changes the Go module path in go.mod and in the import
// lines, the packages' own files, and the documentation.
package name

import (
	"fmt"
	"regexp"
	"strings"
)

// Default is the name the program is built with unless overridden.
const Default = "smith"

// Name is the name in use. A build may override it with -ldflags -X.
var Name = Default

// Command is the owner's command-line program.
func Command() string { return Name }

// RootService is the program that runs as root and starts boxes.
func RootService() string { return Name + "d" }

// Bridge is the per-agent program that connects rooms to the agent.
func Bridge() string { return Name + "-bridge" }

// SSHFilter is the per-agent ssh agent filter.
func SSHFilter() string { return Name + "-ssh" }

// Supervisor is the small program that runs first inside each box and
// starts OpenCode.
func Supervisor() string { return Name + "-supervisor" }

// Restrict is the program that restricts the agent's commands and OpenCode
// inside a box.
func Restrict() string { return Name + "-restrict" }

// KeyHolder is the per-agent Matrix key holder.
func KeyHolder() string { return Name + "-matrix" }

// Judge is the per-agent judge of permission requests, which records what
// it would have decided.
func Judge() string { return Name + "-judge" }

// Group is the system group whose members may use the root service.
func Group() string { return Name }

// ConfigDir is the folder holding the configuration file.
func ConfigDir() string { return "/etc/" + Name }

// ConfigFile is the configuration file.
func ConfigFile() string { return ConfigDir() + "/" + Name + ".toml" }

// StateDir is the folder holding lasting state.
func StateDir() string { return "/var/lib/" + Name }

// RuntimeDir holds what lasts only until the machine restarts, such as each
// box's fresh root folder.
func RuntimeDir() string { return "/run/" + Name }

// BoxUnit is the temporary systemd service that runs an agent's box.
func BoxUnit(agent string) string { return Unit(Name+"-box", agent) }

// Machine is the container name of an agent's box. The dot keeps it apart
// from containers named with only letters, digits and hyphens; systemd
// accepts it.
func Machine(agent string) string { return Name + "." + agent }

// Unit is the systemd unit of one part for one agent, for example
// Unit(Bridge(), "alice") is "<name>-bridge@alice.service".
func Unit(part, agent string) string { return fmt.Sprintf("%s@%s.service", part, agent) }

// DeviceName is the Matrix device name for an agent's login, saying what the
// login is for.
func DeviceName(agent, purpose string) string {
	return fmt.Sprintf("%s %s (%s)", Name, agent, purpose)
}

var notIDChar = regexp.MustCompile(`[^a-z0-9]`)

// Session is the agent's one OpenCode session, derived from its name so
// that the bridge, and an attached terminal, find it again after any
// restart.
func Session(agent string) string {
	return "ses_" + notIDChar.ReplaceAllString(strings.ToLower(Name+agent), "")
}
