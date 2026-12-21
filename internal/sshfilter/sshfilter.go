// Package sshfilter is one agent's ssh agent: a filter in front of the
// owner's own ssh agent. For that agent
// it:
//
//   - lists only the keys granted to it, reading the grants at every
//     request, so that a grant or a revoke applies at once;
//   - signs only with a granted key. When the owner's agent is gpg-agent, a
//     locked key is refused rather than unlocked, because gpg-agent would
//     ask for its passphrase on the owner's desktop;
//   - never signs git commits or tags with the owner's keys. With the sign
//     grant it offers the agent's own signing key too, and signs git's
//     commits and tags with it, and nothing else;
//   - refuses everything else: adding, removing, locking or unlocking keys,
//     and protocol extensions.
//
// Each signature and each refusal is logged with the key. The filter
// connects to the owner's agent for each request, so a restarted agent
// breaks nothing.
package sshfilter

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"smith/internal/signing"
)

// The ssh agent protocol's messages used here (draft-miller-ssh-agent).
const (
	agentFailure      = 5
	requestIdentities = 11
	identitiesAnswer  = 12
	signRequest       = 13
	signResponse      = 14
	maxMessage        = 256 * 1024
)

// keyPatterns are where a granted name's public key is looked for under
// ~/.ssh.
var keyPatterns = []string{"id_ed25519-%s", "id_rsa-%s", "id_%s", "%s"}

// KeyState is what gpg-agent says of a key.
type KeyState struct {
	Unprotected bool // stored without a passphrase
	Cached      bool // its passphrase is cached: unlocked
}

// Filter answers one agent's requests.
type Filter struct {
	// Upstream returns the owner's ssh agent's socket.
	Upstream func() (string, error)
	// Granted returns the names of the keys granted to the agent.
	Granted func() ([]string, error)
	// SSHDir is the owner's ~/.ssh, where the public keys are.
	SSHDir string
	// KeyStates returns gpg-agent's view of its keys by fingerprint, or
	// nil when the owner's agent is not gpg-agent.
	KeyStates func(upstream string) map[string]KeyState
	// Signing returns the agent's own signing key while the sign grant
	// stands, and nil without it.
	Signing func() (ed25519.PrivateKey, error)
	Log     *log.Logger
}

// ownKey is the agent's own signing key, or nil.
func (f *Filter) ownKey() ed25519.PrivateKey {
	if f.Signing == nil {
		return nil
	}
	key, err := f.Signing()
	if err != nil {
		f.Log.Printf("the agent's own signing key is not offered: %v", err)
		return nil
	}
	return key
}

// Serve answers connections on l until it is closed.
func (f *Filter) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go f.serveConn(c)
	}
}

func (f *Filter) serveConn(c net.Conn) {
	defer c.Close()
	for {
		msg, err := readMessage(c)
		if err != nil {
			return
		}
		reply := f.Handle(msg)
		if _, err := c.Write(frame(reply)); err != nil {
			return
		}
	}
}

// Handle answers one request.
func (f *Filter) Handle(msg []byte) []byte {
	switch msg[0] {
	case requestIdentities:
		return f.identities(msg)
	case signRequest:
		return f.sign(msg)
	}
	f.Log.Printf("refused a request of type %d: only listing and signing are allowed", msg[0])
	return []byte{agentFailure}
}

// granted maps each granted key's public blob to its name.
func (f *Filter) granted() map[string]string {
	names, err := f.Granted()
	if err != nil {
		f.Log.Printf("could not read the grants, so no keys are offered: %v", err)
		return nil
	}
	out := map[string]string{}
	for _, n := range names {
		if blob := f.publicBlob(n); blob != nil {
			out[string(blob)] = n
		}
	}
	return out
}

// publicBlob finds a granted name's public key.
func (f *Filter) publicBlob(name string) []byte {
	p := PublicKeyFile(f.SSHDir, name)
	if p == "" {
		return nil
	}
	blob, err := PublicKeyBlob(p)
	if err != nil {
		return nil
	}
	return blob
}

// PublicKeyFile finds a granted name's public key file under sshDir, in any
// folder below it: id_ed25519-NAME, id_rsa-NAME, id_NAME or NAME, with .pub.
// Links are not followed.
func PublicKeyFile(sshDir, name string) string {
	var found string
	filepath.WalkDir(sshDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found != "" || !d.IsDir() {
			return nil
		}
		for _, pat := range keyPatterns {
			c := filepath.Join(p, fmt.Sprintf(pat, name)+".pub")
			if fi, err := os.Lstat(c); err == nil && fi.Mode().IsRegular() {
				found = c
				return fs.SkipAll
			}
		}
		return nil
	})
	return found
}

