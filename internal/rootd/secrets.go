package rootd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"smith/internal/box"
	"smith/internal/grants"
	"smith/internal/name"
	"smith/internal/signing"
	"smith/internal/sshfilter"
	"smith/internal/units"
)

// Grants that give the box values:
//
//	token=NAME          the owner's file ~/.config/NAME/tokens/NAME, bound
//	                    read-only at the same place in the box
//	env=VAR=token:NAME  VAR set to that token in the agent's shells
//	aws=PROFILE         that profile only, from the owner's ~/.aws
//	gcp=NAME            the service-account key ~/.config/NAME/gcp/NAME.json
//	gh=true, glab=true  the owner's settings for those tools, bound in
//
// Values never go on a command line, in a log or in a list of processes.
// They go in the file env in the box's secrets folder, which the agent's
// shells load: bash through BASH_ENV, zsh through its system-wide zshenv.
// The file is replaced in place, so a change reaches the next command at
// once.

// envFile is the file of granted variables inside the box.
var envFile = box.EnvFile

// maxSecret limits what is read for one grant.
const maxSecret = 1 << 20

// ownerConfig is where the owner keeps what grants name: tokens and
// service-account keys.
func ownerConfig(home string) string { return filepath.Join(home, ".config", name.Name) }

func tokenPath(home, token string) string {
	return filepath.Join(ownerConfig(home), "tokens", token)
}

func gcpKeyPath(home, key string) string {
	return filepath.Join(ownerConfig(home), "gcp", key+".json")
}

// toolDirs are the tool settings that gh and glab grant, and whether the
// box may write them: glab rewrites its settings when it refreshes its
// login.
var toolDirs = map[string]struct {
	dir      string
	writable bool
}{"gh": {".config/gh", false}, "glab": {".config/glab-cli", true}}

// readAsOwner reads a file with the owner's permissions, never root's, so
// that a link the owner made cannot show the owner a file only root may
// read.
func readAsOwner(o box.Owner, path string) ([]byte, error) {
	if os.Getuid() != 0 {
		return readLimited(path)
	}
	cmd := exec.Command("cat", "--", path)
	cmd.Dir = "/"
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(o.UID), Gid: uint32(o.GID)}}
	var out, errb bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &out, n: maxSecret}
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("reading %s as %s: %s", path, o.Name, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSecret+1))
	if err == nil && len(b) > maxSecret {
		err = fmt.Errorf("%s is larger than %d bytes", path, maxSecret)
	}
	return b, err
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > l.n {
		return 0, fmt.Errorf("larger than %d bytes", maxSecret)
	}
	l.n -= len(p)
	return l.w.Write(p)
}

// shellQuote quotes a value for a POSIX shell.
func shellQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

