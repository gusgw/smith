package rootd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"smith/internal/box"
	"smith/internal/grants"
	"smith/internal/name"
)

// The owner's standing instructions are given to every agent at every
// start, as they then are: to one that runs OpenCode, at the end of its
// standing context; to one that runs Claude Code, in Matrix or not, where
// Claude Code looks for an organisation's, with the settings that keep it
// from being told not to look. An agent that runs another program has none,
// and without instructions nothing is there.
func TestTheOwnersWordsReachEveryAgentAtEveryStart(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := lookRig(t)
	r.must(t, Request{Op: "new", Agent: "both", Folder: t.TempDir(), Program: &Program{Kind: ClaudeCode, Matrix: true}})
	r.s.Standing = filepath.Join(t.TempDir(), "standing.md")
	agents := []string{"alice", "cc", "both", "job"}
	// given is what each agent's box holds of the owner's words, after a
	// fresh start of each.
	given := func(t *testing.T) map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, a := range agents {
			r.do(t, Request{Op: "stop", Agent: a})
			os.Remove(r.s.BridgePassword(a))
			if resp := r.must(t, Request{Op: "start", Agent: a}); len(resp.Warnings) > 0 {
				t.Errorf("starting %s warned: %q", a, resp.Warnings)
			}
			spec := r.e.running[name.Machine(a)]
			run := filepath.Join(r.s.RunDir, "boxes", a)
			for _, path := range []string{filepath.Join(run, "config", "standing.md"), filepath.Join(spec.Root, box.ClaudeWords)} {
				b, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				_, words, _ := strings.Cut(string(b), "# The owner's standing instructions\n\n")
				out[a] += words
				if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
					t.Errorf("%s has the mode %v", path, fi.Mode())
				}
			}
			// Where a box could be told not to read them, it cannot be.
			if a == "cc" || a == "both" {
				b, err := os.ReadFile(filepath.Join(spec.Root, box.ClaudeManagedFile))
				if err != nil {
					t.Fatal(err)
				}
				var settings struct{ Env map[string]string }
				json.Unmarshal(b, &settings)
				for _, pin := range box.ClaudeKeepsWords {
					k, v, _ := strings.Cut(pin, "=")
					if got, ok := settings.Env[k]; ok != (out[a] != "") || ok && got != v {
						t.Errorf("%s: the setting %s is %q (%v)", a, k, got, ok)
					}
				}
			}
		}
		return out
	}
	for _, text := range []string{"", "Write British English.\n\nNever push to main.\n", "Write briefly."} {
		if text != "" {
			os.WriteFile(r.s.Standing, []byte(text), 0o600)
		}
		want := ""
		if text != "" {
			want = strings.TrimSpace(text) + "\n"
		}
		got := given(t)
		for _, a := range agents {
			if a == "job" && got[a] != "" || a != "job" && got[a] != want {
				t.Errorf("with the words %q, %s was given %q", text, a, got[a])
			}
		}
	}
	if a, _ := r.s.readAgent("alice"); !strings.Contains(r.s.standing(*a), "matrix_reply") {
		t.Error("the owner's words took the place of the program's own")
	}
}

// Instructions that cannot be given stop no agent, but the start says so,
// and why, as a look at it does. A link is not followed, since it may lead
// to a file that an agent can write, or to a secret. Where the machine's own
// folder for Claude Code is granted, it stands in the place of the box's,
// and that is said.
func TestWordsThatCannotBeGivenAreWarnedOf(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	r, _, _ := lookRig(t)
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	os.WriteFile(secret, []byte("not to be given"), 0o600)
	for what, c := range map[string]struct {
		make func(path string)
		says string
	}{
		"a link":        {func(p string) { os.Symlink(secret, p) }, "the file is a link, and only a plain file is read"},
		"a folder":      {func(p string) { os.Mkdir(p, 0o755) }, "it is not a plain file"},
		"too long":      {func(p string) { os.WriteFile(p, []byte(strings.Repeat("word ", 20000)), 0o644) }, "longer than 64 KiB"},
		"not text":      {func(p string) { os.WriteFile(p, []byte{0xff, 0xfe, 'a'}, 0o644) }, "not plain text in UTF-8"},
		"not for us":    {func(p string) { os.WriteFile(p, []byte("x"), 0) }, "permission denied"},
		"nothing in it": {func(p string) { os.WriteFile(p, []byte(" \n"), 0o644) }, ""},
	} {
		r.s.Standing = filepath.Join(dir, strings.ReplaceAll(what, " ", "-"))
		c.make(r.s.Standing)
		for _, a := range []string{"alice", "cc", "job"} {
			r.do(t, Request{Op: "stop", Agent: a})
			os.Remove(r.s.BridgePassword(a))
			look := r.must(t, Request{Op: "start", Agent: a, Look: &Look{}})
			resp := r.must(t, Request{Op: "start", Agent: a})
			if !slices.Equal(look.Warnings, resp.Warnings) {
				t.Errorf("%s, %s: the look warned %q and the start %q", what, a, look.Warnings, resp.Warnings)
			}
			said := strings.Join(resp.Warnings, "\n")
			if a == "job" || c.says == "" {
				if said != "" {
					t.Errorf("%s: starting %s warned %q", what, a, said)
				}
			} else if !strings.Contains(said, "your standing instructions, "+r.s.Standing+", are not given to "+a+": ") || !strings.Contains(said, c.says) {
				t.Errorf("%s: starting %s warned %q", what, a, said)
			}
			b, _ := os.ReadFile(filepath.Join(r.s.RunDir, "boxes", a, "config", "standing.md"))
			if _, err := os.Stat(filepath.Join(r.e.running[name.Machine(a)].Root, box.ClaudeWords)); err == nil || strings.Contains(string(b), "not to be given") {
				t.Errorf("%s: %s was given words all the same", what, a)
			}
		}
	}
	r.s.Standing = filepath.Join(dir, "good")
	os.WriteFile(r.s.Standing, []byte("words"), 0o644)
	a, _ := r.s.readAgent("cc")
	for _, path := range []string{box.ClaudeManaged + ":ro", filepath.Dir(box.ClaudeManaged)} {
		if w := r.s.wordsNotGiven(*a, []grants.Grant{{Kind: "bind", Value: path}}); !strings.Contains(w, "is there in their place") {
			t.Errorf("with %s granted: %q", path, w)
		}
	}
	if w := r.s.wordsNotGiven(*a, nil); w != "" {
		t.Errorf("with nothing in the way: %q", w)
	}
}
