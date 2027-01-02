// Command judge is an agent's judge: it records what it would have decided
// about each of the agent's permission requests, and decides none. It
// listens on a socket for the agent's bridge, and asks a model at the
// configured endpoint, which is the only place on the network it reaches.
//
// Settings come from the environment, which the root service sets:
//
//	JUDGE_AGENT        the agent's name, for the log
//	JUDGE_STATE_DIR    the judge's own folder: its record and its state
//	JUDGE_SOCKET       where to listen for the bridge
//	JUDGE_BRIDGE_UID   the only user id that is answered: the bridge's
//	JUDGE_SESSION      names this run of the agent; the counts of refusals
//	                   begin afresh when it changes
//	JUDGE_ENDPOINT     the model endpoint's address, ending in /v1
//	JUDGE_API          its form: openai, which is the default, or anthropic
//	JUDGE_MODEL        the model's name there
//	JUDGE_KEY_FILE     the judge's own key; unset if the endpoint needs none
//	JUDGE_ADDRESSES    the endpoint's addresses, with commas between: the
//	                   only ones the judge connects to; unset to use its name
//	JUDGE_BUDGET       the tokens it may use in a month; 0 or unset for the default
//	JUDGE_DEADLINE     how many seconds the model has to answer; 0 or unset
//	                   for the default
//
// Run as "judge addresses HOST", it prints the addresses of a host, one to
// a line, and ends: the root service asks this of the judge's own account,
// since the root service itself makes no connection to any network.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"smith/internal/judge"
	"smith/internal/name"
	"smith/internal/version"
)

// Exit codes on which systemd does not restart the service.
const exitConfig = 78

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Printf("%s %s\n", name.Judge(), version.Version)
		return
	}
	log.SetFlags(0)
	log.SetPrefix(name.Judge() + ": ")
	if len(os.Args) == 3 && os.Args[1] == "addresses" {
		if err := addresses(os.Stdout, os.Args[2]); err != nil {
			log.Print(err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Print(err)
		var bad *badSetting
		if errors.As(err, &bad) {
			os.Exit(exitConfig)
		}
		os.Exit(1)
	}
}

// addresses prints the addresses that a host's name stands for.
func addresses(w io.Writer, host string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	found, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("looking up %s: %w", host, err)
	}
	for _, a := range found {
		fmt.Fprintln(w, a.IP.String())
	}
	return nil
}

// badSetting is a setting that restarting will not mend.
type badSetting struct{ err error }

func (b *badSetting) Error() string { return b.err.Error() }

func run(ctx context.Context) error {
	need := func(key string) (string, error) {
		v := os.Getenv(key)
		if v == "" {
			return "", &badSetting{fmt.Errorf("%s is not set", key)}
		}
		return v, nil
	}
	var dir, socket, endpoint, model string
	var err error
	for _, s := range []struct {
		key string
		v   *string
	}{{"JUDGE_STATE_DIR", &dir}, {"JUDGE_SOCKET", &socket}, {"JUDGE_ENDPOINT", &endpoint}, {"JUDGE_MODEL", &model}} {
		if *s.v, err = need(s.key); err != nil {
			return err
		}
	}
	e := &judge.Endpoint{URL: endpoint, API: os.Getenv("JUDGE_API"), Model: model, KeyFile: os.Getenv("JUDGE_KEY_FILE")}
	if list := os.Getenv("JUDGE_ADDRESSES"); list != "" {
		e.Addresses = strings.Split(list, ",")
	}
	if err := e.Prepare(); err != nil {
		return &badSetting{err}
	}
	// A setting that is not a number is as if unset.
	budget, _ := strconv.Atoi(os.Getenv("JUDGE_BUDGET"))
	seconds, _ := strconv.Atoi(os.Getenv("JUDGE_DEADLINE"))
	uid := -1
	if v := os.Getenv("JUDGE_BRIDGE_UID"); v != "" {
		if uid, err = strconv.Atoi(v); err != nil || uid < 0 {
			return &badSetting{fmt.Errorf("JUDGE_BRIDGE_UID %q is not a user id", v)}
		}
	}
	j, err := judge.New(judge.Settings{Dir: dir, Session: os.Getenv("JUDGE_SESSION"), Budget: budget,
		Deadline: time.Duration(seconds) * time.Second, Ask: e.Ask, Log: log.Printf})
	if err != nil {
		return err
	}
	l, err := judge.Listen(socket)
	if err != nil {
		return fmt.Errorf("listening for the bridge: %w", err)
	}
	log.Printf("recording what would be decided for %s, and deciding nothing; the model is %s at %s", os.Getenv("JUDGE_AGENT"), model, endpoint)
	return j.Serve(ctx, l, uid)
}
