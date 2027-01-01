package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"smith/internal/box"
)

// makersAnswer answers one request that Claude Code makes of its maker.
type makersAnswer func(host, method, path string, body []byte, auth string) (status int, kind, text string)

// answeringMaker is a stand-in for Claude Code's maker that a test tells
// what to answer, where the one in maker_test.go answers only whether it is
// there. It returns the settings that send Claude Code to it.
func answeringMaker(t *testing.T, answer makersAnswer) []string {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	authority := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "an authority of a test's own"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, authority, authority, &authorityKey.PublicKey, authorityKey)
	must(err)
	file := filepath.Join(t.TempDir(), "authority.pem")
	must(os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644))
	var mu sync.Mutex
	serial := int64(1)
	cfg := &tls.Config{GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		serial++
		n := serial
		mu.Unlock()
		leaf := &x509.Certificate{SerialNumber: big.NewInt(n), Subject: pkix.Name{CommonName: hello.ServerName}, DNSNames: []string{hello.ServerName},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, leaf, authority, &key.PublicKey, authorityKey)
		if err != nil {
			return nil, err
		}
		return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
	}}
	serve := func(c net.Conn) {
		defer c.Close()
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil || req.Method != http.MethodConnect {
			return
		}
		host, _, _ := strings.Cut(req.Host, ":")
		io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		secure := tls.Server(c, cfg)
		defer secure.Close()
		r := bufio.NewReader(secure)
		for {
			req, err := http.ReadRequest(r)
			if err != nil {
				return
			}
			body, _ := io.ReadAll(req.Body)
			req.Body.Close()
			status, kind, text := answer(host, req.Method, req.URL.Path, body, req.Header.Get("Authorization")+req.Header.Get("X-Api-Key"))
			fmt.Fprintf(secure, "HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s", status, http.StatusText(status), kind, len(text), text)
		}
	}
	l := ordinaryPort(t)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	address := "http://" + l.Addr().String()
	return []string{"DISABLE_AUTOUPDATER=1", "DISABLE_UPDATES=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"HTTPS_PROXY=" + address, "HTTP_PROXY=" + address, "NO_PROXY=127.0.0.1,localhost", "NODE_EXTRA_CA_CERTS=" + file}
}

// loginBox starts the real Claude Code for the first time in the box's
// terminal, with a stand-in in its maker's place, and attaches the owner's
// terminal to it.
func loginBox(t *testing.T, dir, real string, maker []string) (owner *reader, cfg string) {
	t.Helper()
	claude := claudeCode(t)
	hybrid := filepath.Join(dir, "restrict")
	os.WriteFile(hybrid, []byte("#!/bin/sh\ncase \"$1\" in\nprogram) exec "+real+" \"$@\" ;;\ncheck-program) echo 'the restriction is in force' ;;\nesac\n"), 0o755)
	for _, d := range []string{"home", "cfg", "work", "tmp", "record", "bin"} {
		os.Mkdir(filepath.Join(dir, d), 0o700)
	}
	cfg = filepath.Join(dir, "cfg")
	seal, settings := sealed(t, dir)
	spec := box.ProgramSpec{What: "Claude Code, in a test", Path: seal, Args: []string{claude}, Env: append(append([]string{
		"HOME=" + filepath.Join(dir, "home"), "CLAUDE_CONFIG_DIR=" + cfg, "ANTHROPIC_CONFIG_DIR=" + filepath.Join(cfg, "anthropic"),
		"CLAUDE_CODE_NO_FLICKER=1", "TMPDIR=" + filepath.Join(dir, "tmp"), "CLAUDE_CODE_TMPDIR=" + filepath.Join(dir, "tmp")}, maker...), settings...)}
	needsTopFolder(t)
	return attachTo(t, startBox(t, dir, spec, hybrid, true)), cfg
}

// answers waits for a question of Claude Code's, and presses the keys, each
// after the moment that a person takes.
func (r *reader) answers(question string, keys ...string) {
	r.t.Helper()
	r.shows(question, 60*time.Second)
	for _, k := range keys {
		time.Sleep(1500 * time.Millisecond)
		r.presses(k)
	}
}

// whereKept names the files of a folder that hold a key.
func whereKept(cfg, key string) (kept []string) {
	filepath.WalkDir(cfg, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if b, _ := os.ReadFile(path); strings.Contains(string(b), key) {
				rel, _ := filepath.Rel(cfg, path)
				kept = append(kept, rel)
			}
		}
		return nil
	})
	return kept
}

