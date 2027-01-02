package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"smith/internal/box"
	"smith/test/standin"
)

// redirected returns what goes before a program on its command line so that
// it finds one file where it looks for another, in a folder of the system's
// that a test cannot write in. strace follows the program, and wherever it
// is about to open or look at the one path, puts the other in its place;
// the program itself is as its maker made it.
func redirected(t *testing.T, dir, from, to string) []string {
	t.Helper()
	strace, err := exec.LookPath("strace")
	if err != nil {
		t.Skip("strace is not here, which puts a file where the real Claude Code looks for its owner's words")
	}
	argv := []string{strace, "-f", "--seccomp-bpf", "-o", filepath.Join(dir, "trace"), "-P", from,
		"-e", "trace=openat,statx", "-e", "inject=openat,statx:poke_enter=@arg2=" + fmt.Sprintf("%x", to+"\x00")}
	if out, err := exec.Command(argv[0], append(argv[1:], "true")...).CombinedOutput(); err != nil {
		t.Skipf("strace cannot follow a program here, or is older than what this test asks of it: %v %s", err, out)
	}
	return argv
}

// The owner's standing instructions reach the model of a Claude Code agent
// at every start, before anything else that the owner says, and nothing
// that the agent can write keeps them from it. The real Claude Code is run
// with the words in the file that the root service writes in the box's
// root folder, and with the settings that it writes beside them; the
// stand-in model shows what it was sent. Each of three variables in the
// settings that an agent's commands can write, the folder's own or Claude
// Code's, has Claude Code pass over the file, which is shown too, so that
// the box's settings are seen to matter; a list of files to leave out does
// nothing to this one. A conversation that goes on after a restart is given
// the words as they then are: release 2.1.352 keeps what it began with, and
// says after it that the file was read again and replaces the earlier copy.
func TestTheOwnersWordsReachClaudeCode(t *testing.T) {
	claude := claudeCode(t)
	dir := t.TempDir()
	real := realRestrict(t, dir)
	words := filepath.Join(dir, "words")
	into := redirected(t, dir, box.ClaudeWords, words)
	model := standin.New("m", standin.Script{Fallback: "Done."})
	l := ordinaryPort(t)
	go http.Serve(l, model)
	seal, apart := apart(t, dir)
	settings, err := box.ClaudeSettings(nil, box.ClaudeKeepsWords, nil)
	if err != nil {
		t.Fatal(err)
	}
	given := filepath.Join(dir, "managed-settings.json")
	os.WriteFile(given, settings, 0o644)

	// turn runs Claude Code for one turn in some folders and returns what
	// its model was sent, its settings and its environment being those of the
	// box or not.
	turn := func(t *testing.T, folders, own, project string, boxs bool, options ...string) string {
		t.Helper()
		for _, d := range []string{"home", "cfg", "work/.claude", "tmp"} {
			os.MkdirAll(filepath.Join(folders, d), 0o700)
		}
		os.WriteFile(filepath.Join(folders, "cfg", "settings.json"), []byte(own), 0o600)
		os.WriteFile(filepath.Join(folders, "work", ".claude", "settings.json"), []byte(project), 0o600)
		args := append(append([]string{}, into[1:]...), real, "program", "--", seal, claude)
		if boxs {
			// As in the other tests, the box's settings are given on the
			// command line, where they outrank all but those of the system.
			args = append(args, "--settings", given)
		}
		cmd := exec.Command(into[0], append(append(args, options...), "-p", "say hello")...)
		cmd.Dir = filepath.Join(folders, "work")
		cmd.Env = append([]string{"HOME=" + filepath.Join(folders, "home"), "TERM=xterm-256color", "CLAUDE_CONFIG_DIR=" + filepath.Join(folders, "cfg"),
			"ANTHROPIC_CONFIG_DIR=" + filepath.Join(folders, "cfg", "anthropic"), "CLAUDE_CODE_SHELL=/usr/bin/bash", "SHELL=/usr/bin/bash",
			"TMPDIR=" + filepath.Join(folders, "tmp"), "CLAUDE_CODE_TMPDIR=" + filepath.Join(folders, "tmp"),
			"ANTHROPIC_BASE_URL=http://" + l.Addr().String(), "ANTHROPIC_API_KEY=made-up-key"}, apart...)
		if boxs {
			cmd.Env = append(cmd.Env, box.ClaudeKeepsWords...)
		}
		before := len(model.Requests())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "Done.") {
			t.Fatalf("Claude Code did not finish its turn: %v\n%s", err, out)
		}
		requests := model.Requests()[before:]
		if len(requests) == 0 {
			t.Fatal("the model was asked nothing")
		}
		return string(requests[len(requests)-1])
	}
	const first, second = "Always mention heliotrope.", "Always mention vermilion."
	write := func(text string) {
		if err := os.WriteFile(words, []byte("# The owner's standing instructions\n\n"+text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(first)
	off := func(names ...string) string {
		var all []string
		for _, n := range names {
			all = append(all, fmt.Sprintf("%q: \"1\"", n))
		}
		return `{"env": {` + strings.Join(all, ", ") + `}, "claudeMdExcludes": ["**/CLAUDE.md", "/etc/**"]}`
	}
	// Named here and not read from the box's settings, which might leave one
	// out.
	names := []string{"CLAUDE_CODE_DISABLE_CLAUDE_MDS", "CLAUDE_CODE_SIMPLE", "CLAUDE_CODE_SAFE_MODE"}
	for _, n := range names {
		t.Run("without the box's settings, "+n, func(t *testing.T) {
			if sent := turn(t, t.TempDir(), off(n), "{}", false); strings.Contains(sent, first) {
				t.Errorf("Claude Code reads the words though %s is set: the box need not set it", n)
			}
		})
	}
	t.Run("with the box's settings", func(t *testing.T) {
		for what, where := range map[string][2]string{"its own settings": {off(names...), "{}"}, "the folder's settings": {"{}", off(names...)}, "none": {"{}", "{}"}} {
			sent := turn(t, t.TempDir(), where[0], where[1], true)
			at, asked := strings.Index(sent, first), strings.Index(sent, "say hello")
			if at < 0 || asked < at {
				t.Errorf("with every switch set in %s, the words are at %d of what the model was sent and the owner's message at %d", what, at, asked)
			}
		}
	})
	t.Run("with settings of an organisation's", func(t *testing.T) {
		// They come from Claude Code's maker, and stand in the place of those
		// of the box's file; the words lie beside that file all the same.
		folders := t.TempDir()
		for _, d := range []string{"home", "cfg", "work", "tmp"} {
			os.MkdirAll(filepath.Join(folders, d), 0o700)
		}
		cfg := filepath.Join(folders, "cfg")
		os.WriteFile(filepath.Join(cfg, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-made-up","refreshToken":"sk-ant-ort01-made-up","expiresAt":4102444800000,`+
			`"scopes":["user:inference","user:profile","user:sessions:claude_code"],"subscriptionType":"team","rateLimitTier":"default_raven"}}`), 0o600)
		os.WriteFile(filepath.Join(cfg, ".claude.json"), []byte(`{"hasCompletedOnboarding":true}`), 0o600)
		asked := false
		maker := answeringMaker(t, func(host, method, path string, body []byte, auth string) (int, string, string) {
			switch {
			case path == "/api/hello" || path == "/v1/oauth/hello":
				return 200, "application/json", "{}"
			case path == "/api/claude_code/settings":
				asked = true
				return 200, "application/json", `{"uuid":"33333333-3333-4333-8333-333333333333","checksum":"sha256:0","settings":{"cleanupPeriodDays": 30}}`
			case host == "api.anthropic.com" && path == "/v1/messages":
				rec := httptest.NewRecorder()
				model.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
				return rec.Code, rec.Header().Get("Content-Type"), rec.Body.String()
			}
			return 404, "application/json", "{}"
		})
		seal, kept := sealed(t, folders)
		cmd := exec.Command(into[0], append(append([]string{}, into[1:]...), real, "program", "--", seal, claude, "-p", "say hello")...)
		cmd.Dir = filepath.Join(folders, "work")
		cmd.Env = append(append([]string{"HOME=" + filepath.Join(folders, "home"), "TERM=xterm-256color", "CLAUDE_CONFIG_DIR=" + cfg,
			"ANTHROPIC_CONFIG_DIR=" + filepath.Join(cfg, "anthropic"), "CLAUDE_CODE_SHELL=/usr/bin/bash", "SHELL=/usr/bin/bash",
			"TMPDIR=" + filepath.Join(folders, "tmp"), "CLAUDE_CODE_TMPDIR=" + filepath.Join(folders, "tmp")}, maker...), append(kept, box.ClaudeKeepsWords...)...)
		before := len(model.Requests())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "Done.") {
			t.Fatalf("Claude Code did not finish its turn: %v\n%s", err, out)
		}
		requests := model.Requests()[before:]
		if len(requests) == 0 || !strings.Contains(string(requests[len(requests)-1]), first) {
			t.Errorf("with an organisation's settings the words do not reach the model, in %d requests", len(requests))
		}
		if !asked {
			t.Error("Claude Code did not ask for an organisation's settings, so this shows nothing")
		}
	})
	t.Run("a file that the words name after an @", func(t *testing.T) {
		// As the page on the configuration says of a file in the working
		// folder, so that an owner knows whose words they then are.
		folders := t.TempDir()
		note := filepath.Join(folders, "work", "note.md")
		os.MkdirAll(filepath.Dir(note), 0o700)
		other := filepath.Join(folders, "work", "other.md")
		os.WriteFile(note, []byte("The words of another file.\n"), 0o644)
		os.WriteFile(other, []byte("Not these words.\n"), 0o644)
		write(first + " Write to @you:example.org. See @" + note + " too, but not `@" + other + "`.")
		if sent := turn(t, folders, "{}", "{}", true); !strings.Contains(sent, "The words of another file.") ||
			!strings.Contains(sent, "@you:example.org") || strings.Contains(sent, "Not these words.") {
			t.Errorf("Claude Code no longer reads a file named so, and the page on the configuration is to say so; the model was sent\n%s", sent)
		}
		write(first)
	})
	t.Run("a conversation that goes on", func(t *testing.T) {
		folders := t.TempDir()
		if sent := turn(t, folders, "{}", "{}", true); !strings.Contains(sent, first) {
			t.Error("the first start has not the words")
		}
		write(second)
		sent := turn(t, folders, "{}", "{}", true, "--continue")
		if strings.Count(sent, "say hello") < 2 {
			t.Fatalf("the conversation did not go on:\n%s", sent)
		}
		if at := strings.Index(sent, second); at < 0 || at < strings.LastIndex(sent, first) || at > strings.LastIndex(sent, "say hello") {
			t.Errorf("after a restart the new words do not come after the old and before the owner's message:\n%s", sent)
		}
	})
}
