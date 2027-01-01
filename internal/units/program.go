package units

import "path/filepath"

// ClaudeDir is the folder in an agent's record where its Claude Code keeps
// its settings, plugins, transcripts and login. It is the owner's alone,
// and is bound into the agent's box, and into no other.
func ClaudeDir(agent string) string { return filepath.Join(AgentDir(agent), "claude") }
