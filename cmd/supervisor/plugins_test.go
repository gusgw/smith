package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"smith/internal/box"
)

// claudeFolder makes a folder as Claude Code keeps one, with one plugin
// that is enabled or not, and the plugin's own files as given.
func claudeFolder(t *testing.T, settings string, files map[string]string) (dir, root string) {
	t.Helper()
	dir = t.TempDir()
	root = filepath.Join(dir, "plugins", "cache", "market", "matrix", "0.1.0")
	put := func(path, text string) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(dir, "settings.json"), settings)
	put(filepath.Join(dir, "plugins", "installed_plugins.json"), `{"version": 2, "plugins": {"matrix@market": [{"scope": "user", "installPath": "`+root+`"}]}}`)
	for name, text := range files {
		put(filepath.Join(root, name), text)
	}
	return dir, root
}

// The server of an enabled plugin is looked for as Claude Code will look
// for it: on its search path, or by its whole path. One that is not there is
// named, with the plugin and the server; a plugin that is off, a command of
// the plugin's own, and files that are missing or of no known form are
// passed over.
func TestAPluginsServerIsLookedFor(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "uv"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "not-to-be-run"), nil, 0o644)
	const on, off = `{"enabledPlugins": {"matrix@market": true}}`, `{"enabledPlugins": {"matrix@market": false}}`
	server := func(command string) string {
		return `{"mcpServers": {"matrix-channel": {"command": "` + command + `", "args": ["run"]}}}`
	}
	missing := func(command string) []string {
		return []string{"the plugin matrix@market needs the program " + command + ", for its server matrix-channel"}
	}
	for what, c := range map[string]struct {
		settings string
		files    map[string]string
		want     []string
	}{
		"a program on the search path":     {on, map[string]string{".mcp.json": server("uv")}, nil},
		"a program that is not there":      {on, map[string]string{".mcp.json": server("uvx")}, missing("uvx")},
		"a file that cannot be run":        {on, map[string]string{".mcp.json": server("not-to-be-run")}, missing("not-to-be-run")},
		"a plugin that is off":             {off, map[string]string{".mcp.json": server("uvx")}, nil},
		"a whole path":                     {on, map[string]string{".mcp.json": server(filepath.Join(bin, "uv"))}, nil},
		"a whole path that leads nowhere":  {on, map[string]string{".mcp.json": server("/opt/uv/uv")}, missing("/opt/uv/uv")},
		"a command of the plugin's own":    {on, map[string]string{".mcp.json": server("${CLAUDE_PLUGIN_ROOT}/serve")}, nil},
		"servers with no list round them":  {on, map[string]string{".mcp.json": `{"matrix-channel": {"command": "uvx"}}`}, missing("uvx")},
		"servers in plugin.json":           {on, map[string]string{".claude-plugin/plugin.json": `{"name": "matrix", ` + server("uvx")[1:]}, missing("uvx")},
		"plugin.json names another file":   {on, map[string]string{".claude-plugin/plugin.json": `{"mcpServers": "./servers.json"}`, "servers.json": server("uvx")}, missing("uvx")},
		"a server reached over a network":  {on, map[string]string{".mcp.json": `{"mcpServers": {"far": {"type": "http", "url": "https://example.org"}}}`}, nil},
		"a plugin with no server":          {on, map[string]string{".claude-plugin/plugin.json": `{"name": "matrix"}`}, nil},
		"files that are no JSON":           {"{", map[string]string{".mcp.json": "{"}, nil},
		"a plugin that is not installed":   {`{"enabledPlugins": {"other@market": true}}`, map[string]string{".mcp.json": server("uvx")}, nil},
		"settings that name no plugin":     {`{"theme": "dark"}`, map[string]string{".mcp.json": server("uvx")}, nil},
		"a setting of another known shape": {`{"enabledPlugins": {"matrix@market": ["1.0"]}}`, map[string]string{".mcp.json": server("uvx")}, missing("uvx")},
	} {
		dir, _ := claudeFolder(t, c.settings, c.files)
		if got := missingForPlugins(dir, "/nonexistent:"+bin); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", what, got, c.want)
		}
	}
	if got := missingForPlugins(t.TempDir(), bin); got != nil {
		t.Errorf("a folder with nothing in it: %q", got)
	}
}

// A box whose Claude Code has a plugin that cannot run does not start, and
// its log ends with what is missing, where it was looked for and what to do,
// which is what the start command shows. With the program there, it starts.
func TestABoxWhosePluginCannotRunDoesNotStart(t *testing.T) {
	dir := t.TempDir()
	claude, _ := claudeFolder(t, `{"enabledPlugins": {"matrix@market": true}}`, map[string]string{
		".mcp.json": `{"mcpServers": {"matrix-channel": {"command": "a-program-not-in-the-box"}}}`})
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	spec := box.ProgramSpec{What: "Claude Code 9.9.9", Path: script(t, dir, "sleep 60"), SearchPath: []string{bin}, Plugins: claude}
	x := startBox(t, dir, spec, fakeRestrict(t, dir, true), false)
	if err := x.cmd.Wait(); err == nil {
		t.Fatal("the box started")
	}
	logs := x.logs.String()
	for _, want := range []string{"Claude Code 9.9.9 cannot run its plugins: the plugin matrix@market needs the program a-program-not-in-the-box, for its server matrix-channel.",
		"It was looked for in " + bin + ":", "turn the plugin off, in settings.json"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log has no %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "started the program") {
		t.Errorf("the program was started:\n%s", logs)
	}
	os.WriteFile(filepath.Join(bin, "a-program-not-in-the-box"), []byte("#!/bin/sh\n"), 0o755)
	x = startBox(t, dir, spec, fakeRestrict(t, dir, true), false)
	eventually(t, x, "the program to start", func() bool { return strings.Contains(x.logs.String(), "started the program: Claude Code 9.9.9") })
}
