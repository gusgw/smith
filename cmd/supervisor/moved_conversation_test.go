package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"smith/test/standin"
)

// asTheGuideSays is the name that the guide gives the folder of an agent's
// conversations, in the step for an agent whose working folder had another
// path in the old launcher: the path, with every character but the ASCII
// letters and digits written as "-".
var asTheGuideSays = regexp.MustCompile(`[^A-Za-z0-9]`)

// Who moves a Claude Code agent as the guide says, and renames the folder of
// its conversations for the working folder's new path, finds them there: the
// real Claude Code goes on with the last. The new path here has an
// underscore, a space and a letter with an accent in it.
func TestAMovedConversationIsFoundWhereTheGuidePutsIt(t *testing.T) {
	claude := claudeCode(t)
	const newPlace = "new_place of été"
	dir := t.TempDir()
	for _, d := range []string{"home", "cfg", "old", newPlace, "tmp"} {
		os.Mkdir(filepath.Join(dir, d), 0o700)
	}
	os.WriteFile(filepath.Join(dir, "cfg", ".claude.json"), []byte(`{"hasCompletedOnboarding":true}`), 0o600)
	model := standin.New("m", standin.Script{Fallback: "Done."})
	l := ordinaryPort(t)
	go http.Serve(l, model)
	seal, apart := apart(t, dir)
	say := func(folder string, args ...string) string {
		cmd := exec.Command(seal, append([]string{claude, "-p"}, args...)...)
		cmd.Dir = filepath.Join(dir, folder)
		cmd.Env = append([]string{"HOME=" + filepath.Join(dir, "home"), "TERM=xterm-256color", "CLAUDE_CONFIG_DIR=" + filepath.Join(dir, "cfg"),
			"TMPDIR=" + filepath.Join(dir, "tmp"), "CLAUDE_CODE_TMPDIR=" + filepath.Join(dir, "tmp"),
			"ANTHROPIC_BASE_URL=http://" + l.Addr().String(), "ANTHROPIC_API_KEY=made-up-key"}, apart...)
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "Done.") {
			t.Fatalf("Claude Code did not finish its turn: %v\n%s", err, out)
		}
		all := model.Requests()
		return string(all[len(all)-1])
	}
	say("old", "the first words of a conversation")

	projects := filepath.Join(dir, "cfg", "projects")
	entries, _ := os.ReadDir(projects)
	if len(entries) != 1 {
		t.Fatalf("Claude Code made %d folders of conversations", len(entries))
	}
	moved := asTheGuideSays.ReplaceAllString(filepath.Join(dir, newPlace), "-")
	if err := os.Rename(filepath.Join(projects, entries[0].Name()), filepath.Join(projects, moved)); err != nil {
		t.Fatal(err)
	}
	if last := say(newPlace, "--continue", "and the second"); !strings.Contains(last, "the first words of a conversation") {
		var now []string
		entries, _ := os.ReadDir(projects)
		for _, e := range entries {
			now = append(now, e.Name())
		}
		t.Errorf("the conversation, moved to %s as the guide says, was not found: Claude Code began another, in\n%s", moved, strings.Join(now, "\n"))
	}
}