// writeSecrets writes the box's granted variables and logins into its
// secrets folder, dir, and returns a warning for each grant it could not
// give. Nothing it returns or logs contains a value.
func writeSecrets(dir string, o box.Owner, all []grants.Grant) ([]string, error) {
	var warnings []string
	env := []string{"# Written by " + name.Command() + " from the agent's grants; loaded by its shells."}
	var awsConfig, awsCreds []string
	gcpKeys := map[string][]byte{}
	set := map[string]bool{}
	export := func(k, v string) {
		if !set[k] {
			set[k] = true
			env = append(env, "export "+k+"="+shellQuote(v))
		}
	}
	for _, g := range all {
		switch g.Kind {
		case "env":
			v, token, _ := strings.Cut(g.Value, "=token:")
			b, err := readAsOwner(o, tokenPath(o.Home, token))
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s is not set: %v", v, err))
				continue
			}
			export(v, strings.TrimRight(string(b), "\n"))
		case "aws":
			c, cr, err := awsProfile(o, g.Value)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("the aws profile %s is not given: %v", g.Value, err))
				continue
			}
			awsConfig, awsCreds = append(awsConfig, c...), append(awsCreds, cr...)
			export("AWS_PROFILE", g.Value)
		case "gcp":
			b, err := readAsOwner(o, gcpKeyPath(o.Home, g.Value))
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("the gcp key %s is not given: %v", g.Value, err))
				continue
			}
			gcpKeys[g.Value+".json"] = b
			key := boxSecrets + "/gcp/" + g.Value + ".json"
			export("GOOGLE_APPLICATION_CREDENTIALS", key)
			export("CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE", key)
			// The box's own gcloud settings, never the owner's.
			export("CLOUDSDK_CONFIG", boxData+"/gcloud")
		}
	}
	if len(awsConfig)+len(awsCreds) > 0 {
		export("AWS_CONFIG_FILE", boxSecrets+"/aws/config")
		export("AWS_SHARED_CREDENTIALS_FILE", boxSecrets+"/aws/credentials")
	}
	files := map[string]map[string][]byte{
		"aws": {"config": []byte(strings.Join(awsConfig, "\n")), "credentials": []byte(strings.Join(awsCreds, "\n"))},
		"gcp": gcpKeys,
	}
	if len(awsConfig)+len(awsCreds) == 0 {
		files["aws"] = nil
	}
	// Replace the files in the folders, never the folders, which a running
	// box has bound.
	for sub, contents := range files {
		d := filepath.Join(dir, sub)
		if err := os.MkdirAll(d, 0o750); err != nil {
			return warnings, err
		}
		if err := ownedBy(d, 0, o.GID, 0o750); err != nil {
			return warnings, err
		}
		old, _ := os.ReadDir(d)
		for _, e := range old {
			if _, keep := contents[e.Name()]; !keep {
				os.Remove(filepath.Join(d, e.Name()))
			}
		}
		for f, b := range contents {
			if err := replaceFor(filepath.Join(d, f), b, o.GID); err != nil {
				return warnings, err
			}
		}
	}
	return warnings, replaceFor(filepath.Join(dir, "env"), []byte(strings.Join(env, "\n")+"\n"), o.GID)
}

