package opencode

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
)

// OpenCode's terminal interface keeps what its user changes in it, such as
// the theme or a hidden sidebar, in a file cli.json in its settings folder.
// The same file can name plugins, which are code that the interface loads,
// and can tell the interface to allow every permission request without
// asking. The interface is not restricted as the agent's commands are, and
// holds OpenCode's password. So when such a file comes from elsewhere, as
// in the archive of an agent that has moved, only settings of
// how the interface looks and feels are taken from it, each by name and of
// a harmless shape; everything else is dropped. The names are those of
// OpenCode 2.2.6 (packages/tui/src/config/index.tsx in its source).

type preference int

const (
	prefSwitch preference = iota // true or false
	prefNumber                   // a number
	prefWord                     // a short plain word, such as a theme's name
)

// preferenceWord is a setting's value that is a word: no path, and nothing
// a program could be named by.
var preferenceWord = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// preferences are the settings taken, by section. Not among them: plugins,
// keybinds, experimental and debug; in session, permissions, which can
// allow every request; and in attention, the sound files.
var preferences = map[string]map[string]preference{
	"theme":     {"name": prefWord, "mode": prefWord},
	"leader":    {"timeout": prefNumber},
	"scroll":    {"speed": prefNumber, "acceleration": prefSwitch},
	"attention": {"notifications": prefSwitch, "sound": prefSwitch, "volume": prefNumber},
	"diffs": {"source": prefWord, "wrap": prefWord, "tree": prefSwitch, "single": prefSwitch, "fullscreen": prefSwitch,
		"view": prefWord},
	"terminal": {"title": prefSwitch, "copy": prefWord},
	"prompt":   {"editor": prefSwitch, "paste": prefWord, "image_preview": prefSwitch},
	"session": {"sidebar": prefWord, "scrollbar": prefSwitch, "submit_scroll": prefWord, "thinking": prefWord,
		"grouping": prefWord, "verbosity": prefWord, "image_preview": prefSwitch, "tps": prefSwitch, "markdown": prefWord,
		"new_location": prefWord},
	"tabs": {"mode": prefWord, "scope": prefWord, "layout": prefWord, "indicators": prefWord},
	"mini": {"thinking": prefWord, "tools": prefWord, "shell_output": prefWord, "turn_summary": prefWord, "footer": prefWord,
		"splash": prefWord, "work_spinner": prefWord, "mono": prefSwitch, "replay": prefSwitch, "replay_limit": prefNumber},
	"cursor": {"style": prefWord, "blinking": prefSwitch},
}

// topPreferences are the settings taken that are in no section.
var topPreferences = map[string]preference{"animations": prefSwitch, "highlights": prefSwitch, "mouse": prefSwitch}

// harmless reports whether a value has the shape of its kind.
func (p preference) harmless(v any) bool {
	switch x := v.(type) {
	case bool:
		return p == prefSwitch
	case float64:
		return p == prefNumber && !math.IsNaN(x) && math.Abs(x) <= 1e9
	case string:
		return p == prefWord && preferenceWord.MatchString(x)
	}
	return false
}

// Preferences takes from the text of a cli.json the settings of how the
// terminal interface looks and feels, and returns them as the text of a new
// cli.json, with the names of what it dropped, such as "plugins" or
// "session.permissions". With nothing to keep it returns no text. A file
// that is not a JSON object is an error.
func Preferences(text []byte) (kept []byte, dropped []string, err error) {
	var all map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(text), &all); err != nil {
		return nil, nil, errors.New("it is not a JSON object")
	}
	out := map[string]any{}
	for name, v := range all {
		if kind, ok := topPreferences[name]; ok && kind.harmless(v) {
			out[name] = v
			continue
		}
		section, ok := v.(map[string]any)
		if allowed := preferences[name]; ok && allowed != nil {
			keep := map[string]any{}
			for key, value := range section {
				if kind, ok := allowed[key]; ok && kind.harmless(value) {
					keep[key] = value
				} else {
					dropped = append(dropped, name+"."+key)
				}
			}
			if len(keep) > 0 {
				out[name] = keep
			}
			continue
		}
		// OpenCode's own name for the file's form says nothing.
		if name != "$schema" {
			dropped = append(dropped, name)
		}
	}
	slices.Sort(dropped)
	if len(out) == 0 {
		return nil, dropped, nil
	}
	kept, err = json.MarshalIndent(out, "", "  ")
	return append(kept, '\n'), dropped, err
}
