// Command bridge connects an agent's granted rooms to the agent. It talks
// to the agent's key holder over its socket, and in the agent's box to
// OpenCode over HTTP, or to Claude Code through the box's first program.
//
// Settings come from the environment, which the service unit sets:
//
//	BRIDGE_AGENT              the agent's name
//	BRIDGE_STATE_DIR          the bridge's own folder
//	BRIDGE_KEYHOLDER_SOCKET   the key holder's socket
//	BRIDGE_OPENCODE_URL       OpenCode's address, such as http://127.0.0.1:4100
//	BRIDGE_OPENCODE_SOCKET    the socket through which OpenCode is reached,
//	                          and nothing else that may listen at its address;
//	                          unset only for a box started by an older release
//	BRIDGE_OPENCODE_PASSWORD_FILE, or the systemd credential opencode-password
//	BRIDGE_CLAUDE_SOCKET      for an agent that runs Claude Code, in place of
//	                          the three above: the socket of the box's first
//	                          program, through which Claude Code is reached
//	BRIDGE_DIRECTORY          the agent's working folder in the box
//	BRIDGE_MODEL              the agent's model, which its conversation is
//	                          switched to at every start (optional)
//	BRIDGE_PIN                the hosts the model is pinned to, in words, if any
//	BRIDGE_ALLOWS_FILE        the owner's standing permissions (optional)
//	BRIDGE_FOLDERS_FILE       the folders the owner has granted (optional)
//	BRIDGE_BACKLOG_MESSAGES   how many waiting messages make a backlog, and
//	BRIDGE_BACKLOG_MINUTES    how long a wait does; 0 or unset for the defaults
//	BRIDGE_SHARED_FILE        the rooms shared with other agents, and those
//	                          agents (optional)
//	BRIDGE_SHARED_MESSAGES    how many messages agents may send each other
//	BRIDGE_SHARED_PAIR        after one message of the owner's in such a room,
//	BRIDGE_SHARED_MINUTES     how many any two of them, and for how long; 0 or
//	                          unset for the defaults
//	BRIDGE_INBOX_DIR          where to put the owner's files for the box (optional)
//	BRIDGE_INBOX_DAYS         how long one is kept; 0 or unset for the default
//	BRIDGE_OUTBOX_DIR         where the agent puts files for the owner, and
//	BRIDGE_SEND_DIR           where to leave them for the key holder (optional)
//	BRIDGE_MAX_FILE_BYTES     the largest file sent; 0 or unset for the default
//	BRIDGE_SECRETS_FILE       the granted secrets, which no file sent may hold
//	BRIDGE_JUDGE_SOCKET       the socket of the agent's judge, which records what
//	                          it would have decided about each request (optional)
//	BRIDGE_SPEECH_ENDPOINT    the speech-to-text endpoint for voice messages,
//	BRIDGE_SPEECH_MODEL       its model and, if it needs one, the file holding
//	BRIDGE_SPEECH_TOKEN_FILE  its key; without an endpoint, none is transcribed
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"smith/internal/box"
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

// watched is an agent that tells the bridge what happens.
type watched interface {
	bridge.Agent
	Watch(ctx context.Context, out chan<- bridge.Event)
}

