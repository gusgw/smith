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

// OpenCode's terminal interface is not started in, or pointed at, any
// folder but its own: it changes into a folder it is given, and loads as
// plugins whatever is under .opencode/plugins where it runs.
func TestTheTerminalInterfaceRunsInItsOwnFolder(t *testing.T) {
	args := TerminalArgs("41001", "ses_1")
	if strings.Join(args, " ") != "--server http://127.0.0.1:41001 --session ses_1" {
		t.Fatalf("arguments %q", args)
	}
	if got := TerminalArgs("41001", ""); strings.Join(got, " ") != "--server http://127.0.0.1:41001" {
		t.Fatalf("arguments with no session %q", got)
	}
	env := TerminalEnv([]string{"OPENCODE_CONFIG_DIR=/settings/opencode", "PWD=/work", "TERM=dumb",
		"XDG_DATA_HOME=/data", "OPENCODE_PASSWORD=p"}, "/terminal", "/terminal/run", "xterm")
	want := []string{"XDG_DATA_HOME=/data", "OPENCODE_PASSWORD=p", "OPENCODE_CONFIG_DIR=/terminal", "PWD=/terminal/run", "TERM=xterm"}
	if strings.Join(env, " ") != strings.Join(want, " ") {
		t.Fatalf("environment %q", env)
	}
}

// Fields for every request's body go on the model, and the settings stay
// acceptable.
func TestABodyGoesOnTheModel(t *testing.T) {
	b, err := Settings{BaseURL: "http://x/v1", APIKey: "none", Model: "m",
		Body: map[string]any{"provider": map[string]any{"only": []string{"coreweave"}}}}.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckSettings(b); err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Providers map[string]struct {
			Body   any
			Models map[string]map[string]any
		}
	}
	json.Unmarshal(b, &parsed)
	p := parsed.Providers[ProviderID]
	got, _ := json.Marshal(p.Models["m"]["body"])
	if p.Body != nil || string(got) != `{"provider":{"only":["coreweave"]}}` {
		t.Fatalf("settings:\n%s", b)
	}
	if b, _ := (Settings{BaseURL: "http://x/v1", APIKey: "none", Model: "m"}).JSON(); strings.Contains(string(b), "body") {
		t.Fatalf("a body without a pin:\n%s", b)
	}
}
