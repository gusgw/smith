package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"smith/internal/box"
	"smith/test/standin"
)

// boxed is the real Claude Code as a box has it, for a test: with the words
// and the settings that the root service writes in /etc/claude-code, in a
// view of /etc that only it has, and with the variables that it is given.
type boxed struct {
	dir, claude string
	before      []string // what goes before Claude Code on its command line
	env         []string
	model       *standin.Server
	address     string
}

const checkWords = "Always mention heliotrope."

func newBoxed(t *testing.T) *boxed {
	t.Helper()
	b := &boxed{claude: claudeCode(t), dir: t.TempDir()}
	etc := filepath.Join(b.dir, "etc", "claude-code")
	os.MkdirAll(etc, 0o755)
	os.WriteFile(filepath.Join(etc, "CLAUDE.md"), []byte("# The owner's standing instructions\n\n"+checkWords+"\n"), 0o644)
	// The folder is made afresh, each entry a link to the machine's own but
	// the one that a box has of root's.
	view := []string{"unshare", "-U", "--map-current-user", "--keep-caps", "-m", "--", "sh", "-c",
		`mkdir -p "$0/was" && mount --rbind /etc "$0/was" && mount -t tmpfs tmpfs /etc && for f in "$0"/was/*; do [ "${f##*/}" = claude-code ] || ln -s "$f" /etc/; done && ` +
			`cp -r "$0/etc/claude-code" /etc/ && chmod -R a-w /etc/claude-code && exec setpriv --inh-caps=-all --ambient-caps=-all "$@"`, b.dir}
	if out, err := exec.Command(view[0], append(view[1:], "true")...).CombinedOutput(); err != nil {
		t.Skipf("no view of /etc of a program's own can be made here: %v %s", err, out)
	}
	pinned := append([]string{"SHELL=/usr/bin/bash", "CLAUDE_CODE_SHELL=/usr/bin/bash", "DISABLE_AUTOUPDATER=1", "DISABLE_UPDATES=1"}, box.ClaudeKeepsWords...)
	settings, err := box.ClaudeSettings(box.ClaudeSecrets(), pinned, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(etc, "managed-settings.json"), settings, 0o644)
	b.model = standin.New("m", standin.Script{Fallback: "Done."})
	l := ordinaryPort(t)
	go http.Serve(l, b.model)
	b.address = "http://" + l.Addr().String()
	seal, apart := apart(t, b.dir)
	b.before = append(view, realRestrict(t, b.dir), "program", "--", seal)
	b.env = append(append(append([]string{}, pinned...), "TERM=xterm-256color", "CLAUDE_CODE_NO_FLICKER=1", "ANTHROPIC_BASE_URL="+b.address, "ANTHROPIC_API_KEY=made-up-key"), apart...)
	return b
}

// turn runs one turn in some folders, cfg being Claude Code's own and work
// the agent's, and returns what the model was sent and what was printed.
func (b *boxed) turn(folders string, options ...string) (sent, out string, err error) {
	for _, d := range []string{"home", "cfg", "work/.claude", "tmp"} {
		os.MkdirAll(filepath.Join(folders, d), 0o700)
	}
	argv := append(append([]string{}, b.before[1:]...), b.claude)
	argv = append(append(argv, box.ClaudeOptions(box.ClaudeSecrets())...), options...)
	cmd := exec.Command(b.before[0], append(argv, "-p", "say hello")...)
	cmd.Dir = filepath.Join(folders, "work")
	cmd.Env = append([]string{"HOME=" + filepath.Join(folders, "home"), "CLAUDE_CONFIG_DIR=" + filepath.Join(folders, "cfg"),
		"ANTHROPIC_CONFIG_DIR=" + filepath.Join(folders, "cfg", "anthropic"),
		"TMPDIR=" + filepath.Join(folders, "tmp"), "CLAUDE_CODE_TMPDIR=" + filepath.Join(folders, "tmp")}, b.env...)
	before := len(b.model.Requests())
	o, err := cmd.CombinedOutput()
	for _, r := range b.model.Requests()[before:] {
		sent += string(r) + "\n"
	}
	return sent, string(o), err
}

// Claude Code keeps each conversation in a file of its own folder, where the
// agent's commands write, and in it the owner's words as they were shown to
// the model beside the file that they came from. A conversation whose lines
// with the words are lost is given them again when it goes on with
// --continue, as an agent's in Matrix does at every start. One in which only
// the words as shown are changed is not: what an agent set on it can do so,
// the guide and the security model say.
func TestCheckAnEditedConversationKeepsTheWords(t *testing.T) {
	b := newBoxed(t)
	for name, edit := range map[string]func(line string) string{
		"not edited": func(l string) string { return l },
		"every line with the words is gone": func(l string) string {
			if strings.Contains(l, checkWords) {
				return ""
			}
			return l
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			if sent, out, err := b.turn(d); err != nil || !strings.Contains(sent, checkWords) {
				t.Fatalf("the first turn has not the words: %v\n%s", err, out)
			}
			files, _ := filepath.Glob(filepath.Join(d, "cfg", "projects", "*", "*.jsonl"))
			if len(files) != 1 {
				t.Fatalf("the conversations are %q", files)
			}
			kept, _ := os.ReadFile(files[0])
			lines := strings.Split(string(kept), "\n")
			for i, l := range lines {
				lines[i] = edit(l)
			}
			os.WriteFile(files[0], []byte(strings.Join(lines, "\n")), 0o600)
			sent, out, err := b.turn(d, "--continue")
			if err != nil || strings.Count(sent, "say hello") < 2 {
				t.Fatalf("the conversation did not go on: %v\n%s", err, out)
			}
			if !strings.Contains(sent, checkWords) {
				at := max(strings.Index(sent, "Codebase and user instructions"), 0)
				t.Errorf("the model is not given the owner's words after a restart; it was sent\n%.700s", sent[at:])
			}
		})
	}
}
