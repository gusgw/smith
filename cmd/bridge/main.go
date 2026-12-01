// Command bridge connects an agent's granted rooms to the agent. It talks to the agent's key holder over its socket and to OpenCode
// in the agent's box over HTTP.
//
// Settings come from the environment, which the service unit sets:
//
//	BRIDGE_AGENT              the agent's name
//	BRIDGE_STATE_DIR          the bridge's own folder
//	BRIDGE_KEYHOLDER_SOCKET   the key holder's socket
//	BRIDGE_OPENCODE_URL       OpenCode's address, such as http://127.0.0.1:4100
//	BRIDGE_OPENCODE_PASSWORD_FILE, or the systemd credential opencode-password
//	BRIDGE_DIRECTORY          the agent's working folder in the box
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"smith/internal/bridge"
	"smith/internal/name"
	"smith/internal/opencode"
	"smith/internal/version"

	"golang.org/x/sys/unix"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Printf("%s %s\n", name.Bridge(), version.Version)
		return
	}
	log.SetFlags(0)
	log.SetPrefix(name.Bridge() + ": ")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Print(err)
		os.Exit(1)
	}
}

func env(key string) (string, error) {
	v := os.Getenv(key)
	if v == "" {
		return "", fmt.Errorf("%s is not set", key)
	}
	return v, nil
}

func run(ctx context.Context) error {
	var cfg struct{ agent, state, socket, url, pwFile, dir string }
	var err error
	for _, s := range []struct {
		key string
		v   *string
	}{
		{"BRIDGE_AGENT", &cfg.agent}, {"BRIDGE_STATE_DIR", &cfg.state},
		{"BRIDGE_KEYHOLDER_SOCKET", &cfg.socket}, {"BRIDGE_OPENCODE_URL", &cfg.url},
		{"BRIDGE_DIRECTORY", &cfg.dir},
	} {
		if *s.v, err = env(s.key); err != nil {
			return err
		}
	}
	cfg.pwFile = os.Getenv("BRIDGE_OPENCODE_PASSWORD_FILE")
	if cfg.pwFile == "" {
		cfg.pwFile = filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "opencode-password")
	}
	pw, err := os.ReadFile(cfg.pwFile)
	if err != nil {
		return fmt.Errorf("reading OpenCode's password: %w", err)
	}

	// The version this bridge runs, for status and the doctor to compare.
	os.WriteFile(filepath.Join(cfg.state, "version"), []byte(version.Version+"\n"), 0o644)
	state, err := bridge.LoadState(cfg.state)
	if err != nil {
		return fmt.Errorf("reading the bridge's record: %w", err)
	}
	oc := opencode.New(cfg.url, strings.TrimSpace(string(pw)))
	agent := &bridge.OpenCode{C: oc, SessionID: name.Session(cfg.agent), Directory: cfg.dir}
	log.Printf("waiting for OpenCode at %s", cfg.url)
	if err := agent.Start(ctx, nil); err != nil {
		return fmt.Errorf("starting the agent's session: %w", err)
	}
	b := bridge.New(bridge.Config{Agent: cfg.agent, Command: name.Command(), Directory: cfg.dir,
		AllowsFile: os.Getenv("BRIDGE_ALLOWS_FILE"), Durable: func() error { return syncfs(cfg.state) }}, agent, state,
		bridge.OpenRecords(cfg.state, time.Now))
	b.Tick(ctx) // gives the session its standing permissions and current "run" allowances

	go oc.ServeTools(ctx, opencode.ToolServer{Name: "matrix", Directory: cfg.dir, Tools: []opencode.Tool{b.ReplyTool()},
		OnConnect: func() { log.Print("the reply tool is available to the agent"); b.ToolsConnected() }})
	events := make(chan bridge.Event, 64)
	go agent.Watch(ctx, events)

	for ctx.Err() == nil {
		kh, err := bridge.DialKeyHolder(ctx, cfg.socket)
		if err != nil {
			return err
		}
		log.Printf("connected to the key holder for %s", kh.Welcome.UserID)
		b.SetOwner(kh.Welcome.Owner)
		b.SetRoom(kh)
		b.Serve(ctx, kh, events)
		b.SetRoom(nil)
		kh.Close()
		if ctx.Err() == nil {
			log.Print("lost the key holder; reconnecting")
			time.Sleep(time.Second)
		}
	}
	return ctx.Err()
}

// syncfs writes to disk everything waiting on the filesystem that holds
// dir. OpenCode's database lives on the same filesystem as the bridge's own
// folder, beside it in the agent's record, so this makes OpenCode's
// acceptance of a message last through a power cut.
func syncfs(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd()))
}
