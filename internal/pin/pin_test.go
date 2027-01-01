package pin

import "testing"

func TestThePinIsComplete(t *testing.T) {
	if OpenCode.Version == "" || OpenCode.URL == "" || len(OpenCode.SHA256) != 64 {
		t.Fatalf("%+v", OpenCode)
	}
}

// The pin of Claude Code is complete, and names the release it says it
// does: the address holds the version, for Linux on x86-64.
func TestThePinOfClaudeCodeIsComplete(t *testing.T) {
	c := ClaudeCode
	if c.Version == "" || len(c.SHA256) != 64 || c.Size < 1<<20 ||
		c.URL != "https://downloads.claude.ai/claude-code-releases/"+c.Version+"/linux-x64/claude" {
		t.Fatalf("%+v", c)
	}
}