// PublicKeyBlob reads the key from an OpenSSH public key file.
func PublicKeyBlob(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 {
		return nil, fmt.Errorf("%s is not a public key file", path)
	}
	return base64.StdEncoding.DecodeString(fields[1])
}

// AgentFingerprints lists the fingerprints of the keys the ssh agent at
// socket offers, for the credentials check.
func AgentFingerprints(socket string) ([]string, error) {
	c, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write(frame([]byte{requestIdentities})); err != nil {
		return nil, err
	}
	answer, err := readMessage(c)
	if err != nil || len(answer) < 5 || answer[0] != identitiesAnswer {
		return nil, fmt.Errorf("the ssh agent did not list its keys")
	}
	n := binary.BigEndian.Uint32(answer[1:5])
	rest := answer[5:]
	var out []string
	for range n {
		blob, r, ok := parseString(rest)
		if !ok {
			return nil, fmt.Errorf("a malformed answer from the ssh agent")
		}
		if _, r, ok = parseString(r); !ok {
			return nil, fmt.Errorf("a malformed answer from the ssh agent")
		}
		rest = r
		out = append(out, Fingerprint(blob))
	}
	return out, nil
}

// Fingerprint is OpenSSH's SHA256 fingerprint of a public key blob.
func Fingerprint(blob []byte) string {
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

func (f *Filter) ask(upstream string, msg []byte) ([]byte, error) {
	c, err := net.DialTimeout("unix", upstream, 10*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(60 * time.Second))
	if _, err := c.Write(frame(msg)); err != nil {
		return nil, err
	}
	return readMessage(c)
}

func (f *Filter) identities(msg []byte) []byte {
	keep := f.ownersKeys(msg)
	if own := f.ownKey(); own != nil {
		blob := signing.Blob(own.Public().(ed25519.PublicKey))
		keep = append(keep, append(sshString(blob), sshString([]byte("this agent's own signing key"))...))
	}
	out := []byte{identitiesAnswer}
	out = binary.BigEndian.AppendUint32(out, uint32(len(keep)))
	for _, k := range keep {
		out = append(out, k...)
	}
	return out
}

// ownersKeys lists the granted keys the owner's agent holds, each as the
// agent lists it, or nothing if it cannot.
func (f *Filter) ownersKeys(msg []byte) [][]byte {
	granted := f.granted()
	if len(granted) == 0 {
		return nil
	}
	upstream, err := f.Upstream()
	if err != nil {
		f.Log.Printf("none of the owner's keys listed: %v", err)
		return nil
	}
	answer, err := f.ask(upstream, msg)
	if err != nil || len(answer) < 5 || answer[0] != identitiesAnswer {
		f.Log.Printf("none of the owner's keys listed: the owner's ssh agent did not answer (%v)", err)
		return nil
	}
	n := binary.BigEndian.Uint32(answer[1:5])
	rest := answer[5:]
	var keep [][]byte
	for range n {
		blob, r, ok := parseString(rest)
		if !ok {
			f.Log.Print("none of the owner's keys listed: a malformed answer from the owner's ssh agent")
			return nil
		}
		comment, r, ok := parseString(r)
		if !ok {
			f.Log.Print("none of the owner's keys listed: a malformed answer from the owner's ssh agent")
			return nil
		}
		rest = r
		if _, ok := granted[string(blob)]; ok {
			keep = append(keep, append(sshString(blob), sshString(comment)...))
		}
	}
	return keep
}

func (f *Filter) sign(msg []byte) []byte {
	blob, rest, ok := parseString(msg[1:])
	if !ok {
		f.Log.Print("refused a malformed signing request")
		return []byte{agentFailure}
	}
	data, _, ok := parseString(rest)
	if !ok {
		f.Log.Print("refused a malformed signing request")
		return []byte{agentFailure}
	}
	fpr := Fingerprint(blob)
	ns, isSig := sshsigNamespace(data)
	if own := f.ownKey(); own != nil && bytes.Equal(blob, signing.Blob(own.Public().(ed25519.PublicKey))) {
		if !isSig || ns != "git" {
			f.Log.Printf("refused to sign with the agent's own key (%s): it signs only git's commits and tags", fpr)
			return []byte{agentFailure}
		}
		f.Log.Printf("signed a git commit or tag with the agent's own key (%s)", fpr)
		return append([]byte{signResponse}, sshString(signing.Sign(own, data))...)
	}
	name, granted := f.granted()[string(blob)]
	if !granted {
		f.Log.Printf("refused to sign with %s: it is not granted to this agent", fpr)
		return []byte{agentFailure}
	}
	if isSig && ns == "git" {
		f.Log.Printf("refused to sign a git commit or tag with %s (%s): the agent signs those only with its own key, given by the sign grant", name, fpr)
		return []byte{agentFailure}
	}
	upstream, err := f.Upstream()
	if err != nil {
		f.Log.Printf("could not sign with %s (%s): %v", name, fpr, err)
		return []byte{agentFailure}
	}
	if f.KeyStates != nil {
		if states := f.KeyStates(upstream); states != nil {
			st, held := states[fpr]
			switch {
			case !held:
				f.Log.Printf("refused to sign with %s (%s): gpg-agent does not hold it; add it with ssh-add", name, fpr)
				return []byte{agentFailure}
			case !st.Unprotected && !st.Cached:
				f.Log.Printf("refused to sign with %s (%s): it is locked, and unlocking it would ask on your desktop; unlock it at your terminal first", name, fpr)
				return []byte{agentFailure}
			}
		}
	}
	answer, err := f.ask(upstream, msg)
	if err != nil || len(answer) == 0 {
		f.Log.Printf("could not sign with %s (%s): the owner's ssh agent did not answer (%v)", name, fpr, err)
		return []byte{agentFailure}
	}
	if answer[0] == agentFailure {
		f.Log.Printf("the owner's ssh agent refused to sign with %s (%s)", name, fpr)
	} else {
		f.Log.Printf("signed with %s (%s)", name, fpr)
	}
	return answer
}

// sshsigNamespace reads the namespace of an ssh signature of a file or a
// git object, whose signed data begins with the magic "SSHSIG".
func sshsigNamespace(data []byte) (string, bool) {
	rest, ok := bytes.CutPrefix(data, []byte("SSHSIG"))
	if !ok {
		return "", false
	}
	ns, _, ok := parseString(rest)
	return string(ns), ok
}

func readMessage(r io.Reader) ([]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n < 1 || n > maxMessage {
		return nil, fmt.Errorf("a message of %d bytes", n)
	}
	msg := make([]byte, n)
	_, err := io.ReadFull(r, msg)
	return msg, err
}

func frame(b []byte) []byte { return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...) }

