package bridge

import (
	"strings"

	"smith/internal/box"
	"smith/internal/opencode"
)

// The default permission rules: the agent may
// read, edit and run commands in its box without asking, since the box is
// what limits it; it may not read or edit a file called secrets.txt or
// anything in a folder called private/, nor touch the program's own folders
// in the box, OpenCode's among them, with its file tools; and a short list
// of destructive commands asks the owner first.
//
// OpenCode matches each rule as a whole-string pattern in which * matches
// anything, the last matching rule decides, and any matching deny wins.

// askCommands are shell commands that ask the owner first. OpenCode divides
// a command at pipes and the like and matches each part alone, so no rule
// can name a download piped into a shell; rules that tried never matched.
var askCommands = []string{
	"git push --force*", "git push -f*", "git push * --force*", "git push * -f *", "git push * -f",
	"rm -rf /", "rm -rf / *", "rm -rf ~", "rm -rf ~/", "rm -rf $HOME*",
}

// secretPaths are files the agent's file tools may not touch.
var secretPaths = []string{"secrets.txt", "*/secrets.txt", "private/*", "*/private/*", "private", "*/private"}

// ownPaths are the program's own folders in the box, OpenCode's among them,
// and other processes' files under /proc, none of which the agent's file
// tools need.
// OpenCode runs those tools itself, outside the restriction on the agent's
// commands, and matches its rules against the path as written, so these
// rules shut the direct way in but not a way through a link.
var ownPaths = func() []string {
	var out []string
	for _, d := range []string{box.Secrets, box.Config, box.Data, box.Attach, box.Server, box.Terminal, "/proc"} {
		out = append(out, d, d+"/*")
	}
	return out
}()

// DefaultRules returns the rules every session starts with, the owner's
// standing permissions (allow grants, each ACTION:PATTERN), and the commands
// the owner has allowed for now with "run CODE". Neither can open what the
// rules deny.
func DefaultRules(standing, allowedCommands []string) []opencode.Rule {
	rules := []opencode.Rule{{Action: "*", Resource: "*", Effect: "allow"}}
	for _, c := range askCommands {
		rules = append(rules, opencode.Rule{Action: "shell", Resource: c, Effect: "ask"})
	}
	for _, s := range standing {
		if action, pattern, ok := strings.Cut(s, ":"); ok && action != "" && pattern != "" {
			rules = append(rules, opencode.Rule{Action: action, Resource: pattern, Effect: "allow"})
		}
	}
	// OpenCode's patterns cannot escape * or ?, so no command that holds
	// one is ever allowed this way (Request.exact).
	for _, c := range allowedCommands {
		rules = append(rules, opencode.Rule{Action: "shell", Resource: c, Effect: "allow"})
	}
	for _, p := range secretPaths {
		for _, action := range []string{"read", "edit"} {
			rules = append(rules, opencode.Rule{Action: action, Resource: p, Effect: "deny"})
		}
	}
	for _, p := range ownPaths {
		for _, action := range []string{"read", "edit", "glob", "grep"} {
			rules = append(rules, opencode.Rule{Action: action, Resource: p, Effect: "deny"})
		}
	}
	// OpenCode offers outside tools only inside its "execute" tool unless
	// it is denied; denying it offers matrix_reply directly.
	rules = append(rules, opencode.Rule{Action: "execute", Resource: "*", Effect: "deny"})
	return rules
}
