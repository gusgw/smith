package restrict

import (
	"errors"
	"os"
	"path/filepath"

	"smith/internal/box"
)

// A box may run a program of the owner's in place of OpenCode. What
// protects the machine and the other agents is kept for it; what is only
// OpenCode's is left out.

// ProgramWrapped are the programs the restriction is mounted over in such
// a box: those of an OpenCode box, and zsh, which Claude Code chooses
// before bash when it is left to choose.
var ProgramWrapped = append(append([]string{}, Wrapped...), "zsh")

// Program is the restriction on a program of the owner's, and so on
// everything it starts: it hides the folders of the supervisor's sockets,
// so that nothing in the box can open a terminal there or take the
// socket's place; it refuses connections to every agent's OpenCode server
// and listening on any agent's port, since a program that listened there
// would be taken for that agent's OpenCode; and it refuses abstract Unix
// sockets outside the box's restriction, such as the host's.
func Program() Policy {
	return Policy{
		Root:            "/",
		Hide:            []string{box.Attach, box.Server},
		FirstPort:       FirstPort,
		LastPort:        LastPort,
		AbstractSockets: true,
	}
}

// What OwnProgram finds.
const (
	// NoProgram: the box has no record of a program of the owner's; it
	// runs OpenCode.
	NoProgram = iota
	// Restricted: the caller is inside the commands' restriction already,
	// which hides the record.
	Restricted
	// NoSecrets: the program has no secrets of its own, so its commands
	// carry the program's restriction and need no second one.
	NoSecrets
	// Secrets: the caller is to restrict itself with the policy returned.
	Secrets
)

// OwnProgram reads a box's record of the program it runs in place of
// OpenCode, which is at box.ProgramFile, and says how a command there is
// to be restricted. The commands of a program with secrets of its own,
// such as Claude Code's login, are kept from them: the policy returned
// hides the secrets and the folder of the record itself, which is how a
// command is known to be restricted already. The ports are closed by the
// program's restriction, which every command inherits.
func OwnProgram(file string) (Policy, int, error) {
	spec, err := box.ReadProgram(file)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return Policy{}, NoProgram, nil
	case errors.Is(err, os.ErrPermission):
		return Policy{}, Restricted, nil
	case err != nil:
		return Policy{}, 0, err
	case len(spec.Secrets) == 0:
		return Policy{}, NoSecrets, nil
	}
	return Policy{Root: "/", Hide: append([]string{filepath.Dir(file), box.Attach, box.Server}, spec.Secrets...)}, Secrets, nil
}
