// Command rootd is the root service: the only part of the program with root.
// It starts and stops boxes on request and keeps each
// agent's grant record. Its socket is either the one systemd passes, or a
// path only root and the program's group may use.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"smith/internal/config"
	"smith/internal/engine"
	"smith/internal/name"
	"smith/internal/rootd"
	"smith/internal/units"
	"smith/internal/version"
)

// Exit codes on which systemd does not restart the service.
const exitConfig = 78

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Printf("%s %s\n", name.RootService(), version.Version)
		return
	}
	log.SetFlags(0)
	log.SetPrefix(name.RootService() + ": ")
	if len(os.Args) > 1 && os.Args[1] == engine.InBoxCommand {
		if err := engine.InBox(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	cfgPath := flag.String("config", name.ConfigFile(), "the configuration file")
	socket := flag.String("socket", units.RootSocket(), "the socket, unless systemd passes one")
	state := flag.String("state", name.StateDir(), "the state folder")
	run := flag.String("run", name.RuntimeDir(), "the folder for each box's fresh root")
	group := flag.String("group", name.Group(), "the group whose members may use the service")
	checkOnly := flag.Bool("check", false, "check the configuration and stop")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Print(err)
		os.Exit(exitConfig)
	}
	if *checkOnly {
		fmt.Println("the configuration has no problems")
		return
	}
	g, err := user.LookupGroup(*group)
	if err != nil {
		log.Printf("the group %s does not exist; run setup to create it", *group)
		os.Exit(exitConfig)
	}
	gid, _ := strconv.Atoi(g.Gid)
	l, err := listen(*socket, gid)
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
	self, err := os.Executable()
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
	s := &rootd.Server{
		Engine:   engine.Nspawn{R: engine.Exec{}, Graceful: name.Supervisor()},
		StateDir: *state, RunDir: *run, GroupID: gid, Config: cfg,
		// The supervisor is installed beside the root service.
		Supervisor: filepath.Join(filepath.Dir(self), name.Supervisor()),
		Restrict:   filepath.Join(filepath.Dir(self), name.Restrict()),
		TokensDir:  filepath.Join(name.ConfigDir(), "tokens"),
		Accounts:   rootd.SystemAccounts{R: engine.Exec{}},
		Units:      engine.Exec{},
		StartCheck: rootd.DefaultStartCheck,
		LibDir:     filepath.Dir(self),
		InBox:      rootd.InBox,
		Users:      func(uid uint32) (*user.User, error) { return user.LookupId(strconv.FormatUint(uint64(uid), 10)) },

		CoversChanged: make(chan struct{}, 1),
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go s.KeepCovered(ctx)
	log.Printf("serving on %s", l.Addr())
	if err := s.Serve(ctx, l); err != nil && !errors.Is(err, context.Canceled) {
		log.Print(err)
		os.Exit(1)
	}
}

// listen takes the socket systemd passes, or makes one at path that only
// root and the group may use.
func listen(path string, gid int) (*net.UnixListener, error) {
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) && os.Getenv("LISTEN_FDS") == "1" {
		f := os.NewFile(3, "socket")
		l, err := net.FileListener(f)
		if err != nil {
			return nil, err
		}
		ul, ok := l.(*net.UnixListener)
		if !ok {
			return nil, errors.New("the socket systemd passed is not a local socket")
		}
		return ul, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	os.Remove(path)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chown(path, 0, gid); err != nil && os.Getuid() == 0 {
		return nil, err
	}
	return l, os.Chmod(path, 0o660)
}
