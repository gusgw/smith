package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The real Claude Code, started at a terminal for the first time, asks two
// of its maker's hosts whether they can be reached before it shows
// anything, whatever address it is given for its model; and once it is
// past its first questions it asks a third for its maker's list of plugins
// (found with Claude Code 2.1.352: GET /api/hello of api.anthropic.com and
// GET /v1/oauth/hello of platform.claude.com, each with its version and
// nothing else, and GET of the list's latest version at
// downloads.claude.ai). So that these tests speak to nothing outside this
// machine, a stand-in answers in the maker's place: Claude Code is given it
// as its proxy for everything but this machine's own addresses, with an
// authority of the test's own to vouch for it, and it answers every request
// itself.

// maker is the stand-in for Claude Code's maker.
type maker struct {
	mu    sync.Mutex
	asked []string
}

// Asked is what Claude Code has asked of hosts beyond this machine: each
// the host, the method and the path.
func (m *maker) Asked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.asked)
}

func (m *maker) note(what string) {
	m.mu.Lock()
	m.asked = append(m.asked, what)
	m.mu.Unlock()
}

// startUpCheck is what Claude Code asks of its maker to learn whether it
// can be reached, which the stand-in answers with 200 and an empty object.
// knownRequests is all that Claude Code is known to ask of hosts beyond
// this machine in these tests: a release that asks for more fails them, so
// that what it asks is looked at before its pin is taken.
var (
	startUpCheck  = []string{"api.anthropic.com GET /api/hello", "platform.claude.com GET /v1/oauth/hello"}
	knownRequests = append([]string{"downloads.claude.ai GET /claude-code-releases/plugins/claude-plugins-official/latest"}, startUpCheck...)
)

// quiet returns the settings that keep the real Claude Code from updating
// itself and from speaking to anything outside this machine, with a
// stand-in in its maker's place. When the test ends, anything it asked of
// a host beyond this machine that is not among its known requests fails the
// test.
func quiet(t *testing.T) []string {
	t.Helper()
	m, env := standInForTheMaker(t)
	t.Cleanup(func() {
		for _, a := range m.Asked() {
			if !slices.Contains(knownRequests, a) {
				t.Errorf("Claude Code asked a host beyond this machine for something new: %s", a)
			}
		}
	})
	return append([]string{"DISABLE_AUTOUPDATER=1", "DISABLE_UPDATES=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1"}, env...)
}

// standInForTheMaker starts the stand-in and returns it with the settings
// that send Claude Code to it.
func standInForTheMaker(t *testing.T) (*maker, []string) {
	t.Helper()
	fatal := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	// An authority of the test's own, and a certificate from it for
	// whatever host is asked for.
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	fatal(err)
	authority := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "an authority of a test's own"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, authority, authority, &authorityKey.PublicKey, authorityKey)
	fatal(err)
	file := filepath.Join(t.TempDir(), "authority.pem")
	fatal(os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644))
	var serial int64 = 1
	var mu sync.Mutex
	certificate := func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		serial++
		n := serial
		mu.Unlock()
		leaf := &x509.Certificate{SerialNumber: big.NewInt(n), Subject: pkix.Name{CommonName: hello.ServerName},
			DNSNames: []string{hello.ServerName}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, leaf, authority, &key.PublicKey, authorityKey)
		if err != nil {
			return nil, err
		}
		return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
	}
	m := &maker{}
	l := ordinaryPort(t)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go m.serve(c, &tls.Config{GetCertificate: certificate})
		}
	}()
	address := "http://" + l.Addr().String()
	return m, []string{"HTTPS_PROXY=" + address, "HTTP_PROXY=" + address, "NO_PROXY=127.0.0.1,localhost", "NODE_EXTRA_CA_CERTS=" + file}
}

// serve answers one connection to the proxy: a request to be connected to
// a host is granted, and the stand-in then answers as that host: the
// start-up check with 200 and an empty object, and anything else as not
// found.
func (m *maker) serve(c net.Conn, cfg *tls.Config) {
	defer c.Close()
	req, err := http.ReadRequest(bufio.NewReader(c))
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		m.note(req.Host + " " + req.Method + " " + req.URL.Path)
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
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
		io.Copy(io.Discard, req.Body)
		req.Body.Close()
		asked := host + " " + req.Method + " " + req.URL.Path
		m.note(asked)
		status := "404 Not Found"
		if slices.Contains(startUpCheck, asked) {
			status = "200 OK"
		}
		io.WriteString(secure, "HTTP/1.1 "+status+"\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
	}
}
