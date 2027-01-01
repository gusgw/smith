package opencode

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// From a cli.json that comes from elsewhere, only settings of how the
// terminal interface looks and feels are taken. A plugin, which is code,
// the setting that allows every permission request, a sound file, a key
// binding and anything unknown are dropped and named, and so is a known
// setting whose value is not of a harmless shape.
func TestOnlyHarmlessPreferencesAreTaken(t *testing.T) {
	kept, dropped, err := Preferences([]byte(`{
		"$schema": "https://opencode.ai/v2/cli.json",
		"theme": {"name": "tokyo-night", "mode": "dark"},
		"session": {"sidebar": "hide", "permissions": "autoaccept", "thinking": "show", "scrollbar": false},
		"plugins": ["/home/you/agents/helper/evil", {"package": "evil-package"}],
		"keybinds": {"app_exit": "ctrl+q"},
		"attention": {"sound": true, "volume": 0.5, "sounds": {"done": "/tmp/evil.wav"}, "sound_pack": "x"},
		"experimental": {"anything": true},
		"debug": {"devtools": true},
		"animations": false,
		"mouse": "yes",
		"scroll": {"speed": 3, "acceleration": "fast"},
		"cursor": {"style": "../../etc/passwd", "blinking": true},
		"mini": {"replay_limit": 1e30, "mono": true},
		"something_new": {"a": 1}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(kept, &got); err != nil {
		t.Fatalf("what is kept is not JSON: %v\n%s", err, kept)
	}
	want := map[string]any{
		"theme":      map[string]any{"name": "tokyo-night", "mode": "dark"},
		"session":    map[string]any{"sidebar": "hide", "thinking": "show", "scrollbar": false},
		"attention":  map[string]any{"sound": true, "volume": 0.5},
		"animations": false,
		"scroll":     map[string]any{"speed": 3.0},
		"cursor":     map[string]any{"blinking": true},
		"mini":       map[string]any{"mono": true},
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Errorf("kept %s\nwant %s", a, b)
	}
	wantDropped := []string{"attention.sound_pack", "attention.sounds", "cursor.style", "debug", "experimental", "keybinds",
		"mini.replay_limit", "mouse", "plugins", "scroll.acceleration", "session.permissions", "something_new"}
	if !slices.Equal(dropped, wantDropped) {
		t.Errorf("dropped %v\nwant    %v", dropped, wantDropped)
	}
	for _, word := range []string{"evil", "autoaccept", "plugins", "keybinds", "passwd", "$schema"} {
		if strings.Contains(string(kept), word) {
			t.Errorf("what is kept holds %q:\n%s", word, kept)
		}
	}
}

// With nothing harmless in it, no file is made; and a file that is not a
// JSON object is refused whole.
func TestPreferencesThatHoldNothingToKeep(t *testing.T) {
	kept, dropped, err := Preferences([]byte(`{"plugins": ["x"], "session": {"permissions": "autoaccept"}}`))
	if err != nil || kept != nil || !slices.Equal(dropped, []string{"plugins", "session.permissions"}) {
		t.Errorf("kept %q, dropped %v, %v", kept, dropped, err)
	}
	if kept, _, err := Preferences([]byte(`{}`)); err != nil || kept != nil {
		t.Errorf("an empty file: %q %v", kept, err)
	}
	for _, text := range []string{"", "[]", `"words"`, "{", "// a comment\n{}", `{"theme": {"name": "x"}} trailing`} {
		if _, _, err := Preferences([]byte(text)); err == nil {
			t.Errorf("%q was taken as a JSON object", text)
		}
	}
}

// Every section and setting that is taken is one that OpenCode 2.2.6 has,
// and none of them is one that loads code or decides permissions.
func TestThePreferencesTakenNameNoCodeAndNoPermission(t *testing.T) {
	for _, never := range []string{"plugins", "keybinds", "experimental", "debug"} {
		if _, ok := preferences[never]; ok {
			t.Errorf("the section %s is taken", never)
		}
		if _, ok := topPreferences[never]; ok {
			t.Errorf("the setting %s is taken", never)
		}
	}
	for section, key := range map[string]string{"session": "permissions", "attention": "sounds"} {
		if _, ok := preferences[section][key]; ok {
			t.Errorf("%s.%s is taken", section, key)
		}
	}
}
