package opencode

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Settings are the OpenCode settings written for a box. The file is
// mounted read-only and project settings are switched off (see Env), so the
// agent cannot change them. They name one OpenAI-compatible model
// endpoint, and turn off sharing, updates, plugins and outside tool
// servers. They also turn off what would have OpenCode run programs of
// its own on the agent's files, outside the restriction on the agent's
// commands: undo snapshots, which run git into OpenCode's own folder,
// formatters and language servers.
type Settings struct {
	BaseURL string // the endpoint, ending in /v1
	APIKey  string // "none" if the endpoint needs no key; ignored if TokenFile is set
	// TokenFile is the model token's path inside the box. OpenCode reads it
	// with its {file:...} substitution, so the token is never written into
	// the settings.
	TokenFile string
	Model     string // the model's name at the endpoint
	// Instructions are files OpenCode loads at the start of every session:
	// the standing context.
	Instructions []string
	// Shell is the shell OpenCode runs commands with, if not the bash it
	// finds first.
	Shell string
	// Body holds fields OpenCode adds to the body of every request for the
	// model, such as a pin to particular hosts behind a router.
	Body map[string]any
}

// ProviderID is the name the settings give the endpoint; OpenCode refers to
// the model as ProviderID + "/" + Model.
const ProviderID = "endpoint"

// JSON returns the settings file.
func (s Settings) JSON() ([]byte, error) {
	key := s.APIKey
	if s.TokenFile != "" {
		key = "{file:" + s.TokenFile + "}"
	}
	model := map[string]any{"name": s.Model}
	if len(s.Body) > 0 {
		model["body"] = s.Body
	}
	settings := map[string]any{
		"providers": map[string]any{
			ProviderID: map[string]any{
				"name":     "Model endpoint",
				"package":  "@opencode/ai/providers/openai-compatible",
				"settings": map[string]any{"baseURL": s.BaseURL, "apiKey": key},
				"models":   map[string]any{s.Model: model},
			},
		},
		"model":     ProviderID + "/" + s.Model,
		"update":    "disable",
		"share":     "disabled",
		"plugins":   []any{},
		"mcp":       map[string]any{"servers": map[string]any{}},
		"snapshots": false,
		"formatter": false,
		"lsp":       false,
	}
	if s.Shell != "" {
		settings["shell"] = s.Shell
	}
	if len(s.Instructions) > 0 {
		settings["instructions"] = s.Instructions
	}
	return json.MarshalIndent(settings, "", "  ")
}

// CheckSettings refuses settings that would let anyone reach OpenCode
// except through the bridge: sharing, updates, plugins or outside tool
// servers switched on, or any remote-access setting; and settings that
// would have OpenCode run programs of its own on the agent's files. The
// root service checks the settings at every start.
func CheckSettings(b []byte) error {
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("the settings are not JSON: %w", err)
	}
	var problems []string
	for _, key := range []string{"server", "remote", "tunnel", "pairing", "pair", "web"} {
		if _, ok := s[key]; ok {
			problems = append(problems, fmt.Sprintf("the setting %q would allow remote access", key))
		}
	}
	if s["share"] != "disabled" {
		problems = append(problems, "share must be \"disabled\"")
	}
	if s["update"] != "disable" {
		problems = append(problems, "update must be \"disable\"")
	}
	if p, ok := s["plugins"].([]any); !ok || len(p) > 0 {
		problems = append(problems, "plugins must be an empty list")
	}
	if m, ok := s["mcp"].(map[string]any); !ok {
		problems = append(problems, "mcp must say there are no servers")
	} else if servers, ok := m["servers"].(map[string]any); !ok || len(servers) > 0 {
		problems = append(problems, "mcp must have no servers; the bridge's tool connection is the only one")
	}
	for _, key := range []string{"snapshots", "formatter", "lsp"} {
		if s[key] != false {
			problems = append(problems, key+" must be false")
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("refusing the agent's OpenCode settings: %s", strings.Join(problems, "; "))
	}
	return nil
}

// Env is the environment OpenCode needs besides its password and folders:
// it ignores settings in the work folder, which the agent can write, and
// it neither updates itself nor fetches the public model list.
func Env() []string {
	return []string{
		"OPENCODE_DISABLE_PROJECT_CONFIG=1",
		"OPENCODE_DISABLE_AUTOUPDATE=1",
		"OPENCODE_DISABLE_MODELS_FETCH=1",
	}
}

// TerminalArgs are the arguments that run OpenCode's terminal interface on
// an agent's server and session. No folder is named: OpenCode changes into
// a folder it is given, and its interface loads as plugins whatever it
// finds under .opencode/plugins in the folder it runs in.
func TerminalArgs(port, session string) []string {
	args := []string{"--server", "http://127.0.0.1:" + port}
	if session != "" {
		args = append(args, "--session", session)
	}
	return args
}

// TerminalEnv is the environment of OpenCode's terminal interface. Its
// settings folder is settings, a folder of its own that the agent cannot
// write, so that it keeps its preferences there and not in OpenCode's own
// settings, which nothing in the box can change. It runs in runsIn.
func TerminalEnv(env []string, settings, runsIn, term string) []string {
	out := make([]string, 0, len(env)+3)
	for _, e := range env {
		switch k, _, _ := strings.Cut(e, "="); k {
		case "OPENCODE_CONFIG_DIR", "PWD", "TERM":
		default:
			out = append(out, e)
		}
	}
	return append(out, "OPENCODE_CONFIG_DIR="+settings, "PWD="+runsIn, "TERM="+term)
}
