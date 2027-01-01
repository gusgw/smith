package box

import (
	"encoding/json"
	"fmt"
	"os"

	"smith/internal/name"
)

// A box may run a program of the owner's in place of OpenCode: Claude
// Code, or any other. Such a box has no OpenCode, no key holder and no
// bridge, and none of their folders; it has these instead.
var (
	// Program holds what the root service writes for one start of such a
	// box, read-only: ProgramFile, which says what to run.
	Program     = name.RuntimeDir() + "/program"
	ProgramFile = Program + "/program.json"
	// Claude is Claude Code's own folder, where it keeps its settings,
	// plugins, transcripts and login. It lies outside the home folder, so
	// that the login can be kept from the commands Claude Code runs without
	// keeping them from making files in the home folder.
	Claude = name.StateDir() + "/claude"
	// ClaudeLogin is where Claude Code keeps its login, and
	// ClaudeProfiles the folder where it keeps a sign-in to a Console
	// account that made no key. A sign-in to one that made a key keeps the
	// key in ClaudeState, among what else Claude Code notes there, and in
	// the copies of that file in ClaudeBackups.
	ClaudeLogin    = Claude + "/.credentials.json"
	ClaudeProfiles = Claude + "/anthropic"
	ClaudeState    = Claude + "/.claude.json"
	ClaudeBackups  = Claude + "/backups"
	// ChannelSocket is where the box's first program speaks with what Claude
	// Code starts to speak to the bridge: the channel's program and the
	// hooks. Nothing else in the box can put another in its place, since
	// Attach is closed to Claude Code and to its commands. Anything can
	// connect to it, so whoever does shows what ChannelToken holds, which
	// the commands cannot read.
	ChannelSocket = Attach + "/channel.sock"
	ChannelToken  = Program + "/channel-token"
)

// ProgramSpec is what a box runs in place of OpenCode, as the root service
// writes it for the box's supervisor.
type ProgramSpec struct {
	// What names the program for the owner, such as "Claude Code 2.1.352".
	What string `json:"what"`
	// Path is the program, and Args its arguments.
	Path string   `json:"path"`
	Args []string `json:"args,omitempty"`
	// Env are settings for the program's environment, each NAME=value.
	// None is secret: the file can be read by everything in the box.
	Env []string `json:"env,omitempty"`
	// SearchPath are folders put first on the search path of the program
	// and of the owner's shell, such as the one that holds the program.
	SearchPath []string `json:"search_path,omitempty"`
	// Secrets are the paths of the program's own secrets, such as its
	// login, which the commands it runs are kept from.
	Secrets []string `json:"secrets,omitempty"`
	// Plugins is, for Claude Code, the folder where it keeps its settings
	// and its plugins, whose servers the supervisor looks for before it
	// starts Claude Code.
	Plugins string `json:"plugins,omitempty"`
	// Conversations is, for a Claude Code that is joined to Matrix, the
	// folder where it keeps the conversations held in the agent's folder. It
	// goes on with the last of them at each start.
	Conversations string `json:"conversations,omitempty"`
}

// ReadProgram reads a ProgramSpec from a file.
func ReadProgram(path string) (ProgramSpec, error) {
	var p ProgramSpec
	b, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("%s: %w", path, err)
	}
	if p.Path == "" {
		return p, fmt.Errorf("%s names no program", path)
	}
	return p, nil
}

// ClaudeSecrets are the places of Claude Code's login, whichever way it was
// made: what the commands that it runs, and its own file tools, are kept
// from.
func ClaudeSecrets() []string {
	return []string{ClaudeLogin, ClaudeProfiles, ClaudeState, ClaudeBackups}
}
