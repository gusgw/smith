package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smith/internal/attach"
	"smith/internal/box"
	"smith/test/standin"
)

// atItsMainScreen starts the real Claude Code in the box's terminal, past
// its first questions, against the stand-in model.
func atItsMainScreen(t *testing.T) *aBox {
	t.Helper()
	claude := claudeCode(t)
	dir := t.TempDir()
	real := realRestrict(t, dir)
	hybrid := filepath.Join(dir, "restrict")
	os.WriteFile(hybrid, []byte("#!/bin/sh\ncase \"$1\" in\nprogram) exec "+real+" \"$@\" ;;\ncheck-program) echo 'the restriction is in force' ;;\nesac\n"), 0o755)
	for _, d := range []string{"home", "cfg", "work", "tmp"} {
		os.Mkdir(filepath.Join(dir, d), 0o700)
	}
	work := filepath.Join(dir, "work")
	b, _ := json.Marshal(map[string]any{"hasCompletedOnboarding": true, "customApiKeyResponses": map[string]any{"approved": []string{"made-up-key"}},
		"projects": map[string]any{work: map[string]any{"hasTrustDialogAccepted": true}}})
	os.WriteFile(filepath.Join(dir, "cfg", ".claude.json"), b, 0o600)
	model := standin.New("m", standin.Script{Fallback: "Done."})
	l := ordinaryPort(t)
	go http.Serve(l, model)
	seal, apart := apart(t, dir)
	spec := box.ProgramSpec{What: "Claude Code, in a test", Path: seal, Args: []string{claude}, Env: append([]string{
		"HOME=" + filepath.Join(dir, "home"), "CLAUDE_CONFIG_DIR=" + filepath.Join(dir, "cfg"), "CLAUDE_CODE_NO_FLICKER=1",
		"TMPDIR=" + filepath.Join(dir, "tmp"), "CLAUDE_CODE_TMPDIR=" + filepath.Join(dir, "tmp"),
		"ANTHROPIC_BASE_URL=http://" + l.Addr().String(), "ANTHROPIC_API_KEY=made-up-key"}, apart...)}
	needsTopFolder(t)
	return startBox(t, work, spec, hybrid, true)
}

// reads takes in what the terminal is sent for a while.
func (r *reader) reads(during time.Duration) {
	for deadline := time.Now().Add(during); time.Now().Before(deadline); {
		r.c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if kind, p, err := attach.ReadFrame(r.c); err == nil && kind == attach.Data {
			r.seen.Write(p)
		}
	}
}

// Ctrl-Z, typed by habit, does not cut the owner off from Claude Code.
// Claude Code answers it by giving up the terminal, saying "Claude Code is
// suspended. Run `fg` to bring it back", and waiting to be continued; but
// the box's terminal has no shell in which to run fg. A terminal that is
// attached afterwards must find a Claude Code that hears what is typed,
// which is tried here with /exit: that ends Claude Code, and the
// supervisor says so and starts it again. Without the Ctrl-Z it does.
func TestCtrlZInClaudeCode(t *testing.T) {
	for _, c := range []struct{ name, typed string }{{"without", ""}, {"with", "\x1a"}} {
		t.Run(c.name, func(t *testing.T) {
			x := atItsMainScreen(t)
			first := attachTo(t, x)
			first.shows("Claude Code v", 60*time.Second)
			first.reads(3 * time.Second)
			if c.typed != "" {
				first.presses(c.typed)
				first.shows("Claude Code is suspended. Run `fg` to bring it back", 20*time.Second)
			}
			first.c.Close()
			time.Sleep(time.Second)

			second := attachTo(t, x)
			second.reads(3 * time.Second)
			second.presses("/exit")
			second.reads(1500 * time.Millisecond)
			second.presses("\r")
			for deadline := time.Now().Add(20 * time.Second); !strings.Contains(x.logs.String(), "the program stopped"); {
				if time.Now().After(deadline) {
					w := words(second.seen.String())
					t.Fatalf("Claude Code heard nothing of what the next terminal typed; that terminal was shown, at its end:\n%s\nand the supervisor said:\n%s",
						w[max(0, len(w)-200):], x.logs.String())
				}
				second.reads(300 * time.Millisecond)
			}
		})
	}
}
