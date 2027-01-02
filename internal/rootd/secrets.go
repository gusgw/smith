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
	"time"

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
//	gh=true             the owner's gh settings, bound in read-only
//	glab=true           a copy of the owner's glab settings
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

// toolDirs are the folders of the tool settings that gh and glab grant.
var toolDirs = map[string]string{"gh": ".config/gh", "glab": ".config/glab-cli"}

// ownerRead is how long reading one of the owner's files may take. A named
// pipe put in a file's place, or a folder on a network that does not
// answer, would otherwise hold up every agent's requests for ever.
var ownerRead = 5 * time.Second

// readAsOwner reads a file with the owner's permissions, never root's, so
// that a link the owner made cannot show the owner a file only root may
// read. It reads only a plain file, or a link to one.
func readAsOwner(o box.Owner, path string) ([]byte, error) {
	if os.Getuid() != 0 {
		return readFlags(path, 0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), ownerRead)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `[ -f "$1" ] || { echo "it is not a plain file, or not there" >&2; exit 1; }; exec cat -- "$1"`, "sh", path)
	cmd.WaitDelay = time.Second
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

// boxSecretFiles are what a box's secrets folder holds of its grants: the
// lines of the file of variables, and the files in its folders aws and gcp.
// A warning is there for each grant that could not be given, and has no
// value in it.
type boxSecretFiles struct {
	env      []string
	files    map[string]map[string][]byte
	warnings []string
}

// readSecrets reads the granted variables and logins. It writes nothing.
func readSecrets(o box.Owner, all []grants.Grant) boxSecretFiles {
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
	return boxSecretFiles{env, files, warnings}
}

