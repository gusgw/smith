package rootd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"smith/internal/box"
	"smith/internal/grants"
	"smith/internal/name"
)

// The list the bridge checks sent files against holds every secret the
// agent was granted, each by a name that can be shown: tokens, the secret
// parts of cloud logins, the tokens in gh's and glab's settings, and the
// model key. It is for root and the bridge's group alone.
func TestTheLeakCheckListsEveryGrantedSecret(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("reads the owner's files as the owner")
	}
	home := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".config/"+name.Name+"/tokens/forge", "tok_forge_123456\n")
	write(".config/"+name.Name+"/tokens/unused", "tok_never_granted\n")
	write(".aws/config", "[profile work]\nregion = eu-west-2\n")
	write(".aws/credentials", "[work]\naws_access_key_id = AKWORK\naws_secret_access_key = awsSecret/Key+1\n\n[other]\naws_secret_access_key = notGranted\n")
	write(".config/"+name.Name+"/gcp/deploy.json", `{"type":"service_account","private_key":"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"}`)
	write(".config/gh/hosts.yml", "github.com:\n    oauth_token: gho_abcdef123456\n    user: someone\n")
	write(".config/glab-cli/config.yml", "hosts:\n    gitlab.com:\n        token: \"glpat-xyz987654\"\n        api_protocol: https\n")
	o := box.Owner{Name: "o", UID: os.Getuid(), GID: os.Getgid(), Home: home}
	var all []grants.Grant
	for _, g := range [][2]string{{"token", "forge"}, {"env", "FORGE_TOKEN=token:forge"}, {"env", "GONE=token:missing"},
		{"aws", "work"}, {"gcp", "deploy"}, {"gh", "true"}, {"glab", "true"}, {"bind", "/srv/x"}} {
		parsed, err := grants.Parse(g[0], g[1])
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, parsed)
	}
	r := newRig(t)
	r.s.Accounts = fakeAccounts{}
	secrets := filepath.Join(r.s.RunDir, "boxes", "alice", "secrets")
	os.MkdirAll(secrets, 0o700)
	os.MkdirAll(r.s.agentDir("alice"), 0o711)
	os.WriteFile(filepath.Join(secrets, "model-token"), []byte("sk-model-key-1\n"), 0o600)
	if err := r.s.writeLeakCheck("alice", o, all); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(r.s.leakCheckFile("alice"))
	if err != nil {
		t.Fatal(err)
	}
	var got []Secret
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := []Secret{
		{"the token forge", "tok_forge_123456"},
		{"the variable FORGE_TOKEN", "tok_forge_123456"},
		{"the aws profile work", "awsSecret/Key+1"},
		{"the gcp key deploy", "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----"},
		{"the gcp key deploy", `-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n`},
		{"the gh login", "gho_abcdef123456"},
		{"the glab login", "glpat-xyz987654"},
		{"the model key", "sk-model-key-1"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the list:\n%+v\nwant:\n%+v", got, want)
	}
	if fi, _ := os.Stat(r.s.leakCheckFile("alice")); fi.Mode().Perm() != 0o640 {
		t.Fatalf("the list's mode is %v", fi.Mode())
	}
}
