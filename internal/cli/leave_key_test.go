package cli

import (
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"smith/internal/attach"
	"smith/internal/name"
)

// asked is a program's request that the terminal report keys in the form
// that kitty, foot, Ghostty, Alacritty, WezTerm, iTerm2, Windows Terminal and
// xterm.js share (https://sw.kovidgoyal.net/kitty/keyboard-protocol/).
var asked = regexp.MustCompile(`\x1b\[>[1-9][0-9]*u`)

// Ctrl-] pressed three times leaves the program running at whatever
// terminal the owner sits, whatever the program has asked of it. Claude
// Code, started while a terminal is attached that knows the newer keyboard
// protocol, asks for it with "\x1b[>5u" (seen with release 2.1.352), and so
// does the box for each terminal that arrives later. Such a terminal then
// reports Ctrl-] as "\x1b[93;5u", and no longer as the byte 0x1d. This test
// is such a terminal: it sends the key in the form that it was last asked
// for.
func TestTheProgramIsLeftWhateverKeyboardProtocolItAskedFor(t *testing.T) {
	program, programSock := aTerminal(t, "a test program")
	sh := exec.Command("sh", "-c", `printf '\033[?1049h\033[<u\033[>5u\033[>4;2m'; while read line; do echo "heard $line"; done`)
	sh.Env = []string{"PATH=/usr/bin:/bin"}
	if err := program.Start(sh); err != nil {
		t.Fatal(err)
	}
	defer func() { sh.Process.Kill(); sh.Wait() }()

	owners, ownersSock := aTerminal(t, "")
	command := exec.Command(os.Args[0], "-test.run=^TestAttachAsTheOwner$")
	command.Env = append(os.Environ(), "ATTACH_AS_THE_OWNER="+programSock, "TERM=xterm-256color")
	if err := owners.Start(command); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- command.Wait() }()
	me := watch(t, ownersSock)
	me.until("press Ctrl-] three times within a second.")
	me.types("hello\r")
	me.until("heard hello")

	key := "\x1d"
	if asked.MatchString(me.seen.String()) {
		key = "\x1b[93;5u"
	}
	for range 3 {
		me.types(key)
		time.Sleep(100 * time.Millisecond)
	}
	me.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	for want := "Left job running. To return to it: " + name.Command() + " attach job"; !strings.Contains(me.seen.String(), want); {
		kind, p, err := attach.ReadFrame(me.c)
		if e, ok := err.(net.Error); ok && e.Timeout() {
			t.Fatalf("Ctrl-], sent three times as %q, did not leave the program: the attach command goes on, and the owner cannot leave", key)
		}
		if err != nil {
			t.Fatal(err)
		}
		if kind == attach.Data {
			me.seen.Write(p)
		}
	}
	if err := <-ended; err != nil {
		t.Fatalf("the attach command ended with %v", err)
	}
}