// writeSecrets writes the box's granted variables and logins into its
// secrets folder, dir, and returns a warning for each grant it could not
// give. Nothing it returns or logs contains a value.
func writeSecrets(dir string, o box.Owner, all []grants.Grant) ([]string, error) {
	read := readSecrets(o, all)
	env, files, warnings := read.env, read.files, read.warnings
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
func (s *Server) grantBinds(agent string, o box.Owner, all []grants.Grant) ([]box.Bind, []string) {
	var binds []box.Bind
	var warnings []string
	for _, g := range all {
		b, ok, err := s.grantBind(agent, o, g)
		if !ok {
			continue
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s is not given: %v", g, err))
			continue
		}
		binds = append(binds, b)
	}
	return binds, warnings
}

// grantBind is what one such grant binds into an agent's box, or why it
// cannot; ok is false for a grant of another kind.
func (s *Server) grantBind(agent string, o box.Owner, g grants.Grant) (b box.Bind, ok bool, err error) {
	if b, ok, err = s.grantSource(o, g); !ok || err != nil {
		return b, ok, err
	}
	if g.Kind == "glab" {
		b.Source, b.ReadOnly = s.glabCopy(agent), false
		err = s.copyGlab(b.Source, o)
	}
	return b, true, err
}

// grantSource is what of the owner's such a grant names, which grantBind
// binds, or for glab copies. It writes nothing.
func (s *Server) grantSource(o box.Owner, g grants.Grant) (b box.Bind, ok bool, err error) {
	switch g.Kind {
	case "token":
		b.Source, b.ReadOnly = tokenPath(o.Home, g.Value), true
	case "gh", "glab":
		b.Source, b.ReadOnly = filepath.Join(o.Home, toolDirs[g.Kind]), true
	default:
		return b, false, nil
	}
	b.Target = b.Source
	if _, err := os.Stat(b.Source); err != nil {
		return b, true, fmt.Errorf("%s does not exist", b.Source)
	}
	return b, true, nil
}

// glabCopy is the folder of an agent's own copy of glab's settings. glab
// must be able to write its settings, since it keeps a renewed login there;
// and those settings can name programs for glab to run, such as a pager. So
// the box may not write the owner's, which the owner's own glab would obey
// outside the box.
func (s *Server) glabCopy(agent string) string {
	return filepath.Join(s.RunDir, "boxes", agent, "glab")
}

// copyGlab makes the copy afresh from the owner's settings: the plain files
// in their folder, read as the owner.
func (s *Server) copyGlab(dir string, o box.Owner) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	from := filepath.Join(o.Home, toolDirs["glab"])
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		b, err := readAsOwner(o, filepath.Join(from, e.Name()))
		if err != nil {
			return err
		}
		if err := replaceFile(filepath.Join(dir, e.Name()), b, o.UID, o.GID, 0o600); err != nil {
			return err
		}
	}
	// The owner's, and so the box's, only once it is filled.
	return ownedBy(dir, o.UID, o.GID, 0o700)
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
func (s *Server) applySecretsLive(ctx context.Context, d *deeds, agent string, all []grants.Grant, g grants.Grant, add bool) (bool, []string) {
	machine := name.Machine(agent)
	a, err := s.readAgent(agent)
	if err != nil {
		return false, nil
	}
	o, err := s.owner(*a)
	if err != nil {
		log.Printf("applying %s to %s: %v", g, agent, err)
		return false, nil
	}
	if !add && slices.Contains([]string{"token", "gh", "glab"}, g.Kind) {
		target := tokenPath(o.Home, g.Value)
		if dir, ok := toolDirs[g.Kind]; ok {
			target = filepath.Join(o.Home, dir)
		}
		if d.looking() {
			return true, nil
		}
		if err := s.Engine.Unbind(ctx, machine, target); err != nil {
			log.Printf("removing %s from the running box of %s: %v", g, agent, err)
			return false, nil
		}
		return true, nil
	}
	if b, ok, err := s.grantSource(o, g); ok {
		if err == nil && !d.looking() {
			b, _, err = s.grantBind(agent, o, g)
		}
		if err != nil {
			return false, []string{fmt.Sprintf("%v; put that right, then restart the agent", err)}
		}
		if d.looking() {
			return true, nil
		}
		if err := s.Engine.Bind(ctx, machine, b.Source, b.Target, b.ReadOnly); err != nil {
			log.Printf("applying %s to the running box of %s: %v", g, agent, err)
			return false, nil
		}
		return true, nil
	}
	var warnings []string
	if d.looking() {
		warnings = readSecrets(o, all).warnings
	} else if warnings, err = writeSecrets(filepath.Join(s.RunDir, "boxes", agent, "secrets"), o, all); err == nil {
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

// serverDir is the folder where the box's supervisor serves OpenCode to the
// agent's bridge (units.ServerDir for a real run). It belongs to the owner,
// so that the supervisor can make its socket, and the bridge's group may
// enter it; no other account can, and no other box is given it.
func (s *Server) serverDir(agent string) string { return filepath.Join(s.RunDir, "server", agent) }

func (s *Server) makeServerDir(agent string, o box.Owner, bridgeGroup int) error {
	if err := makeOwnerDir(filepath.Join(s.RunDir, "server"), agent, o); err != nil {
		return err
	}
	return ownedBy(s.serverDir(agent), o.UID, bridgeGroup, 0o710)
}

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
	files, warnings := readSSH(o, all)
	for rel, b := range files {
		if sub := filepath.Dir(rel); sub != "." {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o750); err != nil {
				return nil, err
			}
			ownedBy(filepath.Join(dir, sub), 0, o.GID, 0o750)
		}
		if err := replaceFor(filepath.Join(dir, rel), b, o.GID); err != nil {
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

// readSSH reads what the box's ~/.ssh holds of the owner's, by each file's
// path there, with a warning for each granted key not found. It writes
// nothing.
func readSSH(o box.Owner, all []grants.Grant) (files map[string][]byte, warnings []string) {
	files = map[string][]byte{}
	home := filepath.Join(o.Home, ".ssh")
	if b, err := readAsOwner(o, filepath.Join(home, "known_hosts")); err == nil {
		files["known_hosts"] = b
	}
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
		files[rel] = b
		keep[strings.TrimSuffix(filepath.Base(pub), ".pub")] = true
	}
	if b, err := readAsOwner(o, filepath.Join(home, "config")); err == nil {
		files["config"] = []byte(filterSSHConfig(string(b), keep))
	}
	return files, warnings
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