// replaceFor replaces a secret readable by root and the owner's group only.
func replaceFor(path string, b []byte, gid int) error {
	tmp := path + ".new"
	os.Remove(tmp)
	if err := os.WriteFile(tmp, b, 0o440); err != nil {
		return err
	}
	if err := ownedBy(tmp, 0, gid, 0o440); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

var (
	iniSection = regexp.MustCompile(`^\s*\[\s*([^\]]+?)\s*\]\s*$`)
	ssoSession = regexp.MustCompile(`^\s*sso_session\s*=\s*(\S+)\s*$`)
)

// awsProfile copies one profile, and its sign-on session if it has one, out
// of the owner's ~/.aws.
func awsProfile(o box.Owner, profile string) (config, creds []string, err error) {
	section := "profile " + profile
	if profile == "default" {
		section = "default"
	}
	cfg, _ := readAsOwner(o, filepath.Join(o.Home, ".aws", "config"))
	cr, _ := readAsOwner(o, filepath.Join(o.Home, ".aws", "credentials"))
	config = iniSections(string(cfg), section)
	for _, l := range config {
		if m := ssoSession.FindStringSubmatch(l); m != nil {
			config = append(config, iniSections(string(cfg), "sso-session "+m[1])...)
		}
	}
	creds = iniSections(string(cr), profile)
	if len(config)+len(creds) == 0 {
		return nil, nil, fmt.Errorf("~/.aws has no profile %s", profile)
	}
	return config, creds, nil
}

// iniSections returns the lines of every section with that name, headers
// included.
func iniSections(text, section string) []string {
	var out []string
	in := false
	for _, l := range strings.Split(text, "\n") {
		if m := iniSection.FindStringSubmatch(l); m != nil {
			in = m[1] == section
		}
		if in {
			out = append(out, l)
		}
	}
	return out
}

// shellHooks makes the box's shells load the granted variables: zsh reads
// its system-wide zshenv for every command, at /etc/zsh/zshenv or
// /etc/zshenv depending on the system, and bash reads BASH_ENV, which the
// supervisor's environment sets.
func shellHooks(root string) error {
	hook := fmt.Sprintf("# Written by %s: the variables granted to this agent.\n[ -r %s ] && . %s\n", name.Command(), envFile, envFile)
	for _, p := range []string{"etc/zsh/zshenv", "etc/zshenv"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(hook), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// grantBinds returns the files and folders that token, gh and glab grants
// bind into the box, skipping, with a warning, any that does not exist.
func grantBinds(o box.Owner, all []grants.Grant) ([]box.Bind, []string) {
	var binds []box.Bind
	var warnings []string
	for _, g := range all {
		b, ok := grantBind(o, g)
		if !ok {
			continue
		}
		if _, err := os.Stat(b.Source); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s is not given: %s does not exist", g, b.Source))
			continue
		}
		binds = append(binds, b)
	}
	return binds, warnings
}

func grantBind(o box.Owner, g grants.Grant) (box.Bind, bool) {
	switch g.Kind {
	case "token":
		p := tokenPath(o.Home, g.Value)
		return box.Bind{Source: p, Target: p, ReadOnly: true}, true
	case "gh", "glab":
		t := toolDirs[g.Kind]
		p := filepath.Join(o.Home, t.dir)
		return box.Bind{Source: p, Target: p, ReadOnly: !t.writable}, true
	}
	return box.Bind{}, false
}

// homeFolders makes the folders in the box's home under which grants are
// bound, owned by the owner, so that binding does not leave them to root.
func homeFolders(root string, o box.Owner) error {
	for _, d := range []string{".config", filepath.Join(".config", name.Name), filepath.Join(".config", name.Name, "tokens")} {
		p := filepath.Join(root, o.Home, d)
		if err := os.MkdirAll(p, 0o700); err != nil {
			return err
		}
		if os.Getuid() == 0 {
			if err := os.Chown(p, o.UID, o.GID); err != nil {
				return err
			}
		}
	}
	return nil
}

// applySecretsLive rewrites a running box's granted variables, or binds or
// unbinds a granted file, and reports whether the change is live.
func (s *Server) applySecretsLive(ctx context.Context, agent string, g grants.Grant, add bool) (bool, []string) {
	machine := name.Machine(agent)
	if running, _ := s.Engine.Running(ctx, machine); !running {
		return false, nil
	}
	a, err := s.readAgent(agent)
	if err != nil {
		return false, nil
	}
	o, err := s.owner(*a)
	if err != nil {
		log.Printf("applying %s to %s: %v", g, agent, err)
		return false, nil
	}
	if b, ok := grantBind(o, g); ok {
		if !add {
			if err := s.Engine.Unbind(ctx, machine, b.Target); err != nil {
				log.Printf("removing %s from the running box of %s: %v", g, agent, err)
				return false, nil
			}
			return true, nil
		}
		if _, err := os.Stat(b.Source); err != nil {
			return false, []string{fmt.Sprintf("%s does not exist yet; create it, then restart the agent", b.Source)}
		}
		if err := s.Engine.Bind(ctx, machine, b.Source, b.Target, b.ReadOnly); err != nil {
			log.Printf("applying %s to the running box of %s: %v", g, agent, err)
			return false, nil
		}
		return true, nil
	}
	all, err := s.record(agent).Read()
	if err != nil {
		return false, nil
	}
	warnings, err := writeSecrets(filepath.Join(s.RunDir, "boxes", agent, "secrets"), o, all)
	if err == nil {
		err = s.writeLeakCheck(agent, o, all)
	}
	if err != nil {
		log.Printf("applying %s to the running box of %s: %v", g, agent, err)
		return false, nil
	}
	// Only the warnings about this grant matter to its maker.
	warnings = slices.DeleteFunc(warnings, func(w string) bool { return !add || !mentions(w, g) })
	return true, warnings
}

func mentions(warning string, g grants.Grant) bool {
	v := g.Value
	if g.Kind == "env" {
		v, _, _ = strings.Cut(g.Value, "=")
	}
	return strings.Contains(warning, v)
}

// sshDir is the folder where the agent's ssh filter listens (units.SSHDir
// for a real run). It belongs to the owner, who runs the filter, and is
// bound read-only into the box: a socket can be used through a read-only
// mount, but the box cannot replace it.
func (s *Server) sshDir(agent string) string { return filepath.Join(s.RunDir, "ssh", agent) }

func (s *Server) makeSSHDir(agent string, o box.Owner) error {
	return makeOwnerDir(filepath.Join(s.RunDir, "ssh"), agent, o)
}

// attachDir is the folder where the box's supervisor serves attached
// terminals (units.AttachDir for a real run). It belongs to the owner and
// is bound into the box, where the supervisor makes its socket.
func (s *Server) attachDir(agent string) string { return filepath.Join(s.RunDir, "attach", agent) }

// makeOwnerDir makes parent/agent for the owner, below a parent that can
// be passed through but not listed.
func makeOwnerDir(parent, agent string, o box.Owner) error {
	if err := os.MkdirAll(parent, 0o711); err != nil {
		return err
	}
	if err := ownedBy(parent, 0, 0, 0o711); err != nil {
		return err
	}
	d := filepath.Join(parent, agent)
	if err := os.Mkdir(d, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	if fi, err := os.Lstat(d); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", d)
	}
	return ownedBy(d, o.UID, o.GID, 0o700)
}

// writeSSHDir fills the folder bound read-only at the box's ~/.ssh: the
// owner's known_hosts, the granted keys' public halves at their places under
// ~/.ssh, and the owner's ssh config with IdentityFile lines kept only for
// granted keys.
// No private key enters the box; ssh finds a public half and asks the
// agent's ssh filter to sign. Everything is read with the owner's
// permissions. It returns a warning for each granted key not found.
func writeSSHDir(dir string, o box.Owner, all []grants.Grant, signingPub string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	if err := ownedBy(dir, 0, o.GID, 0o750); err != nil {
		return nil, err
	}
	// Replace the contents, never the folder, which a running box has bound.
	old, _ := os.ReadDir(dir)
	for _, e := range old {
		os.RemoveAll(filepath.Join(dir, e.Name()))
	}
	home := filepath.Join(o.Home, ".ssh")
	if b, err := readAsOwner(o, filepath.Join(home, "known_hosts")); err == nil {
		if err := replaceFor(filepath.Join(dir, "known_hosts"), b, o.GID); err != nil {
			return nil, err
		}
	}
	var warnings []string
	keep := map[string]bool{}
	for _, g := range all {
		if g.Kind != "ssh-key" {
			continue
		}
		pub := sshfilter.PublicKeyFile(home, g.Value)
		rel, err := filepath.Rel(home, pub)
		if pub == "" || err != nil || strings.HasPrefix(rel, "..") {
			warnings = append(warnings, fmt.Sprintf("the ssh key %s has no public key file in %s", g.Value, home))
			continue
		}
		b, err := readAsOwner(o, pub)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("the ssh key %s: %v", g.Value, err))
			continue
		}
		if sub := filepath.Dir(rel); sub != "." {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o750); err != nil {
				return nil, err
			}
			ownedBy(filepath.Join(dir, sub), 0, o.GID, 0o750)
		}
		if err := replaceFor(filepath.Join(dir, rel), b, o.GID); err != nil {
			return nil, err
		}
		keep[strings.TrimSuffix(filepath.Base(pub), ".pub")] = true
	}
	if b, err := readAsOwner(o, filepath.Join(home, "config")); err == nil {
		if err := replaceFor(filepath.Join(dir, "config"), []byte(filterSSHConfig(string(b), keep)), o.GID); err != nil {
			return nil, err
		}
	}
	// The agent's own signing key's public half, which git is told to sign
	// with; its ssh filter holds the private half.
	if signingPub != "" {
		if err := replaceFor(filepath.Join(dir, signingPubName), []byte(signingPub), o.GID); err != nil {
			return nil, err
		}
	}
	return warnings, nil
}

