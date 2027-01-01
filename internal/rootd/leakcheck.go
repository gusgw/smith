package rootd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"smith/internal/box"
	"smith/internal/grants"
	"smith/internal/units"
)

// Secret is one secret an agent has been granted, by a name that can be
// shown and its value, which never is. The bridge looks for the values in
// any file the agent asks to send, so that a secret is not sent by mistake.
type Secret struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

var (
	awsSecret  = regexp.MustCompile(`(?m)^\s*(aws_secret_access_key|aws_session_token)\s*=\s*(\S+)\s*$`)
	toolSecret = regexp.MustCompile(`(?m)^\s*(oauth_token|token)\s*:\s*["']?([^\s"']+)["']?\s*$`)
)

// grantedSecrets reads the secrets among an agent's grants: tokens, the
// secret parts of cloud logins, and the tokens in gh's and glab's settings.
// One that cannot be read is left out; it could not be given either.
// glab's are read in its copy too, which the box may have refreshed.
func grantedSecrets(o box.Owner, all []grants.Grant, glabCopy string) []Secret {
	var out []Secret
	add := func(name, value string) {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, Secret{name, value})
		}
	}
	for _, g := range all {
		switch g.Kind {
		case "token":
			if b, err := readAsOwner(o, tokenPath(o.Home, g.Value)); err == nil {
				add("the token "+g.Value, string(b))
			}
		case "env":
			v, token, _ := strings.Cut(g.Value, "=token:")
			if b, err := readAsOwner(o, tokenPath(o.Home, token)); err == nil {
				add("the variable "+v, string(b))
			}
		case "aws":
			if _, creds, err := awsProfile(o, g.Value); err == nil {
				for _, m := range awsSecret.FindAllStringSubmatch(strings.Join(creds, "\n"), -1) {
					add("the aws profile "+g.Value, m[2])
				}
			}
		case "gcp":
			b, err := readAsOwner(o, gcpKeyPath(o.Home, g.Value))
			var key struct {
				PrivateKey string `json:"private_key"`
			}
			if err == nil && json.Unmarshal(b, &key) == nil && key.PrivateKey != "" {
				// As it is used, and as it is written in the key's file.
				add("the gcp key "+g.Value, key.PrivateKey)
				if quoted, err := json.Marshal(key.PrivateKey); err == nil {
					add("the gcp key "+g.Value, strings.Trim(string(quoted), `"`))
				}
			}
		case "gh", "glab":
			dirs := []string{filepath.Join(o.Home, toolDirs[g.Kind])}
			if g.Kind == "glab" {
				dirs = append(dirs, glabCopy)
			}
			for _, dir := range dirs {
				for _, f := range []string{"hosts.yml", "config.yml"} {
					if b, err := readAsOwner(o, filepath.Join(dir, f)); err == nil {
						for _, m := range toolSecret.FindAllStringSubmatch(string(b), -1) {
							add("the "+g.Kind+" login", m[2])
						}
					}
				}
			}
		}
	}
	return out
}

// GrantedSecrets reads the secrets among an agent's grants, each KIND=VALUE,
// from the files of the owner whose home is given, as that owner: an export
// looks for them in what it archives. The model key is not
// among them, since only root can read it.
func GrantedSecrets(home string, lines []string) []Secret {
	var all []grants.Grant
	for _, line := range lines {
		kind, value, _ := strings.Cut(line, "=")
		if g, err := grants.Parse(kind, value); err == nil {
			all = append(all, g)
		}
	}
	return grantedSecrets(box.Owner{Home: home, UID: os.Getuid(), GID: os.Getgid()}, all, "")
}

// leakCheckFile is where an agent's bridge reads the secrets to look for.
func (s *Server) leakCheckFile(agent string) string {
	return filepath.Join(s.agentDir(agent), "leak-check")
}

// writeLeakCheck writes the secrets the agent has been given, the model key
// among them, for its bridge alone to read. It follows every writing of
// the box's secrets, so that the two agree.
func (s *Server) writeLeakCheck(agent string, o box.Owner, all []grants.Grant) error {
	if s.Accounts == nil {
		return nil // tests of the box alone
	}
	// An agent that is not in Matrix has no bridge to look.
	if a, err := s.readAgent(agent); err == nil && !a.inMatrix() {
		return nil
	}
	_, bgid, err := s.Accounts.Lookup(units.BridgeUser(agent))
	if err != nil {
		return err
	}
	secrets := grantedSecrets(o, all, s.glabCopy(agent))
	if b, err := os.ReadFile(filepath.Join(s.RunDir, "boxes", agent, "secrets", filepath.Base(box.ModelTokenFile))); err == nil {
		if v := strings.TrimSpace(string(b)); v != "" {
			secrets = append(secrets, Secret{"the model key", v})
		}
	}
	b, err := json.Marshal(secrets)
	if err != nil {
		return err
	}
	return replaceFile(s.leakCheckFile(agent), b, 0, bgid, 0o640)
}
