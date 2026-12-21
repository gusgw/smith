// Command sshfilter is one agent's ssh agent, a filter in front of the
// owner's own (internal/sshfilter). It runs as the owner, as a user
// service, so that it can reach the owner's ssh agent, and listens in the
// folder the root service binds into the agent's box.
package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"smith/internal/name"
	"smith/internal/signing"
	"smith/internal/sshfilter"
	"smith/internal/units"
	"smith/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Printf("%s %s\n", name.SSHFilter(), version.Version)
		return
	}
	log.SetFlags(0)
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "usage: %s AGENT\n", name.SSHFilter())
		os.Exit(2)
	}
	agent := os.Args[1]
	log.SetPrefix(name.SSHFilter() + "@" + agent + ": ")
	if err := run(agent); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(agent string) error {
	dir := units.SSHDir(agent)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s does not exist; start the agent with %s start %s first", dir, name.Command(), agent)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	sock := filepath.Join(dir, units.SSHSocketName)
	os.Remove(sock)
	syscall.Umask(0o077)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	f := &sshfilter.Filter{
		Upstream:  sshfilter.OwnerAgent,
		Granted:   func() ([]string, error) { return granted(agent) },
		SSHDir:    filepath.Join(home, ".ssh"),
		KeyStates: sshfilter.GPGKeyStates,
		Signing:   func() (ed25519.PrivateKey, error) { return ownKey(agent) },
		Log:       log.Default(),
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() { <-ctx.Done(); l.Close() }()
	if up, err := sshfilter.OwnerAgent(); err == nil {
		log.Printf("serving on %s, in front of %s", sock, up)
	} else {
		log.Printf("serving on %s; %v yet, so no keys are offered until one starts", sock, err)
	}
	err = f.Serve(l)
	os.Remove(sock)
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	return err
}

// granted reads the agent's ssh-key grants from the list the root service
// writes beside the agent's record, readable by the owner's group, at
// every request, so that a grant or a revoke applies at once. Reading a
// file, rather than asking the root service, works even when the owner's
// service manager started before the owner joined the program's group.
func granted(agent string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(units.AgentDir(agent), "ssh-keys"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

// ownKey reads the agent's own signing key while the sign grant stands, as
// the root service records it beside the agent's record, at every request,
// so that a revoke applies at once. Without the grant it returns nil.
func ownKey(agent string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(filepath.Join(units.AgentDir(agent), "signing"))
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return nil, nil
	}
	return signing.Load(units.SigningDir(agent))
}