// signingPubName is the agent's own signing key's public half in the box's
// ~/.ssh.
var signingPubName = name.Command() + "-signing.pub"

// signingDir is the folder of an agent's own signing key, in its record.
func (s *Server) signingDir(agent string) string {
	return filepath.Join(s.agentDir(agent), filepath.Base(units.SigningDir(agent)))
}

// signGrant is the agent's sign grant's value, yes or always, or "".
func signGrant(all []grants.Grant) string {
	for _, g := range all {
		if g.Kind == "sign" {
			return g.Value
		}
	}
	return ""
}

// signingKey returns the public line of the agent's own signing key while
// the sign grant stands, making the key first if the agent has none, for
// the owner alone. Without the grant it returns "".
func (s *Server) signingKey(agent string, o box.Owner, all []grants.Grant) (string, error) {
	if signGrant(all) == "" {
		return "", nil
	}
	dir := s.signingDir(agent)
	host, _ := os.Hostname()
	line, err := signing.Make(dir, fmt.Sprintf("%s agent %s on %s", name.Command(), agent, host))
	if err != nil {
		return "", fmt.Errorf("making %s's signing key: %w", agent, err)
	}
	for p, mode := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, signing.KeyFile): 0o600,
		filepath.Join(dir, signing.PublicFile): 0o644} {
		if err := ownedBy(p, o.UID, o.GID, mode); err != nil {
			return "", err
		}
	}
	return line, nil
}