func run(ctx context.Context) error {
	var cfg struct{ agent, state, socket, dir string }
	var err error
	for _, s := range []struct {
		key string
		v   *string
	}{
		{"BRIDGE_AGENT", &cfg.agent}, {"BRIDGE_STATE_DIR", &cfg.state},
		{"BRIDGE_KEYHOLDER_SOCKET", &cfg.socket}, {"BRIDGE_DIRECTORY", &cfg.dir},
	} {
		if *s.v, err = env(s.key); err != nil {
			return err
		}
	}
	// The version this bridge runs, for status and the doctor to compare.
	os.WriteFile(filepath.Join(cfg.state, "version"), []byte(version.Version+"\n"), 0o644)
	state, err := bridge.LoadState(cfg.state)
	if err != nil {
		return fmt.Errorf("reading the bridge's record: %w", err)
	}
	// Exactly one of these is the agent's.
	var oc *bridge.OpenCode
	var claude *bridge.Claude
	var agent watched
	program := "OpenCode"
	durable := func() error { return syncfs(cfg.state) }
	if sock := os.Getenv("BRIDGE_CLAUDE_SOCKET"); sock != "" {
		claude = &bridge.Claude{Socket: sock}
		if err := claude.Load(cfg.state); err != nil {
			return fmt.Errorf("reading the record of Claude Code's conversation: %w", err)
		}
		// Its record is the bridge's own, and is on disk once it is written.
		agent, program, durable = claude, "Claude Code", nil
	} else {
		if oc, err = openCode(ctx, cfg.agent, cfg.dir); err != nil {
			return err
		}
		agent = oc
	}
	// A setting that is not a number is as if unset.
	messages, _ := strconv.Atoi(os.Getenv("BRIDGE_BACKLOG_MESSAGES"))
	minutes, _ := strconv.Atoi(os.Getenv("BRIDGE_BACKLOG_MINUTES"))
	sharedMessages, _ := strconv.Atoi(os.Getenv("BRIDGE_SHARED_MESSAGES"))
	sharedPair, _ := strconv.Atoi(os.Getenv("BRIDGE_SHARED_PAIR"))
	sharedMinutes, _ := strconv.Atoi(os.Getenv("BRIDGE_SHARED_MINUTES"))
	days, _ := strconv.Atoi(os.Getenv("BRIDGE_INBOX_DAYS"))
	maxFile, _ := strconv.ParseInt(os.Getenv("BRIDGE_MAX_FILE_BYTES"), 10, 64)
	var speech *bridge.Speech
	if endpoint := os.Getenv("BRIDGE_SPEECH_ENDPOINT"); endpoint != "" {
		speech = &bridge.Speech{Endpoint: endpoint, Model: os.Getenv("BRIDGE_SPEECH_MODEL"), TokenFile: os.Getenv("BRIDGE_SPEECH_TOKEN_FILE")}
		log.Printf("voice messages are transcribed at %s", endpoint)
	}
	b := bridge.New(bridge.Config{Agent: cfg.agent, Command: name.Command(), Directory: cfg.dir, Pin: os.Getenv("BRIDGE_PIN"), Program: program,
		AllowsFile: os.Getenv("BRIDGE_ALLOWS_FILE"), FoldersFile: os.Getenv("BRIDGE_FOLDERS_FILE"),
		BacklogMessages: messages, BacklogAge: time.Duration(minutes) * time.Minute,
		SharedFile: os.Getenv("BRIDGE_SHARED_FILE"), SharedMessages: sharedMessages, SharedPair: sharedPair,
		SharedLife: time.Duration(sharedMinutes) * time.Minute,
		InboxDir:   os.Getenv("BRIDGE_INBOX_DIR"), InboxBox: box.Inbox, InboxDays: days, Speech: speech,
		OutboxDir: os.Getenv("BRIDGE_OUTBOX_DIR"), OutboxBox: box.Outbox, SendDir: os.Getenv("BRIDGE_SEND_DIR"),
		MaxFileBytes: maxFile, SecretsFile: os.Getenv("BRIDGE_SECRETS_FILE"),
		JudgeSocket: os.Getenv("BRIDGE_JUDGE_SOCKET"),
		Durable:     durable}, agent, state,
		bridge.OpenRecords(cfg.state, time.Now))
	if os.Getenv("BRIDGE_JUDGE_SOCKET") != "" {
		log.Print("each request is also given to the judge, which records what it would have decided and decides nothing")
	}
	b.Tick(ctx) // gives the session its standing permissions and current "run" allowances

	tools := []opencode.Tool{b.ReplyTool()}
	if os.Getenv("BRIDGE_OUTBOX_DIR") != "" && os.Getenv("BRIDGE_SEND_DIR") != "" {
		tools = append(tools, b.FileTool())
	}
	if claude != nil {
		// The channel offers them for as long as Claude Code runs.
		claude.Tools = tools
		b.ToolsConnected()
	} else {
		go oc.C.ServeTools(ctx, opencode.ToolServer{Name: "matrix", Directory: cfg.dir, Tools: tools,
			OnConnect: func() { log.Print("the reply tool is available to the agent"); b.ToolsConnected() }})
	}
	events := make(chan bridge.Event, 64)
	go agent.Watch(ctx, events)

	for ctx.Err() == nil {
		kh, err := bridge.DialKeyHolder(ctx, cfg.socket)
		if err != nil {
			return err
		}
		log.Printf("connected to the key holder for %s", kh.Welcome.UserID)
		b.SetOwner(kh.Welcome.Owner)
		b.SetKeyHolder(kh.Welcome.UserID, kh.Welcome.Shared)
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

// openCode waits for the agent's OpenCode, and begins or takes up the
// agent's conversation there.
func openCode(ctx context.Context, agent, dir string) (*bridge.OpenCode, error) {
	url, err := env("BRIDGE_OPENCODE_URL")
	if err != nil {
		return nil, err
	}
	file := os.Getenv("BRIDGE_OPENCODE_PASSWORD_FILE")
	if file == "" {
		file = filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "opencode-password")
	}
	pw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("reading OpenCode's password: %w", err)
	}
	c := opencode.New(url, strings.TrimSpace(string(pw)))
	if sock := os.Getenv("BRIDGE_OPENCODE_SOCKET"); sock != "" {
		c = opencode.NewOnSocket(url, strings.TrimSpace(string(pw)), sock)
	}
	oc := &bridge.OpenCode{C: c, SessionID: name.Session(agent), Directory: dir, Model: os.Getenv("BRIDGE_MODEL")}
	log.Printf("waiting for OpenCode at %s", url)
	if err := oc.Start(ctx, nil); err != nil {
		return nil, fmt.Errorf("starting the agent's session: %w", err)
	}
	return oc, nil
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