// aCommand runs a command as Claude Code runs one in a box whose record
// names the secrets that the root service names there (rootd's
// prepareClaude), and returns what it printed.
func aCommand(t *testing.T, dir, real, cfg, command string) string {
	t.Helper()
	inTest := func(inBox string) string { return cfg + strings.TrimPrefix(inBox, box.Claude) }
	var secrets []string
	for _, s := range box.ClaudeSecrets() {
		secrets = append(secrets, inTest(s))
	}
	record := filepath.Join(dir, "record", "program.json")
	b, _ := json.Marshal(box.ProgramSpec{What: "Claude Code", Path: "/usr/bin/true", Secrets: secrets})
	os.WriteFile(record, b, 0o644)
	shell := filepath.Join(dir, "bin", "bash")
	if err := os.Symlink(os.Args[0], shell); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(real, "program", "--", shell, "-c", `cat "$TEST_PROGRAM_FILE" 2>&1; `+command)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "CLAUDE_CONFIG_DIR=" + cfg, "TEST_PROGRAM_FILE=" + record}
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), "Permission denied") {
		t.Fatalf("the command was not refused the box's record, so it was not restricted: %s", out)
	}
	return string(out)
}

// Claude Code offers two ways to log in with a Console account. The second,
// "Create an API key", keeps the key it makes in Claude Code's own
// .claude.json, and not where the other ways keep a login. That key is a
// login as the others are, and must be kept from the commands Claude Code
// runs as they are. The owner here logs in at the box's terminal, as the
// guide says, with a stand-in in the maker's place that makes up the key;
// then a command is run as Claude Code runs one.
func TestAConsoleKeyIsKept(t *testing.T) {
	claudeCode(t)
	dir := t.TempDir()
	real := realRestrict(t, dir)
	const key = "sk-ant-api03-made-up-key-5b0e2d-0123456789012345678901234567890123456789"
	owner, cfg := loginBox(t, dir, real, answeringMaker(t, func(host, method, path string, _ []byte, _ string) (int, string, string) {
		const org = `{"uuid":"11111111-1111-4111-8111-111111111111","name":"made up","organization_type":"api_individual","billing_type":"prepaid","rate_limit_tier":"auto_api_evaluation"}`
		switch path {
		case "/api/hello", "/v1/oauth/hello":
			return 200, "application/json", "{}"
		case "/v1/oauth/token":
			return 200, "application/json", `{"token_type":"Bearer","access_token":"sk-ant-oat01-made-up","refresh_token":"sk-ant-ort01-made-up","expires_in":28800,` +
				`"scope":"org:create_api_key user:profile","organization":` + org + `,"account":{"uuid":"22222222-2222-4222-8222-222222222222","email_address":"made-up@example.invalid"}}`
		case "/api/oauth/profile":
			return 200, "application/json", `{"account":{"uuid":"22222222-2222-4222-8222-222222222222","full_name":"Made Up","email":"made-up@example.invalid","created_at":"2025-01-01T00:00:00Z"},"organization":` + org + `}`
		case "/api/oauth/claude_cli/roles":
			return 200, "application/json", `{"organization_uuid":"11111111-1111-4111-8111-111111111111","organization_name":"made up","organization_role":"admin"}`
		case "/api/oauth/claude_cli/create_api_key":
			return 200, "application/json", `{"raw_key":"` + key + `"}`
		}
		return 404, "application/json", "{}"
	}))
	owner.answers("Choose the text style", "\r")
	owner.answers("2. Anthropic Console account", "\x1b[B", "\r")
	owner.answers("Create an API key (legacy)", "\x1b[B", "\r")
	owner.shows("Paste code here", 60*time.Second)
	asked := regexp.MustCompile(`https://platform\.claude\.com/oauth/authorize\?([A-Za-z0-9_-]+)`).FindStringSubmatch(owner.seen.String())
	if asked == nil {
		t.Fatalf("no address to log in at:\n%s", words(owner.seen.String()))
	}
	owner.answers("Paste code here", "made-up-code#"+asked[1], "\r")
	owner.shows("Login successful", 60*time.Second)

	kept := whereKept(cfg, key)
	t.Logf("Claude Code keeps the key in %q", kept)
	if len(kept) == 0 {
		t.Fatal("Claude Code keeps the key nowhere in its folder, so this test shows nothing")
	}
	out := aCommand(t, dir, real, cfg, `cat "$CLAUDE_CONFIG_DIR"/.claude.json "$CLAUDE_CONFIG_DIR"/backups/* 2>&1`)
	if strings.Contains(out, key) {
		t.Errorf("a command that Claude Code runs reads the key of its login: %s", regexp.MustCompile(`"primaryApiKey": *"[^"]*"`).FindString(out))
	}
}