// gitSettings tell git in the box how to sign: with the agent's own key
// under the sign grant, and every commit and tag with sign=always;
// otherwise not at all, so that an owner's own commit.gpgsign cannot make
// the agent's commits fail. git takes them from its environment above
// every file.
func gitSettings(home, sign string) []string {
	always := strconv.FormatBool(sign == "always")
	settings := [][2]string{{"commit.gpgsign", always}, {"tag.gpgsign", always}}
	if sign != "" {
		settings = append(settings, [2]string{"gpg.format", "ssh"},
			[2]string{"user.signingkey", filepath.Join(home, ".ssh", signingPubName)})
	}
	env := []string{"GIT_CONFIG_COUNT=" + strconv.Itoa(len(settings))}
	for i, kv := range settings {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env
}

var identityFile = regexp.MustCompile(`(?i)^\s*identityfile[\s=]+"?([^"\s]+)`)

// filterSSHConfig keeps an IdentityFile line only when its key file's name
// is exactly a granted key's, with or without .pub; every other line is
// kept.
func filterSSHConfig(config string, keep map[string]bool) string {
	var out []string
	for _, l := range strings.Split(config, "\n") {
		if m := identityFile.FindStringSubmatch(l); m != nil {
			if !keep[strings.TrimSuffix(filepath.Base(m[1]), ".pub")] {
				continue
			}
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// applySSHLive rewrites a running box's ~/.ssh after an ssh-key grant or
// revoke.
func (s *Server) applySSHLive(agent string) (bool, []string) {
	a, err := s.readAgent(agent)
	if err != nil {
		return false, nil
	}
	o, err := s.owner(*a)
	if err != nil {
		return false, nil
	}
	all, err := s.record(agent).Read()
	if err != nil {
		return false, nil
	}
	// The signing key is made only at a start; here it is kept if it is
	// there.
	pub := ""
	if signGrant(all) != "" {
		pub, _ = signing.PublicLine(s.signingDir(agent))
	}
	warnings, err := writeSSHDir(filepath.Join(s.RunDir, "boxes", agent, "ssh"), o, all, pub)
	if err != nil {
		log.Printf("rewriting the ssh folder of %s: %v", agent, err)
		return false, nil
	}
	return true, warnings
}