func sshString(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}

func parseString(b []byte) (s, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(len(b)-4) < uint64(n) {
		return nil, nil, false
	}
	return b[4 : 4+n], b[4+n:], true
}

// OwnerAgent finds the owner's ssh agent: the one SSH_AUTH_SOCK names,
// else gpg-agent's, else OpenSSH's user service's. It is looked for at
// every request, so an agent started later is found.
func OwnerAgent() (string, error) {
	var candidates []string
	if s := os.Getenv("SSH_AUTH_SOCK"); s != "" {
		candidates = append(candidates, s)
	}
	if s := gpgSSHSocket(); s != "" {
		candidates = append(candidates, s)
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		candidates = append(candidates, filepath.Join(d, "ssh-agent.socket"))
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return c, nil
		}
	}
	return "", errors.New("no ssh agent of the owner's is running")
}

var gpgSocket struct {
	once sync.Once
	path string
}

// gpgSSHSocket is gpg-agent's ssh socket, if gpg is installed.
func gpgSSHSocket() string {
	gpgSocket.once.Do(func() {
		out, err := exec.Command("gpgconf", "--list-dirs", "agent-ssh-socket").Output()
		if err == nil {
			gpgSocket.path = strings.TrimSpace(string(out))
		}
	})
	return gpgSocket.path
}

// GPGKeyStates asks gpg-agent about its ssh keys, when upstream is
// gpg-agent's socket; otherwise it returns nil.
func GPGKeyStates(upstream string) map[string]KeyState {
	if upstream == "" || upstream != gpgSSHSocket() {
		return nil
	}
	cmd := exec.Command("gpg-connect-agent", "KEYINFO --ssh-list --ssh-fpr=sha256", "/bye")
	cmd.Dir = "/"
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parseKeyInfo(string(out))
}

// parseKeyInfo reads lines of the form
// S KEYINFO KEYGRIP TYPE SERIALNO IDSTR CACHED PROTECTION FPR ...
func parseKeyInfo(out string) map[string]KeyState {
	states := map[string]KeyState{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 9 && f[0] == "S" && f[1] == "KEYINFO" {
			states[f[8]] = KeyState{Unprotected: f[7] == "C", Cached: f[6] == "1"}
		}
	}
	return states
}
