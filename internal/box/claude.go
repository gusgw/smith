package box

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"smith/internal/name"
)

// Claude Code reads settings that nothing it runs can change from a folder
// of the system's, where an organisation's are put for it
// (https://code.claude.com/docs/en/managed-settings). In a box that runs
// Claude Code the root service writes them there, in the box's own root
// folder, which the agent cannot write.
const (
	ClaudeManaged     = "/etc/claude-code"
	ClaudeManagedFile = ClaudeManaged + "/managed-settings.json"
	// ClaudeWords holds instructions, which Claude Code gives its model at
	// the start of every session, before any of its own or a project's
	// (https://code.claude.com/docs/en/memory, "Deploy organization-wide
	// CLAUDE.md"). No setting can leave this file out by its name.
	ClaudeWords = ClaudeManaged + "/CLAUDE.md"
)

// ClaudeKeepsWords are the variables, each NAME=value, that have Claude Code
// read its files of instructions whatever its other settings say, which the
// agent's commands can write: with any of the three set there, release
// 2.1.352 reads none of them, ClaudeWords among them. An owner who gives
// Claude Code the option --bare or --safe-mode turns them off all the same.
var ClaudeKeepsWords = []string{"CLAUDE_CODE_DISABLE_CLAUDE_MDS=0", "CLAUDE_CODE_SIMPLE=0", "CLAUDE_CODE_SAFE_MODE=0"}

// claudeSecretRules keep Claude Code's file tools from a file called
// secrets.txt and from anything in a folder called private/, wherever they
// lie. They are the rules an OpenCode agent is given (bridge.DefaultRules),
// in Claude Code's own form, in which a path that begins with two slashes
// is a whole path.
var claudeSecretRules = []string{
	"Read(//**/secrets.txt)", "Edit(//**/secrets.txt)",
	"Read(//**/private/**)", "Edit(//**/private/**)",
}

