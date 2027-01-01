package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"smith/internal/attach"
	"smith/internal/box"
	"smith/internal/channel"
	"smith/internal/version"
)

// An agent that runs Claude Code can be joined to Matrix. The supervisor
// then keeps the hub between Claude Code and the bridge (channel.Hub), and
// is the program that Claude Code starts to speak with it: "channel" for its
// messages, and "hook" to tell what happens. Its settings are, besides the
// others of such a box,
//
//	SUPERVISOR_SERVER_SOCKET   where to serve the bridge
//	SUPERVISOR_BRIDGE_UID      the bridge's account, which alone is served

// runChannel is the program that Claude Code starts for its channel.
func runChannel(in io.Reader, out io.Writer) int {
	token, err := os.ReadFile(box.ChannelToken)
	if err == nil {
		err = channel.Serve(box.ChannelSocket, strings.TrimSpace(string(token)), version.Version, in, out)
	}
	if err != nil {
		log.Printf("the channel to your owner: %v", err)
		return 1
	}
	return 0
}

// runHook is the program that Claude Code starts when something happens. It
// answers Claude Code only when that asks something, and a failure stops
// nothing there.
func runHook(in io.Reader, out io.Writer) int {
	token, err := os.ReadFile(box.ChannelToken)
	if err == nil {
		err = channel.Tell(box.ChannelSocket, strings.TrimSpace(string(token)), in, out)
	}
	if err != nil {
		log.Printf("telling the bridge what happened: %v", err)
		return 1
	}
	return 0
}

// serveChannel opens the hub, if the box has a bridge: inside for what
// Claude Code starts, and outside for the bridge.
func serveChannel(term *attach.Terminal) error {
	outside := os.Getenv("SUPERVISOR_SERVER_SOCKET")
	if outside == "" {
		return nil
	}
	uid, err := bridgeUID()
	if err != nil {
		return err
	}
	token, err := os.ReadFile(box.ChannelToken)
	if err != nil {
		return err
	}
	// Esc stops what Claude Code does, as the owner would at the terminal.
	h := channel.NewHub(strings.TrimSpace(string(token)), func() error { return term.Type([]byte{0x1b}) }, log.Printf)
	in, err := listen(box.ChannelSocket, 0o600)
	if err != nil {
		return err
	}
	out, err := listen(outside, 0o666)
	if err != nil {
		return err
	}
	go h.ServeInside(in)
	go h.ServeBridge(out, func(c net.Conn) error { return fromBridge(c, uid) })
	return nil
}

func listen(sock string, mode os.FileMode) (net.Listener, error) {
	os.Remove(sock)
	old := syscall.Umask(0o077)
	l, err := net.Listen("unix", sock)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	return l, os.Chmod(sock, mode)
}

// goesOn reports whether Claude Code has a conversation to go on with: asked
// to go on with none, it would end at once.
func goesOn(spec box.ProgramSpec) bool {
	if spec.Conversations == "" {
		return false
	}
	found, _ := filepath.Glob(filepath.Join(escapeGlob(spec.Conversations), "*.jsonl"))
	return len(found) > 0
}

func escapeGlob(s string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(s)
}

// fromBridge says why a connection is not the bridge's, or returns nil. Any
// account may connect that can reach the socket, which its folder decides.
func fromBridge(c net.Conn, bridge uint32) error {
	peer, err := attach.Peer(c)
	if err != nil {
		return err
	}
	if peer.Uid != bridge || peer.Pid != 0 {
		return fmt.Errorf("it came from process %d of the account %d, which is not the bridge", peer.Pid, peer.Uid)
	}
	return nil
}
