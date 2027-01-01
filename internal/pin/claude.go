package pin

import _ "embed"

//go:embed claude.pin
var claudeFile string

// ClaudeCode is the pinned release of Claude Code, which is fetched only
// on a machine whose owner makes a Claude Code agent. claude.pin is the
// one place its version, address, checksum and size are written;
// scripts/fetch-claude.sh reads it too.
var ClaudeCode = parse(claudeFile)
