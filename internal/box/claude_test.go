package box

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"smith/internal/name"
)

// The settings a box gives Claude Code refuse its file tools secrets.txt
// and private/, wherever they lie, and each of the program's own secrets,
// as a whole path, with everything under it; and they pin the variables
// they are given. They are what Claude Code reads: one JSON object.
func TestClaudeSettingsRefuseSecretsAndPinVariables(t *testing.T) {
	b, err := ClaudeSettings([]string{"/var/lib/x/claude/.credentials.json", "/var/lib/x/claude/anthropic"},
		[]string{"CLAUDE_CODE_SHELL=/usr/bin/bash", "CLAUDE_CONFIG_DIR=/var/lib/x/claude", "not a setting"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Env         map[string]string `json:"env"`
		Permissions struct {
			Deny  []string `json:"deny"`
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b)
	}
	for _, want := range []string{
		"Read(//**/secrets.txt)", "Edit(//**/secrets.txt)", "Read(//**/private/**)", "Edit(//**/private/**)",
		"Read(//var/lib/x/claude/.credentials.json)", "Edit(//var/lib/x/claude/.credentials.json)",
		"Read(//var/lib/x/claude/anthropic)", "Read(//var/lib/x/claude/anthropic/**)",
		"Edit(//var/lib/x/claude/anthropic)", "Edit(//var/lib/x/claude/anthropic/**)",
	} {
		if !slices.Contains(got.Permissions.Deny, want) {
			t.Errorf("no rule %s among %v", want, got.Permissions.Deny)
		}
	}
	// Nothing is allowed by these settings: what Claude Code may do
	// without asking is the owner's to choose.
	if len(got.Permissions.Allow) != 0 {
		t.Errorf("the settings allow %v", got.Permissions.Allow)
	}
	if len(got.Env) != 2 || got.Env["CLAUDE_CODE_SHELL"] != "/usr/bin/bash" || got.Env["CLAUDE_CONFIG_DIR"] != "/var/lib/x/claude" {
		t.Errorf("the pinned variables: %v", got.Env)
	}
	// With nothing to pin, no variables are named at all.
	b, _ = ClaudeSettings(nil, nil, nil)
	var bare map[string]json.RawMessage
	if json.Unmarshal(b, &bare); bare["env"] != nil || bare["permissions"] == nil {
		t.Errorf("with nothing to pin: %s", b)
	}
}

// Channels are on whatever else is set, since with settings of this kind and
// none for channels, a key of the Console has them off. Every channel that
// Anthropic allows may still be named, and the program's; the program's is
// installed, and may answer without asking, only where it is wanted.
func TestClaudeSettingsAllowChannels(t *testing.T) {
	type settings struct {
		On      bool                                   `json:"channelsEnabled"`
		Allowed []struct{ Marketplace, Plugin string } `json:"allowedChannelPlugins"`
		Known   map[string]struct {
			Source struct{ Source, Path string }
		} `json:"extraKnownMarketplaces"`
		Enabled     map[string]bool `json:"enabledPlugins"`
		Permissions struct{ Allow, Deny []string }
		Hooks       map[string][]struct {
			Hooks []struct {
				Command string
				Args    []string
			}
		}
	}
	for _, wanted := range []bool{false, true} {
		var speaks []string
		if wanted {
			speaks = []string{"/usr/lib/x/first"}
		}
		b, err := ClaudeSettings(nil, nil, speaks)
		var got settings
		if err != nil || json.Unmarshal(b, &got) != nil {
			t.Fatalf("%v: %s", err, b)
		}
		names := map[string]bool{}
		for _, a := range got.Allowed {
			names["plugin:"+a.Plugin+"@"+a.Marketplace] = true
		}
		if !got.On || !names["plugin:telegram@claude-plugins-official"] || !names[ClaudeChannel()] || len(names) != 5 {
			t.Errorf("channels: %v, allowed %v", got.On, names)
		}
		if on := got.Enabled[name.Name+"@"+name.Name]; on != wanted || (len(got.Known) == 1) != wanted || (len(got.Permissions.Allow) > 0) != wanted || (len(got.Hooks) > 0) != wanted {
			t.Errorf("wanted %v: %s", wanted, b)
		}
		if !wanted {
			continue
		}
		if want := []string{ClaudeTool("reply"), ClaudeTool("send_file"), "Read(/" + Inbox + "/**)", "Edit(/" + Outbox + "/**)"}; !slices.Equal(got.Permissions.Allow, want) {
			t.Errorf("allowed without asking: %v", got.Permissions.Allow)
		}
		// What opens the way to the bridge is refused to the file tools.
		if !slices.Contains(got.Permissions.Deny, "Read(/"+ChannelToken+")") {
			t.Errorf("the channel's token can be read: %v", got.Permissions.Deny)
		}
		// Each hook runs the program itself, with no shell between.
		for _, e := range ClaudeHookEvents {
			h := got.Hooks[e]
			if len(h) != 1 || len(h[0].Hooks) != 1 || h[0].Hooks[0].Command != "/usr/lib/x/first" || !slices.Equal(h[0].Hooks[0].Args, []string{"hook"}) {
				t.Errorf("%s: %+v", e, h)
			}
		}
		// The settings name a folder in which the files list a plugin whose
		// server the channel is.
		files, err := ClaudeChannelFiles([]string{"/usr/lib/x/first", "channel"})
		if err != nil || len(files) != 2 {
			t.Fatalf("%v %v", files, err)
		}
		from := got.Known[name.Name].Source
		var market struct {
			Name    string
			Plugins []struct{ Name, Source string }
		}
		var plugin struct {
			Name       string
			McpServers map[string]struct {
				Command string
				Args    []string
			}
			Channels []struct{ Server string }
		}
		if json.Unmarshal(files[from.Path+"/.claude-plugin/marketplace.json"], &market) != nil || from.Source != "directory" ||
			market.Name != name.Name || len(market.Plugins) != 1 {
			t.Fatalf("the list: %+v from %+v", market, from)
		}
		if json.Unmarshal(files[filepath.Join(from.Path, market.Plugins[0].Source, ".claude-plugin/plugin.json")], &plugin) != nil ||
			plugin.Name != market.Plugins[0].Name || len(plugin.Channels) != 1 {
			t.Fatalf("the plugin: %+v", plugin)
		}
		if run := plugin.McpServers[plugin.Channels[0].Server]; run.Command != "/usr/lib/x/first" || len(run.Args) != 1 || run.Args[0] != "channel" {
			t.Errorf("the channel runs %+v", run)
		}
	}
}
