package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"smith/internal/name"
	"smith/internal/opencode"
	"smith/internal/restrict"
	"smith/test/standin"
)

// fakeOpenCode writes a stand-in for OpenCode's server: a script that does
// first, and then this test program, which serves on the port it is given
// until its input closes.
func fakeOpenCode(t *testing.T, dir, first string) string {
	t.Helper()
	p := filepath.Join(dir, "opencode")
	os.WriteFile(p, []byte("#!/bin/sh\n"+first+
		"while [ $# -gt 1 ]; do shift; done\nSERVE_ON=$1 exec "+os.Args[0]+" -test.run='^TestServeAsOpenCode$'\n"), 0o755)
	return p
}

// TestServeAsOpenCode is the stand-in's server, not a test.
func TestServeAsOpenCode(t *testing.T) {
	port := os.Getenv("SERVE_ON")
	if port == "" {
		t.Skip("run only as a stand-in for OpenCode")
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(1)
	}
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "OpenCode") }))
	os.Stdout.WriteString(`{"url":"http://127.0.0.1:` + port + `"}` + "\n")
	io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// freePort is one of the agents' ports on which nothing listens.
func freePort(t *testing.T) string {
	t.Helper()
	for p := restrict.FirstPort + 300; p <= restrict.LastPort; p++ {
		if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p)); err == nil {
			l.Close()
			return strconv.Itoa(p)
		}
	}
	t.Fatal("no free port")
	return ""
}

// stranger listens on a port as another program on the machine could, and
// counts what connects to it.
func stranger(t *testing.T, port string, came *atomic.Int32) net.Listener {
	t.Helper()
	var l net.Listener
	var err error
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if l, err = net.Listen("tcp", "127.0.0.1:"+port); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		came.Add(1)
		io.WriteString(w, "a stranger")
	}))
	return l
}

// The bridge's way to OpenCode leads to OpenCode or nowhere (issue #210),
// with the real OpenCode under its real restriction: its interface, its
// events and the reply tool's connection all work through it; and once
// OpenCode has stopped, whoever takes its port is given nothing.
func TestTheBridgeReachesOnlyOpenCode(t *testing.T) {
	bin := os.Getenv("OPENCODE_BIN")
	if bin == "" {
		t.Skip("set OPENCODE_BIN to the pinned OpenCode program")
	}
	if restrict.ABI() < restrict.NetABI {
		t.Skipf("the kernel's Landlock is version %d; this test needs %d", restrict.ABI(), restrict.NetABI)
	}
	root := t.TempDir()
	dir := func(p ...string) string {
		d := filepath.Join(append([]string{root}, p...)...)
		os.MkdirAll(d, 0o755)
		return d
	}
	program := filepath.Join(root, name.Restrict())
	if out, err := exec.Command("go", "build", "-o", program, "../restrict").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	model := httptest.NewServer(standin.New("m", standin.Script{Fallback: "Done."}))
	t.Cleanup(model.Close)
	settings, _ := opencode.Settings{BaseURL: model.URL + "/v1", APIKey: "none", Model: "m"}.JSON()
	os.WriteFile(filepath.Join(dir("config", "opencode"), "opencode.jsonc"), settings, 0o444)
	const password = "made-by-this-test"
	port := freePort(t)
	c, err := startOpenCode(program, bin, port, dir("work"), append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir("home"),
		"XDG_CONFIG_HOME=" + dir("config"), "XDG_DATA_HOME=" + dir("data"), "XDG_STATE_HOME=" + dir("state"), "XDG_CACHE_HOME=" + dir("cache"),
		"OPENCODE_CONFIG_DIR=" + dir("config", "opencode"), "OPENCODE_PASSWORD=" + password}, opencode.Env()...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.cmd.Process.Kill() })
	select {
	case <-c.serving:
	case <-time.After(time.Minute):
		t.Fatal("OpenCode does not serve")
	}
	srv := &server{}
	srv.set(c)
	sock := filepath.Join(root, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go srv.relay(l, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	oc := opencode.NewOnSocket("http://127.0.0.1:"+port, password, sock)
	if info, err := oc.Info(ctx); err != nil || info.Version == "" {
		t.Fatalf("OpenCode through the socket: %+v %v", info, err)
	}
	if _, err := oc.CreateSession(ctx, opencode.CreateSession{ID: "ses_child", Directory: dir("work")}); err != nil {
		t.Fatal(err)
	}
	tools := make(chan struct{}, 1)
	go oc.ServeTools(ctx, opencode.ToolServer{Name: "matrix", Directory: dir("work"), OnConnect: func() { tools <- struct{}{} }})
	select {
	case <-tools:
	case <-time.After(20 * time.Second):
		t.Fatal("the reply tool's connection was not made through the socket")
	}
	ended := make(chan error, 1)
	seen := make(chan struct{}, 100)
	go func() {
		ended <- oc.Events(ctx, []string{"session.execution.succeeded"}, time.Minute, func(opencode.Event) { seen <- struct{}{} })
	}()
	time.Sleep(500 * time.Millisecond)
	if err := oc.Prompt(ctx, "ses_child", opencode.Prompt{ID: opencode.PromptID("$1"), Text: "hello", Delivery: "queue"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-seen:
	case <-time.After(30 * time.Second):
		t.Fatal("no event came through the socket")
	}

	// OpenCode stops, and a stranger takes its port at once.
	c.cmd.Process.Kill()
	var came atomic.Int32
	s := stranger(t, port, &came)
	defer s.Close()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Error("the event stream outlived OpenCode")
	}
	for range 20 {
		if info, err := oc.Info(ctx); err == nil {
			t.Fatalf("something answered in OpenCode's place: %+v", info)
		}
	}
	if n := came.Load(); n != 0 {
		t.Errorf("the stranger was sent %d requests", n)
	}
}

// A connection made in the moment between OpenCode's end and the
// supervisor's noticing it is not passed on either.
func TestAConnectionIsPassedOnOnlyToTheRunningOpenCode(t *testing.T) {
	dir := t.TempDir()
	for range 20 {
		port := freePort(t)
		c, err := startOpenCode(fakeRestrict(t, dir, true), fakeOpenCode(t, dir, ""), port, dir, []string{"PATH=/usr/bin:/bin"})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-c.serving:
		case <-time.After(20 * time.Second):
			t.Fatal("the stand-in does not serve")
		}
		if conn, err := c.dial(); err != nil {
			t.Fatalf("while it serves: %v", err)
		} else {
			conn.Close()
		}
		c.cmd.Process.Kill()
		var came atomic.Int32
		s := stranger(t, port, &came)
		if conn, err := c.dial(); err == nil {
			conn.Close()
			t.Fatal("a connection to a stranger was passed on")
		}
		s.Close()
		<-c.done
	}
}

