// Package signing holds an agent's own signing key, with which git in its
// box signs commits when the owner grants it. The key is made for the agent
// and kept in its record, outside the box; the agent's ssh filter signs
// with it, and only git's signatures. It is an ed25519 key, used through
// the ssh agent protocol, so that git's ssh signing needs nothing else.
package signing

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The files in the agent's signing folder: the private key, one line of
// base64, readable only by the owner, and the public key in OpenSSH's form.
const (
	KeyFile    = "signing-key"
	PublicFile = "signing-key.pub"
)

const keyType = "ssh-ed25519"

// Make writes a new key into dir unless one is there, and returns its
// public line. The caller owns dir and gives the files to the owner.
func Make(dir, comment string) (string, error) {
	if line, err := PublicLine(dir); err == nil {
		return line, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	line := keyType + " " + base64.StdEncoding.EncodeToString(Blob(pub)) + " " + comment + "\n"
	seed := base64.StdEncoding.EncodeToString(priv.Seed()) + "\n"
	if err := os.WriteFile(filepath.Join(dir, KeyFile), []byte(seed), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, PublicFile), []byte(line), 0o644); err != nil {
		return "", err
	}
	return line, nil
}

// PublicLine reads the public key's line from dir.
func PublicLine(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, PublicFile))
	if err != nil {
		return "", err
	}
	if f := strings.Fields(string(b)); len(f) < 2 || f[0] != keyType {
		return "", fmt.Errorf("%s is not an ed25519 public key", filepath.Join(dir, PublicFile))
	}
	return string(b), nil
}

// Load reads the private key from dir.
func Load(dir string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(filepath.Join(dir, KeyFile))
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("the signing key is damaged")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// Blob is the public key in the ssh wire form, as ssh agents list keys.
func Blob(pub ed25519.PublicKey) []byte {
	return append(sshString([]byte(keyType)), sshString(pub)...)
}

// Sign signs data as an ssh agent answers a signing request: the
// signature in the ssh wire form.
func Sign(key ed25519.PrivateKey, data []byte) []byte {
	return append(sshString([]byte(keyType)), sshString(ed25519.Sign(key, data))...)
}

// Verify checks a signature made by Sign, for the tests.
func Verify(pub ed25519.PublicKey, data, sig []byte) bool {
	want := sshString([]byte(keyType))
	rest, ok := bytes.CutPrefix(sig, want)
	if !ok || len(rest) < 4 || int(binary.BigEndian.Uint32(rest)) != len(rest)-4 {
		return false
	}
	return ed25519.Verify(pub, data, rest[4:])
}

func sshString(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}
