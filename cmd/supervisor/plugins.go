package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"smith/internal/box"
)

// Claude Code starts the servers that its plugins bring: for a messaging
// plugin, the one through which the agent hears its owner. If the program of
// one is not in the box, only Claude Code itself says so, at its terminal,
// and goes on without it: the agent looks well, and hears nothing. So the
// supervisor looks before it first starts Claude Code, and does not start it
// if an enabled plugin's server cannot run, as the start of a box whose
// program is missing fails too.
//
// What it reads is Claude Code's own, in the box and as the box sees it, and
// anything in the box may have written it. It is read for this alone, and
// what cannot be read, or has another form than is known, is passed over: the
// check is a help to the owner, not a guard.

// missingForPlugins says which servers of Claude Code's enabled plugins cannot run,
// each in words, given the folder where Claude Code keeps its files and the
// search path that it will have.
func missingForPlugins(dir, searchPath string) []string {
	var settings struct {
		Enabled map[string]any `json:"enabledPlugins"`
	}
	var installed struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	readJSON(filepath.Join(dir, "settings.json"), &settings)
	readJSON(filepath.Join(dir, "plugins", "installed_plugins.json"), &installed)
	var out []string
	for plugin, on := range settings.Enabled {
		if on == nil || on == false {
			continue
		}
		root := installPath(installed.Plugins[plugin])
		if root == "" {
			continue
		}
		for server, command := range pluginServers(root) {
			if command == "" || strings.Contains(command, "${") || inBox(command, searchPath) {
				// A command with a variable in it is most often the
				// plugin's own, beneath ${CLAUDE_PLUGIN_ROOT}.
				continue
			}
			out = append(out, fmt.Sprintf("the plugin %s needs the program %s, for its server %s", plugin, command, server))
		}
	}
	slices.Sort(out)
	return out
}

func readJSON(path string, into any) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 8<<20 {
		return false
	}
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, into) == nil
}

// installPath is where a plugin lies, from its entry in Claude Code's list
// of those installed, which is a list of places or a single one.
func installPath(entry json.RawMessage) string {
	type place struct {
		Path string `json:"installPath"`
	}
	var many []place
	if json.Unmarshal(entry, &many) == nil && len(many) > 0 {
		return many[0].Path
	}
	var one place
	json.Unmarshal(entry, &one)
	return one.Path
}

// pluginServers gives the command of each server that a plugin brings, by
// the server's name: from its .mcp.json, or from plugin.json, where they may
// stand or be named as another file.
func pluginServers(root string) map[string]string {
	read := func(path string) map[string]json.RawMessage {
		var wrapped struct {
			Servers map[string]json.RawMessage `json:"mcpServers"`
		}
		if readJSON(path, &wrapped) && len(wrapped.Servers) > 0 {
			return wrapped.Servers
		}
		var bare map[string]json.RawMessage
		readJSON(path, &bare)
		return bare
	}
	servers := read(filepath.Join(root, ".mcp.json"))
	if len(servers) == 0 {
		var plugin struct {
			Servers json.RawMessage `json:"mcpServers"`
		}
		readJSON(filepath.Join(root, ".claude-plugin", "plugin.json"), &plugin)
		var file string
		if json.Unmarshal(plugin.Servers, &file) == nil && file != "" {
			servers = read(filepath.Join(root, file))
		} else {
			json.Unmarshal(plugin.Servers, &servers)
		}
	}
	out := map[string]string{}
	for server, raw := range servers {
		var spec struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(raw, &spec) == nil {
			out[server] = spec.Command
		}
	}
	return out
}

// inBox reports whether a command can be run here: by its whole path, or
// from a folder of the search path.
func inBox(command, searchPath string) bool {
	runs := func(path string) bool {
		fi, err := os.Stat(path)
		return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
	}
	if strings.Contains(command, "/") {
		return runs(command)
	}
	return slices.ContainsFunc(filepath.SplitList(searchPath), func(dir string) bool { return dir != "" && runs(filepath.Join(dir, command)) })
}

// pluginsProblem says, in one line, what the enabled plugins need that the
// box has not got, and what to do, or is "".
func pluginsProblem(spec box.ProgramSpec, env []string) string {
	if spec.Plugins == "" {
		return ""
	}
	path := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			path = v
		}
	}
	missing := missingForPlugins(spec.Plugins, path)
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("%s cannot run its plugins: %s. It was looked for in %s. Install it on this machine, or grant the agent the folder it is in; "+
		"or turn the plugin off, in settings.json in the agent's folder for Claude Code", spec.What, strings.Join(missing, "; "), path)
}