// ClaudeSettings returns the settings that a box gives Claude Code where
// nothing in the box can change them:
//
//   - its file tools are refused secrets.txt and private/, as an OpenCode
//     agent's are, and are refused the program's own secrets, such as its
//     login, each a whole path: the file, and everything under it if it is
//     a folder. Claude Code applies a rule that refuses to the path asked
//     for and to the file a link leads to. The rules bind its own tools,
//     not the commands it runs, which the box's restriction keeps out;
//   - the variables in pinned, each NAME=value, keep their values whatever
//     Claude Code's other settings say, which the agent's commands can
//     write: the folder its secrets lie in, and the shell that the
//     restriction is mounted over.
//
// Channels, by which messages reach Claude Code from outside
// (https://code.claude.com/docs/en/channels), are allowed: with a key of the
// Anthropic Console and any settings of this kind they would be off. The
// owner still names each one, with --channels. Those that may be named are
// Anthropic's own list, which a list here takes the place of, and the
// program's.
//
// speaks is the program that speaks for a Claude Code that is joined to
// Matrix, and its first arguments; empty for any other. The program's
// channel is then installed, and its hooks
// (https://code.claude.com/docs/en/hooks) tell the bridge what happens. They
// are run without a shell, so no command's restriction lies on them.
func ClaudeSettings(secrets, pinned, speaks []string) ([]byte, error) {
	var s struct {
		Env         map[string]string `json:"env,omitempty"`
		Permissions struct {
			Allow []string `json:"allow,omitempty"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
		Channels     bool            `json:"channelsEnabled"`
		Allowed      []claudePlugin  `json:"allowedChannelPlugins"`
		Marketplaces map[string]any  `json:"extraKnownMarketplaces,omitempty"`
		Plugins      map[string]bool `json:"enabledPlugins,omitempty"`
		Hooks        map[string]any  `json:"hooks,omitempty"`
	}
	s.Channels = true
	for _, p := range []string{"telegram", "discord", "imessage", "fakechat"} {
		s.Allowed = append(s.Allowed, claudePlugin{"claude-plugins-official", p})
	}
	s.Allowed = append(s.Allowed, claudePlugin{name.Name, name.Name})
	if len(speaks) > 0 {
		s.Marketplaces = map[string]any{name.Name: map[string]any{
			"source": map[string]string{"source": "directory", "path": claudeChannelDir}}}
		s.Plugins = map[string]bool{name.Name + "@" + name.Name: true}
		// The owner reads what is sent there, so sending it needs no leave,
		// nor do the folders of the files that pass between them.
		s.Permissions.Allow = []string{ClaudeTool("reply"), ClaudeTool("send_file"), "Read(/" + Inbox + "/**)", "Edit(/" + Outbox + "/**)"}
		s.Hooks = map[string]any{}
		for _, e := range ClaudeHookEvents {
			timeout := 10
			if e == "PermissionRequest" {
				timeout = claudeAskTime
			}
			s.Hooks[e] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": speaks[0],
				"args": append(slices.Clone(speaks[1:]), "hook"), "timeout": timeout}}}}
		}
		secrets = append(slices.Clone(secrets), ChannelToken)
	}
	s.Permissions.Deny = claudeDenials(secrets)
	for _, e := range pinned {
		if k, v, ok := strings.Cut(e, "="); ok && k != "" {
			if s.Env == nil {
				s.Env = map[string]string{}
			}
			s.Env[k] = v
		}
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

type claudePlugin struct {
	Marketplace string `json:"marketplace"`
	Plugin      string `json:"plugin"`
}

// claudeChannelDir holds the program's channel as Claude Code loads it: a
// plugin, in a folder that lists it. Claude Code loads it from this folder
// itself, which is root's, and makes no copy that the agent could change.
const claudeChannelDir = ClaudeManaged + "/channel"

// claudeAskTime is how long, in seconds, the hook that asks the owner waits:
// longer than the bridge lets a request wait.
const claudeAskTime = 5 * 60 * 60

// ClaudeHookEvents are what Claude Code tells the bridge of.
var ClaudeHookEvents = []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure",
	"PermissionRequest", "Stop", "StopFailure", "Interrupt"}

// ClaudeConversations is the folder where Claude Code keeps the
// conversations held in a folder, or "" for a path so long that it gives the
// folder another name.
func ClaudeConversations(folder string) string {
	n := strings.Map(func(r rune) rune {
		if r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return r
		}
		return '-'
	}, folder)
	if len(n) > 200 {
		return ""
	}
	return Claude + "/projects/" + n
}

// ClaudeChannel is what --channels calls the program's channel, and
// ClaudeTool what Claude Code calls one of its tools.
func ClaudeChannel() string { return "plugin:" + name.Name + "@" + name.Name }

func ClaudeTool(tool string) string {
	return "mcp__plugin_" + name.Name + "_" + name.Name + "__" + tool
}

// ClaudeChannelFiles are the files of that plugin, by their paths in the
// box. command is what Claude Code runs to speak with the channel.
func ClaudeChannelFiles(command []string) (map[string][]byte, error) {
	n := name.Name
	out := map[string][]byte{}
	for path, v := range map[string]any{
		filepath.Join(claudeChannelDir, ".claude-plugin", "marketplace.json"): map[string]any{
			"name": n, "owner": map[string]string{"name": n},
			"plugins": []map[string]string{{"name": n, "source": "./" + n, "description": "Your owner, in Matrix"}}},
		filepath.Join(claudeChannelDir, n, ".claude-plugin", "plugin.json"): map[string]any{
			"name": n, "version": "1.0.0", "description": "Your owner, in Matrix",
			"mcpServers": map[string]any{n: map[string]any{"command": command[0], "args": command[1:]}},
			"channels":   []map[string]string{{"server": n}}},
	} {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return nil, err
		}
		out[path] = append(b, '\n')
	}
	return out, nil
}

// claudeDenials are the rules that refuse Claude Code's own file tools the
// owner's secrets and the program's.
func claudeDenials(secrets []string) []string {
	out := append([]string{}, claudeSecretRules...)
	for _, path := range secrets {
		for _, tool := range []string{"Read", "Edit"} {
			out = append(out, tool+"(/"+path+")", tool+"(/"+path+"/**)")
		}
	}
	return out
}

// ClaudeOptions gives Claude Code the same rules a second time, as an
// option on its command line. It takes its managed settings from one place
// only, and those that an owner's organisation sends come before the file
// that ClaudeSettings makes: with any such settings, the rules in the file
// are not applied. Rules that refuse are added together from every other
// place, the command line among them. Written with "=", the option takes
// this one word, and none of the owner's own options after it.
func ClaudeOptions(secrets []string) []string {
	return []string{"--disallowedTools=" + strings.Join(claudeDenials(secrets), ",")}
}
