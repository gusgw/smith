package cli

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"smith/internal/config"
	grantrec "smith/internal/grants"
	"smith/internal/name"
	"smith/internal/rootd"
)

// made makes up a secret, which no command can print by chance: even a few
// of its characters together are in nothing else.
func made(t *testing.T) string {
	t.Helper()
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"
	b := make([]byte, 40)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b)
}

// partOf is how much of a secret together counts as a part of it.
const partOf = 8

// shown returns each secret of which a part is in some text, by its name.
func shown(text string, secrets map[string]string) []string {
	var out []string
	for what, secret := range secrets {
		for i := 0; i+partOf <= len(secret); i++ {
			if strings.Contains(text, secret[i:i+partOf]) {
				out = append(out, what)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// kindsWithASecret are the grants that lead to a secret, and how the test
// makes each; the others lead to none.
var kindsWithASecret = []string{"token", "env", "aws", "gcp", "gh", "glab", "ssh-key", "sign", "claude-login"}
var kindsWithout = []string{"bind", "hide", "room", "shared-room", "allow", "memory", "cpus", "gpu", "wayland", "perf"}

// giveSecrets gives the agents of a machine every kind of grant that leads
// to a secret, puts a secret everywhere that the program keeps or reads
// one, and returns them all, by names that can be shown.
func giveSecrets(w *watched) map[string]string {
	t := w.t
	t.Helper()
	all := map[string]string{}
	secret := func(what string) string { all[what] = made(t); return all[what] }
	private := func(path, text string) {
		t.Helper()
		write(t, path, text)
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	own := filepath.Join(w.home, ".config", name.Name)
	private(filepath.Join(own, "tokens", "forge"), secret("the token forge"))
	private(filepath.Join(own, "tokens", "search-api"), secret("the token search-api")+"\n")
	private(filepath.Join(own, "gcp", "deploy.json"), fmt.Sprintf(`{"type": "service_account", "private_key_id": "1", "private_key": "-----BEGIN PRIVATE KEY-----\n%s\n-----END PRIVATE KEY-----\n"}`, secret("the gcp key")))
	private(filepath.Join(own, "registration-secret"), "registration_shared_secret: \""+secret("the registration secret")+"\"\n")
	private(filepath.Join(w.home, ".aws", "credentials"), fmt.Sprintf("[work]\naws_access_key_id = AKIA\naws_secret_access_key = %s\naws_session_token = %s\n", secret("the aws key"), secret("the aws session")))
	private(filepath.Join(w.home, ".config", "gh", "hosts.yml"), "github.com:\n    oauth_token: "+secret("the gh login")+"\n")
	private(filepath.Join(w.home, ".config", "glab-cli", "config.yml"), "hosts:\n    gitlab.com:\n        token: "+secret("the glab login")+"\n")
	private(filepath.Join(w.home, ".ssh", "id_ed25519-code"), "-----BEGIN OPENSSH PRIVATE KEY-----\n"+secret("the ssh key")+"\n")
	private(filepath.Join(w.folder, ".env"), "API_KEY="+secret("the hidden file")+"\n")
	private(w.record("cc", "claude", ".credentials.json"), `{"claudeAiOauth": {"accessToken": "`+secret("Claude Code's login")+`"}}`)
	private(w.record("cc", "claude", ".claude.json"), `{"primaryApiKey": "`+secret("Claude Code's key")+`"}`)
	private(filepath.Join(w.service.TokensDir, "alice"), secret("the model's token"))
	private(filepath.Join(w.scratch, "default-token"), secret("the installation's model token"))
	private(filepath.Join(w.scratch, "speech-token"), secret("the speech service's token"))
	w.service.Config.Model.TokenFile = filepath.Join(w.scratch, "default-token")
	w.service.Config.Speech.Endpoint, w.service.Config.Speech.Model = "https://speech.example.org/v1", "whisper"
	w.service.Config.Speech.TokenFile = filepath.Join(w.scratch, "speech-token")
	private(filepath.Join(w.scratch, "judge-token"), secret("the judge's key"))
	w.service.Config.Judge = config.Judge{Endpoint: "https://judge.example.org/v1", Model: "judge-model", TokenFile: filepath.Join(w.scratch, "judge-token")}
	w.root(rootd.Request{Op: "judge", Agent: "alice", Value: rootd.JudgeRecord})
	// The agents start as they do on a real machine, with a password for
	// OpenCode, a signing key and a file of variables made by the root
	// service.
	w.service.Command = nil
	w.service.Supervisor, w.service.Restrict = "/usr/bin/true", "/usr/bin/true"
	record := w.record("alice", "agent.json")
	write(t, record, strings.Replace(read(record), `"port"`, `"model_token": "alice", "port"`, 1))
	os.RemoveAll(w.record("alice", "signing-key"))
	for _, g := range [][2]string{{"env", "API=token:forge"}, {"aws", "work"}, {"gcp", "deploy"}, {"gh", "true"}, {"glab", "true"}, {"sign", "yes"}} {
		w.root(rootd.Request{Op: "grant", Agent: "alice", Kind: g[0], Value: g[1]})
	}
	w.root(rootd.Request{Op: "start", Agent: "alice"})
	given := strings.Join(slices.Concat(w.root(rootd.Request{Op: "grants", Agent: "alice"}).Grants, w.root(rootd.Request{Op: "grants", Agent: "cc"}).Grants), "\n")
	for _, kind := range kindsWithASecret {
		if !strings.Contains("\n"+given, "\n"+kind+"=") {
			t.Fatalf("no agent holds a grant of the kind %s:\n%s", kind, given)
		}
	}
	for what, path := range map[string]string{
		"OpenCode's password":          w.service.BridgePassword("alice"),
		"the key holder's passphrase":  w.record("alice", "passphrase"),
		"the agent's own signing key":  w.record("alice", "signing-key", "signing-key"),
		"the judge's copy of its key":  w.record("alice", "judge-token"),
		"the secrets for the bridge":   w.record("alice", "leak-check"),
		"the variables in the box":     filepath.Join(w.service.RunDir, "boxes", "alice", "secrets", "env"),
		"the model's token in the box": filepath.Join(w.service.RunDir, "boxes", "alice", "secrets", "model-token"),
	} {
		b, err := os.ReadFile(path)
		if err != nil || len(b) < partOf {
			t.Fatalf("%s: %q %v", what, b, err)
		}
		if what != "the secrets for the bridge" && what != "the variables in the box" {
			all[what] = strings.TrimSpace(string(b))
		} else if len(shown(string(b), all)) == 0 {
			t.Fatalf("%s holds no secret that was granted", what)
		}
	}
	w.root(rootd.Request{Op: "stop", Agent: "alice"})
	os.Remove(w.service.BridgePassword("alice"))
	return all
}

// logged collects what the root service logs, which is another way out.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

// No command prints a secret, whole or in part: not in what it says, nor in
// its errors, nor with the option that only looks, and the root service
// logs none either. The agents hold every kind of grant that leads to a
// secret, and every command there is is run, each in both its forms.
func TestNoCommandPrintsASecret(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	for _, kind := range grantrec.Kinds {
		if slices.Contains(kindsWithASecret, kind) == slices.Contains(kindsWithout, kind) {
			t.Errorf("does a grant of the kind %s lead to a secret? This test must know", kind)
		}
	}
	archive := anArchive(t)
	all := lookedAt()
	for _, cmd := range commandsRun(t) {
		if len(all[cmd]) == 0 {
			t.Errorf("the command %s is not run here", cmd)
		}
		for _, c := range all[cmd] {
			t.Run(strings.ReplaceAll(strings.Join(c.args, " "), "/", "_"), func(t *testing.T) {
				w := newWatched(t, archive)
				secrets := giveSecrets(w)
				said := logged(t)
				if c.scene != nil {
					c.scene(w)
				}
				w.e.Root = func() bool { return c.root }
				args := slices.Clone(c.args)
				for i, a := range args {
					args[i] = strings.Replace(strings.Replace(a, "ARCHIVE", archive, 1), "CONFIG", filepath.Join(w.home, ".config", name.Name), 1)
				}
				plain := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == lookOption })
				w.password, w.recovery = made(t), made(t)
				w.typed = []string{w.password, w.recovery}
				secrets["the account's password"] = w.password
				if secrets["the recovery key"] = w.recovery; cmd == "new" && plain[1] != "alice" {
					w.device = "" // the new agent's, which has none yet
				}
				forms := [][]string{append([]string{lookOption}, plain...), plain}
				if cmd == "verify" {
					forms = forms[:1] // emoji are compared with a stand-in elsewhere
				}
				for _, form := range forms {
					if cmd == "new" && form[0] != lookOption {
						delete(secrets, "the recovery key") // the one exception: see the next test but one
					}
					code, out := w.run("y\ny\nyes\n", form...)
					if got := shown(out, secrets); len(got) > 0 {
						t.Errorf("%q printed %q:\n%s", form, got, out)
					}
					if testing.Verbose() {
						t.Logf("exit status %d\n%s", code, out)
					}
				}
				if got := shown(said.String(), secrets); len(got) > 0 {
					t.Errorf("the root service logged %q:\n%s", got, said)
				}
			})
		}
	}
}

// A secret put where it does not belong, by a slip, is not repeated by the
// error that says so: a token given to grant, or written in a bundle, a
// profile or the configuration, in place of the name of its file; a file of
// secrets given in place of a profile; or a password in an address.
func TestAnErrorDoesNotRepeatAMisplacedSecret(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	token := made(t)
	secrets := map[string]string{"the misplaced token": token}
	inConfig := func(from, to string) func(*watched) {
		return func(w *watched) {
			write(w.t, w.e.Config, strings.Replace(read(w.e.Config), from, to, 1))
			if !strings.Contains(read(w.e.Config), token) {
				w.t.Fatal("the configuration does not hold the token")
			}
		}
	}
	inFile := func(name, text string) func(*watched) {
		return func(w *watched) { write(w.t, filepath.Join(w.home, name), text) }
	}
	bundles := filepath.Join(".config", name.Name, "bundles")
	model := `name = "default-model"`
	for _, c := range []struct {
		name  string
		scene func(*watched)
		args  []string
		root  bool
		says  string
	}{
		{name: "a variable's value", args: []string{"grant", "alice", "env", "API=" + token}, says: "env takes VAR=token:NAME"},
		{name: "a token's value", args: []string{"grant", "alice", "token", token + "/+="}, says: "not a name for token"},
		{name: "a token for gh", args: []string{"grant", "alice", "gh", token}, says: "gh takes the value true"},
		{name: "a token for the login", args: []string{"grant", "cc", "claude-login", token}, says: "claude-login takes the value true"},
		{name: "a token for a kind", args: []string{"grant", "alice", token, "x"}, says: "the kinds are"},
		{name: "a token taken away", args: []string{"revoke", "alice", "env", "API=" + token}, says: "env takes VAR=token:NAME"},
		{name: "a variable's value in a bundle", scene: inFile(filepath.Join(bundles, "slip"), "token=forge\nenv=API="+token+"\n"), args: []string{"grant", "alice", "bundle", "slip"}, says: "bundle slip, line 2: "},
		{name: "a variable's value in a profile", scene: inFile("slip", "# a slip\n\nenv=API="+token+"\n"), args: []string{"profile", "alice", "HOME/slip"}, says: "slip, line 3: "},
		{name: "a token's file for a profile", scene: inFile("slip", token), args: []string{"profile", "alice", "HOME/slip"}, says: "each line is KIND=VALUE"},
		{name: "a token's file with a sign in it for a profile", scene: inFile("slip", token+"=="), args: []string{"profile", "alice", "HOME/slip"}, says: "the kinds are"},
		{name: "a file of logins for a profile", scene: inFile("slip", "[work]\naws_secret_access_key = "+token), args: []string{"profile", "alice", "HOME/slip"}, says: "line 1: "},
		{name: "the model's token in the configuration", scene: inConfig(model, model+"\ntoken_file = \""+token+"\""), args: []string{"doctor"}, says: "model.token_file is not an absolute path"},
		{name: "the same, making an agent", scene: inConfig(model, model+"\ntoken_file = \""+token+"\""), args: []string{"new", "carol", "--folder", "/usr/share"}, says: "model.token_file is not an absolute path"},
		{name: "the token without its quotes", scene: inConfig(model, model+"\ntoken_file = "+token), args: []string{"doctor"}, says: "is not in order"},
		{name: "the speech service's token", scene: inConfig("[opencode]", "[speech]\nendpoint = \"https://s.example.org/v1\"\nmodel = \"m\"\ntoken_file = \""+token+"\"\n[opencode]"), args: []string{"doctor"}, says: "speech.token_file is not an absolute path"},
		{name: "a password in the homeserver's address", scene: inConfig("https://matrix", "https://me:"+token+"@matrix"), args: []string{"doctor"}, says: "the homeserver"},
		{name: "a key for a name in the endpoint's address", scene: inConfig("https://models", "https://"+token+"@models"), args: []string{"doctor"}, says: "the model endpoint"},
		{name: "a password in an address that is not one", scene: inConfig("https://matrix", "ftp://me:"+token+"@matrix"), args: []string{"doctor"}, says: "is not an http or https address"},
		{name: "an address with a password, in set-up", scene: inConfig("https://matrix", "https://me:"+token+"@matrix"), args: []string{"setup", lookOption}, root: true, says: "homeserver = "},
		{name: "an address with a password, in an import", scene: func(w *watched) {
			inConfig("https://models", "https://me:"+token+"@models")(w)
			w.root(rootd.Request{Op: "remove", Agent: "alice"})
		}, args: []string{"import", "ARCHIVE", "--folder", "HOME/new", lookOption}, says: "at this installation's endpoint"},
		{name: "the token given to set-up for its file", args: []string{"setup", "--endpoint", "https://models.example.org/v1", "--token-file", token}, root: true, says: "never the token itself"},
		{name: "the token given to set-up's question", args: []string{"setup"}, root: true, says: "never the token itself"},
		{name: "a registration secret's file that is none", scene: inFile("slip", "one: "+token+"\ntwo: "+token), args: []string{"new", "carol", "--folder", "/usr/share", "--account", "@agent.carol:example.org", "--registration-secret", "HOME/slip", lookOption}, says: "holds neither a secret alone"},
		{name: "a login of aws's that is not one", scene: inFile(".aws/credentials", "[work\naws_secret_access_key = "+token), args: []string{"grant", "alice", "aws", "work"}, says: "Done"},
	} {
		t.Run(c.name, func(t *testing.T) {
			archive := ""
			if slices.Contains(c.args, "ARCHIVE") {
				archive = anArchive(t)
			}
			w := newWatched(t, archive)
			w.root(rootd.Request{Op: "start", Agent: "alice"})
			said := logged(t)
			w.e.Root = func() bool { return c.root }
			w.e.Get = nil // the real one, whose errors name the address
			if c.scene != nil {
				if c.args[0] == "import" {
					w.root(rootd.Request{Op: "stop", Agent: "alice"})
				}
				c.scene(w)
			}
			args := slices.Clone(c.args)
			for i, a := range args {
				args[i] = strings.Replace(strings.Replace(a, "ARCHIVE", archive, 1), "HOME", w.home, 1)
			}
			before := read(w.e.Config)
			_, out := w.run("\n\n\n\n"+token+"\n", args...)
			if got := shown(out+said.String(), secrets); len(got) > 0 {
				t.Errorf("%q repeats the token:\n%s\nor the root service's log does:\n%s", c.name, out, said)
			}
			if !strings.Contains(strings.Join(strings.Fields(out), " "), c.says) {
				t.Errorf("it does not say %q:\n%s", c.says, out)
			}
			if c.args[0] == "setup" && read(w.e.Config) != before {
				t.Errorf("set-up wrote the configuration:\n%s", read(w.e.Config))
			}
			if code, out := w.run("", "logs", "alice"); len(shown(out, secrets)) > 0 {
				t.Errorf("logs: %d %s", code, out)
			}
		})
	}
}

// The one exception: making an agent shows the password that it chose and
// the recovery key, each once, for the owner to keep. Nothing else secret
// is printed meanwhile, the registration secret and what the homeserver
// gave among it; and a password that the owner typed is never shown.
func TestOnlyNewShowsAPasswordAndARecoveryKeyOnce(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("agents are made as the owner, not root")
	}
	access, registration := made(t), made(t)
	var given struct{ Password, Mac string }
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/_synapse/admin/v1/register":
			rw.Write([]byte("{}"))
		case r.Method == http.MethodGet:
			rw.Write([]byte(`{"nonce":"n"}`))
		default:
			json.NewDecoder(r.Body).Decode(&given)
			fmt.Fprintf(rw, `{"user_id":"@agent.carol:example.org","access_token":"%s"}`, access)
		}
	}))
	defer srv.Close()
	for _, makes := range []bool{true, false} {
		w := newWatched(t, "")
		w.device, w.password, w.recovery = "", made(t), made(t)
		http.DefaultTransport.(*spy).let = srv.Client().Transport
		said := logged(t)
		write(t, w.e.Config, strings.Replace(read(w.e.Config), "https://matrix.example.org", srv.URL, 1))
		secrets := map[string]string{"the registration secret": registration, "the access token": access}
		args := []string{"new", "carol", "--folder", "/usr/share", "--account", "@agent.carol:example.org"}
		if makes {
			file := filepath.Join(w.home, "registration-secret")
			write(t, file, registration)
			os.Chmod(file, 0o600)
			args = append(args, "--registration-secret", file)
			w.newPassword = true
		} else {
			w.typed = []string{w.password}
			secrets["the password that was typed"] = w.password
		}
		code, out := w.run("y\n", args...)
		if code != 0 {
			t.Fatalf("new failed:\n%s", out)
		}
		if n := strings.Count(out, w.recovery); n != 1 {
			t.Errorf("the recovery key was shown %d times:\n%s", n, out)
		}
		if n := strings.Count(out, given.Password); makes && (len(given.Password) != 32 || n != 1) {
			t.Errorf("the password %q was shown %d times:\n%s", given.Password, n, out)
		}
		secrets["the proof of the registration secret"] = given.Mac
		if got := shown(out+said.String(), secrets); len(got) > 0 {
			t.Errorf("new printed %q:\n%s", got, out)
		}
		secrets["the recovery key"], secrets["the password"] = w.recovery, given.Password
		if got := shown(said.String(), secrets); len(got) > 0 {
			t.Errorf("the root service logged %q:\n%s", got, said)
		}
	}
}

// Inside a box, creds says what is there and shows no value, though the
// variables that it looks at hold them.
func TestCredsInsideTheBoxShowsNoValue(t *testing.T) {
	secret := made(t)
	home := bundleHome(t, map[string]string{"tokens/search": secret})
	t.Setenv("API", secret)
	view := filepath.Join(home, "view")
	write(t, view, "# written\nalice: what it may use\ngrants:\n  token=search\n  env=API=token:search\n  gpu=true\n")
	saved := boxView
	boxView = view
	t.Cleanup(func() { boxView = saved })
	var out bytes.Buffer
	e := &Env{In: bufio.NewReader(strings.NewReader("")), Out: &out, Err: &out, Root: func() bool { return false }}
	for _, args := range [][]string{{"creds"}, {"creds", lookOption}} {
		out.Reset()
		if code := Run(args, e); code != 0 || !strings.Contains(out.String(), "API is set (value not shown)") || len(shown(out.String(), map[string]string{"it": secret})) > 0 {
			t.Errorf("%q: %d\n%s", args, code, out.String())
		}
	}
}
