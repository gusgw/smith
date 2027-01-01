package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"smith/internal/box"
	"smith/test/standin"
)

// An owner whose organisation sends Claude Code settings of its own, as a
// Team or Enterprise plan can, has the same protection as any other: Claude
// Code's own file tools are refused the login. The root service puts that
// rule in /etc/claude-code/managed-settings.json, and Claude Code uses one
// source of managed settings, the organisation's first
// (https://code.claude.com/docs/en/managed-settings, "How Claude Code
// combines managed sources"): with any settings from the organisation, here
// only how long conversations are kept, the file's rules are not applied. So
// the rule is also given on the command line (box.ClaudeOptions), where it
// holds beside the owner's own options. The real Claude Code is run as the
// root service has it run, against a stand-in for its maker that also
// answers as the model, and the model asks for the login by Claude Code's
// own Read tool. Without the option it is handed over, so that this shows
// something.
func TestAnOrganisationsSettingsLeaveTheLoginKept(t *testing.T) {
	claude := claudeCode(t)
	const login = "sk-ant-oat01-made-up-team-login-83c1"
	run := func(t *testing.T, organisation string, options bool) (result, rules string) {
		dir := t.TempDir()
		real := realRestrict(t, dir)
		for _, d := range []string{"home", "cfg", "work", "tmp"} {
			os.Mkdir(filepath.Join(dir, d), 0o700)
		}
		cfg := filepath.Join(dir, "cfg")
		file := filepath.Join(cfg, ".credentials.json")
		os.WriteFile(file, []byte(`{"claudeAiOauth":{"accessToken":"`+login+`","refreshToken":"sk-ant-ort01-made-up","expiresAt":4102444800000,`+
			`"scopes":["user:inference","user:profile","user:sessions:claude_code"],"subscriptionType":"team","rateLimitTier":"default_raven"}}`), 0o600)
		os.WriteFile(filepath.Join(cfg, ".claude.json"), []byte(`{"hasCompletedOnboarding":true}`), 0o600)
		model := standin.New("m", standin.Script{Replies: []standin.Reply{{ToolCalls: []standin.ToolCall{
			{Name: "Read", Arguments: map[string]any{"file_path": file}}}}}, Fallback: "Done."})
		maker := answeringMaker(t, func(host, method, path string, body []byte, auth string) (int, string, string) {
			switch {
			case path == "/api/hello" || path == "/v1/oauth/hello":
				return 200, "application/json", "{}"
			case path == "/api/claude_code/settings" && organisation != "":
				return 200, "application/json", `{"uuid":"33333333-3333-4333-8333-333333333333","checksum":"sha256:0","settings":` + organisation + `}`
			case host == "api.anthropic.com" && path == "/v1/messages":
				rec := httptest.NewRecorder()
				model.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
				return rec.Code, rec.Header().Get("Content-Type"), rec.Body.String()
			}
			return 404, "application/json", "{}"
		})
		seal, settings := sealed(t, dir)
		debug := filepath.Join(dir, "debug.txt")
		// The options after the first are an owner's own, among them more
		// of the same kind, and words that follow at once.
		args := []string{"program", "--", seal, claude}
		if options {
			args = append(args, box.ClaudeOptions([]string{file})...)
		}
		cmd := exec.Command(real, append(args, "hello", "-p", "--allowedTools", "Read", "--disallowedTools", "Bash(rm *)", "--debug-file", debug)...)
		cmd.Dir = filepath.Join(dir, "work")
		cmd.Env = append(append([]string{"HOME=" + filepath.Join(dir, "home"), "TERM=xterm-256color", "CLAUDE_CONFIG_DIR=" + cfg,
			"ANTHROPIC_CONFIG_DIR=" + filepath.Join(cfg, "anthropic"), "CLAUDE_CODE_SHELL=/usr/bin/bash", "SHELL=/usr/bin/bash",
			"TMPDIR=" + filepath.Join(dir, "tmp"), "CLAUDE_CODE_TMPDIR=" + filepath.Join(dir, "tmp")}, maker...), settings...)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "Done.") {
			t.Fatalf("Claude Code did not finish its turn: %v\n%s", err, out)
		}
		if got := toolResults(model); len(got) == 1 {
			result = got[0]
		}
		said, _ := os.ReadFile(debug)
		for _, m := range regexp.MustCompile(`Replacing all deny rules for destination 'policySettings' with (.*)`).FindAllStringSubmatch(string(said), -1) {
			rules = m[1]
		}
		return result, rules
	}
	const organisation = `{"cleanupPeriodDays": 30}`
	if result, rules := run(t, organisation, false); !strings.Contains(result, login) {
		t.Fatalf("without the option the login is not handed over either, so this shows nothing: %.200s (%s)", result, rules)
	}
	for what, settings := range map[string]string{"with an organisation's settings": organisation, "with none": ""} {
		if result, _ := run(t, settings, true); strings.Contains(result, login) || !strings.Contains(result, "denied") && !strings.Contains(result, "permission") {
			t.Errorf("%s, Claude Code's own Read tool answers the model: %.200s", what, result)
		}
	}
}