// A first start whose port another program holds ends the box, with the
// reason, and does not offer terminals, which would pass for a good start.
func TestATakenPortEndsTheFirstStart(t *testing.T) {
	dir := t.TempDir()
	prog := filepath.Join(dir, "supervisor")
	if out, err := exec.Command("go", "build", "-o", prog, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	port := freePort(t)
	var came atomic.Int32
	s := stranger(t, port, &came)
	defer s.Close()
	os.WriteFile(filepath.Join(dir, "pw"), []byte("secret"), 0o600)
	cmd := exec.Command(prog)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "SUPERVISOR_OPENCODE=" + fakeOpenCode(t, dir, ""), "SUPERVISOR_PORT=" + port,
		"SUPERVISOR_PASSWORD_FILE=" + filepath.Join(dir, "pw"), "SUPERVISOR_WORKDIR=" + dir,
		"SUPERVISOR_RESTRICT=" + fakeRestrict(t, dir, true), "SUPERVISOR_ATTACH_SOCKET=" + filepath.Join(dir, "a"),
		"SUPERVISOR_TERMINAL_DIR=" + dir, "SUPERVISOR_TERMINAL_RUN=" + dir,
		"SUPERVISOR_SERVER_SOCKET=" + filepath.Join(dir, "s"), "SUPERVISOR_BRIDGE_UID=" + strconv.Itoa(os.Getuid())}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "OpenCode cannot start: another program listens on its port "+port) {
		t.Fatalf("ended with %v:\n%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(dir, "a")); err == nil {
		t.Error("terminals were offered")
	}
	if came.Load() != 0 {
		t.Error("the stranger was sent something")
	}
}

// On the bridge's socket, only the bridge's account is served, and only
// from outside the box: this test's own process is not outside.
func TestTheBridgesSocketRefusesOthers(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	c, err := startOpenCode(fakeRestrict(t, dir, true), fakeOpenCode(t, dir, ""), port, dir, []string{"PATH=/usr/bin:/bin"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.cmd.Process.Kill() })
	<-c.serving
	srv := &server{}
	srv.set(c)
	for i, uid := range []uint32{uint32(os.Getuid()), uint32(os.Getuid()) + 1} {
		sock := filepath.Join(dir, "b"+strconv.Itoa(i))
		if err := srv.forBridge(sock, uid); err != nil {
			t.Fatal(err)
		}
		// Refused, the connection is closed, which the client may meet at
		// any point: any error will do, and any answer is one too many.
		resp, err := opencode.NewOnSocket("http://127.0.0.1:"+port, "x", sock).HTTP.Get("http://127.0.0.1:" + port + "/")
		if err == nil {
			resp.Body.Close()
			t.Errorf("served for the account %d, with %s", uid, resp.Status)
		}
	}
}
