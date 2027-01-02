package cli

import (
	"os"
	"strings"
	"testing"

	"smith/internal/rootd"
)

// The security model promises that where a secret was written by a slip in
// place of the name of its file, the error does not repeat it, and that the
// root service's log holds none. Each of these is such a slip.
func TestCheckMoreMisplacedSecrets(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	token := made(t)
	secrets := map[string]string{"the misplaced token": token}
	edit := func(from, to string) func(*watched) {
		return func(w *watched) {
			now := strings.Replace(read(w.e.Config), from, to, 1)
			if !strings.Contains(now, to) {
				w.t.Fatalf("%q is not in the configuration", from)
			}
			write(w.t, w.e.Config, now)
		}
	}
	model := `name = "default-model"`
	carol := []string{"new", "carol", "--folder", "/usr/share", "--account", "@agent.carol:example.org"}
	for _, c := range []struct {
		name  string
		scene func(*watched)
		args  []string
		root  bool
	}{
		{name: "new --model-token, the token itself", args: append(carol[:len(carol):len(carol)], "--model-token", token)},
		{name: "new --model-token, a look", args: append(carol[:len(carol):len(carol)], "--model-token", token, lookOption)},
		{name: "new --registration-secret, the secret itself", scene: func(w *watched) { w.device = "" }, args: append(carol[:len(carol):len(carol)], "--registration-secret", token)},
		{name: "new --registration-secret, a look", args: append(carol[:len(carol):len(carol)], "--registration-secret", token, lookOption)},
		{name: "import --model-token", scene: func(w *watched) { w.root(rootd.Request{Op: "remove", Agent: "alice"}) },
			args: []string{"import", "ARCHIVE", "--folder", "HOME/new", "--model-token", token, lookOption}},
		{name: "a token that begins with a figure, without quotes", scene: edit(model, model+"\ntoken_file = 7"+token), args: []string{"doctor"}},
		{name: "a token that begins with figures and a dash, without quotes", scene: edit(model, model+"\ntoken_file = 1234-"+token), args: []string{"doctor"}},
		{name: "a token with an underscore, without quotes", scene: edit(model, model+"\ntoken_file = 1_"+token), args: []string{"doctor"}},
		{name: "a token that begins with a t, without quotes", scene: edit(model, model+"\ntoken_file = t"+token), args: []string{"doctor"}},
		{name: "a token on a line of its own", scene: edit(model, model+"\n"+token), args: []string{"doctor"}},
		{name: "a token in single quotes that do not end", scene: edit(model, model+"\ntoken_file = '"+token), args: []string{"doctor"}},
		{name: "a token with a backslash", scene: edit(model, model+"\ntoken_file = \"\\"+token+"\""), args: []string{"doctor"}},
		{name: "a token as a list", scene: edit(model, model+"\ntoken_file = [\""+token+"\"]"), args: []string{"doctor"}},
		{name: "a key in the endpoint's query", scene: edit("https://models.example.org/v1", "https://models.example.org/v1?key="+token), args: []string{"doctor"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			archive := ""
			if c.args[0] == "import" {
				archive = anArchive(t)
			}
			w := newWatched(t, archive)
			said := logged(t)
			w.e.Root = func() bool { return c.root }
			w.e.Get = nil
			if c.scene != nil {
				c.scene(w)
			}
			args := append([]string{}, c.args...)
			for i, a := range args {
				args[i] = strings.Replace(strings.Replace(a, "ARCHIVE", archive, 1), "HOME", w.home, 1)
			}
			code, out := w.run("\n\n\n\n", args...)
			if len(shown(out, secrets)) > 0 {
				t.Errorf("the command repeats it (exit status %d):\n%s", code, out)
			}
			if len(shown(said.String(), secrets)) > 0 {
				t.Errorf("the root service's log repeats it:\n%s", said)
			}
		})
	}
}

// A token that would do as a name, as GitHub's, GitLab's and Hugging Face's
// do, given in place of its file's name, is recorded as a name, and so is
// shown by every command that names the grant, and logged. The security model
// does not say so.
func TestCheckATokenThatWouldDoAsAName(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	w := newWatched(t, "")
	token := "ghp_" + made(t)[:36]
	secrets := map[string]string{"it": token}
	w.root(rootd.Request{Op: "start", Agent: "alice"})
	said := logged(t)
	for _, args := range [][]string{{"grant", "alice", "token", token}, {"grants", "alice"}, {"creds", "alice"}, {"restart", "alice"}, {"revoke", "alice", "token", token}} {
		code, out := w.run("", args...)
		if len(shown(out, secrets)) > 0 {
			t.Errorf("%s (exit status %d) shows it:\n%s", args[0], code, out)
		}
	}
	if len(shown(said.String(), secrets)) > 0 {
		t.Errorf("the root service's log holds it:\n%s", said)
	}
}
