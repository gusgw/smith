package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"smith/internal/config"
	"smith/internal/pin"
)

func tarball(t *testing.T, program []byte) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "opencode", Mode: 0o755, Size: int64(len(program)), Typeflag: tar.TypeReg})
	tw.Write(program)
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// setup downloads the pinned release, checks its checksum, and unpacks the
// program; a wrong checksum is refused.
func TestOpenCodeIsDownloadedAndChecked(t *testing.T) {
	body := tarball(t, []byte("#!/bin/sh\necho opencode\n"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer srv.Close()
	sum := sha256.Sum256(body)
	e, _, _ := env(t, "")
	dir := filepath.Join(t.TempDir(), "opencode")
	bin, err := installOpenCode(e, dir, pin.Release{Version: "9.9.9", URL: srv.URL, SHA256: hex.EncodeToString(sum[:])})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bin); !strings.Contains(string(b), "echo opencode") {
		t.Fatalf("unpacked %q", b)
	}
	_, err = installOpenCode(e, filepath.Join(t.TempDir(), "other"), pin.Release{Version: "9.9.9", URL: srv.URL, SHA256: strings.Repeat("0", 64)})
	if err == nil || !strings.Contains(err.Error(), "checksum does not match") {
		t.Fatalf("a wrong checksum: %v", err)
	}
}

// Run again, set-up offers the existing answers, and Enter keeps each; with
// --keep it asks nothing; a token can be dropped with "none".
func TestSetupOffersTheExistingAnswers(t *testing.T) {
	old := &config.Config{Owner: "@o:x", Homeserver: "https://h.x",
		Model: config.Model{Endpoint: "http://e/v1", Name: "m1", TokenFile: "/t"}}
	run := func(input string, keep bool, old *config.Config) ([5]string, string, error) {
		var out strings.Builder
		e := &Env{In: bufio.NewReader(strings.NewReader(input)), Out: &out, Config: "/c.toml"}
		var v [5]string
		err := setupAnswers(e, old, keep, &v[0], &v[1], &v[2], &v[3], &v[4])
		return v, out.String(), err
	}

	v, out, err := run("\n\n\nm2\nnone\n", false, old)
	if err != nil || v != [5]string{"https://h.x", "@o:x", "http://e/v1", "m2", ""} {
		t.Fatalf("got %q, %v", v, err)
	}
	if !strings.Contains(out, "A default model for agents made without --model (none for none) [m1]: ") {
		t.Errorf("the existing answer is not shown: %q", out)
	}

	v, out, err = run("", true, old)
	if err != nil || v != [5]string{"https://h.x", "@o:x", "http://e/v1", "m1", "/t"} || out != "" {
		t.Fatalf("keep: got %q, %q, %v", v, out, err)
	}

	if _, _, err := run("", true, nil); err == nil {
		t.Error("--keep with no configuration was accepted")
	}

	v, out, _ = run("https://n\n@n:n\nhttp://n/v1\nn\n\n", false, nil)
	if v != [5]string{"https://n", "@n:n", "http://n/v1", "n", ""} || strings.Contains(out, "[") {
		t.Errorf("first set-up: got %q, %q", v, out)
	}
}

// Programs in Guix's store are made a root of its garbage collector, moved
// on each set-up; programs elsewhere are left alone.
func TestGuixProgramsAreKeptFromTheCollector(t *testing.T) {
	roots := t.TempDir()
	if err := guixRoot("/usr/local/lib/x", roots); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(roots); len(entries) != 0 {
		t.Fatalf("a root was made for programs outside the store: %v", entries)
	}
	for _, item := range []string{"abc-x-0.1.0", "def-x-0.1.1"} {
		if err := guixRoot("/gnu/store/"+item+"/lib/x", roots); err != nil {
			t.Fatal(err)
		}
		entries, _ := os.ReadDir(roots)
		target, err := os.Readlink(filepath.Join(roots, entries[0].Name()))
		if len(entries) != 1 || err != nil || target != "/gnu/store/"+item {
			t.Fatalf("after %s: %v, %q, %v", item, entries, target, err)
		}
	}
	if err := guixRoot("/gnu/store/abc/lib/x", filepath.Join(roots, "none")); err != nil {
		t.Errorf("a machine without the roots folder: %v", err)
	}
}

// A group that was there before set-up is taken over only if nobody is in
// it: its members, and an account whose own group it is, are named.
func TestTheAccountsOfAGroup(t *testing.T) {
	const passwd = "root:x:0:0:root:/root:/bin/bash\nann:x:1000:1000::/home/ann:/bin/sh\nagentd:x:1001:990::/home/agentd:/bin/sh\n"
	for group, want := range map[string][]string{
		"agentd:x:990:\n":        {"agentd"},
		"agentd:x:990:bob,ann\n": {"agentd", "ann", "bob"},
		"empty:x:991:\n":         nil,
		"":                       nil,
	} {
		if got := inGroupOf(group, passwd); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", group, got, want)
		}
	}
}
