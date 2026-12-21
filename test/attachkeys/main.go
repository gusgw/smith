// Command attachkeys attaches to an agent's terminal service as the attach
// command does, but without a terminal: it sends keys at set times and
// prints what OpenCode's interface drew, for tests.
//
//	attachkeys [-program NAME] SOCKET SECONDS [AFTER:KEYS ...]
//
// With -program it asks for that program, such as the shell, as `shell`
// does. Each AFTER:KEYS sends KEYS that many seconds after attaching; in
// KEYS, ^X is the control key with X and ^M is Enter. It detaches after
// SECONDS.
package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"smith/internal/attach"
)

const rows, cols = 50, 200

func main() {
	program := flag.String("program", "", "the program to ask for, in place of the box's usual one")
	flag.Parse()
	args := flag.Args()
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: attachkeys [-program NAME] SOCKET SECONDS [AFTER:KEYS ...]")
		os.Exit(2)
	}
	total, err := strconv.ParseFloat(args[1], 64)
	if err != nil {
		fmt.Fprintln(os.Stderr, "attachkeys: SECONDS is not a number")
		os.Exit(2)
	}
	type step struct {
		after float64
		keys  []byte
	}
	var steps []step
	for _, a := range args[2:] {
		at, keys, ok := strings.Cut(a, ":")
		after, err := strconv.ParseFloat(at, 64)
		if !ok || err != nil {
			fmt.Fprintf(os.Stderr, "attachkeys: %q is not AFTER:KEYS\n", a)
			os.Exit(2)
		}
		steps = append(steps, step{after, control(keys)})
	}
	c, err := net.Dial("unix", args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "attachkeys:", err)
		os.Exit(1)
	}
	defer c.Close()
	if *program != "" {
		attach.WriteFrame(c, attach.Program, []byte(*program))
	}
	attach.WriteFrame(c, attach.Term, []byte("xterm-256color"))
	attach.WriteFrame(c, attach.Resize, attach.ResizePayload(rows, cols))
	start := time.Now()
	for _, s := range steps {
		time.AfterFunc(time.Duration(s.after*float64(time.Second)), func() { attach.WriteFrame(c, attach.Data, s.keys) })
	}
	c.SetReadDeadline(start.Add(time.Duration(total * float64(time.Second))))
	for {
		kind, p, err := attach.ReadFrame(c)
		if err != nil {
			return // the time is up, or the interface ended
		}
		switch kind {
		case attach.Data:
			os.Stdout.Write(p)
		case attach.Exit:
			return
		}
	}
}

// control turns ^X in keys into the control key with X.
func control(keys string) []byte {
	var out []byte
	for i := 0; i < len(keys); i++ {
		if keys[i] == '^' && i+1 < len(keys) {
			i++
			out = append(out, keys[i]&0x1f)
			continue
		}
		out = append(out, keys[i])
	}
	return out
}
