package opencode

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSettingsUseTheTokenFileAndPassTheirOwnCheck(t *testing.T) {
	b, err := Settings{BaseURL: "https://m.example/v1", TokenFile: "/run/x/model-token", Model: "m",
		Instructions: []string{"/run/x/standing.md"}}.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"apiKey": "{file:/run/x/model-token}"`) || !strings.Contains(string(b), `"/run/x/standing.md"`) {
		t.Fatalf("%s", b)
	}
	if err := CheckSettings(b); err != nil {
		t.Fatal(err)
	}
}

// Settings that enable sharing, remote access, plugins or outside tools are
// refused.
func TestCheckSettingsRefusesRemoteAccess(t *testing.T) {
	good, _ := Settings{BaseURL: "https://m.example/v1", APIKey: "none", Model: "m"}.JSON()
	for name, change := range map[string]func(map[string]any){
		"share":   func(s map[string]any) { s["share"] = "auto" },
		"remote":  func(s map[string]any) { s["remote"] = map[string]any{"enabled": true} },
		"server":  func(s map[string]any) { s["server"] = map[string]any{"hostname": "0.0.0.0"} },
		"plugins": func(s map[string]any) { s["plugins"] = []any{"some-plugin"} },
		"mcp":     func(s map[string]any) { s["mcp"] = map[string]any{"servers": map[string]any{"x": map[string]any{}}} },
		"update":  func(s map[string]any) { s["update"] = "auto" },
	} {
		var s map[string]any
		json.Unmarshal(good, &s)
		change(s)
		b, _ := json.Marshal(s)
		if err := CheckSettings(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
