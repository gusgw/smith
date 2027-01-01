package cli

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"smith/internal/attach"
	"smith/internal/name"
)

// An agent that runs a program of its owner's has one lasting terminal,
// which attach joins. Leaving it must not end the program, so nothing
// that is typed can be a way out except a key kept for that: Ctrl-],
// pressed three times within a second, as a container of systemd's own is
// left. Everything else that is typed goes to the program.

// leaveKey is Ctrl-], in whichever form the terminal sends it.
const leaveKey = attach.Press(']')

// leaveWithin is the time in which the three presses must fall.
const leaveWithin = time.Second

// lasting follows one attachment to a box's lasting terminal.
type lasting struct {
	agent string
	// greeted is set once the box has said that this is its lasting
	// terminal, and left once the owner has asked to leave.
	greeted, left atomic.Bool

	mu sync.Mutex
	// modes are the settings the program has made in this terminal, which
	// are undone when it is left.
	modes attach.Modes
	// keys finds the presses in what is typed; presses counts the leave
	// key, and first is when the count began.
	keys    attach.Keys
	presses int
	first   time.Time
}

// hello takes the box's greeting, which names what runs there, and tells
// the owner how to leave. The terminal is raw by now, so the line is ended
// in full.
func (l *lasting) hello(what string, w io.Writer) {
	l.greeted.Store(true)
	runs := ""
	if what != "" {
		runs = ", which runs " + what
	}
	fmt.Fprintf(w, "Attached to %s%s. To leave it running, press Ctrl-] three times within a second.\r\n", l.agent, runs)
}

// leaves reports whether what was typed asks to leave: the third press of
// the leave key within the time, with nothing else typed between.
func (l *lasting) leaves(typed []byte, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range l.keys.Presses(typed) {
		switch {
		case k != leaveKey:
			l.presses = 0
		case l.presses == 0 || now.Sub(l.first) > leaveWithin:
			l.presses, l.first = 1, now
		default:
			if l.presses++; l.presses >= 3 {
				l.presses = 0
				return true
			}
		}
	}
	return false
}

// shown follows what the program writes to this terminal.
func (l *lasting) shown(p []byte) {
	l.mu.Lock()
	l.modes.Write(p)
	l.mu.Unlock()
}

// restore is what puts the owner's terminal back as it was before the
// program made its settings there: the alternate screen left, the mouse
// and the like switched off.
func (l *lasting) restore() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.modes.Reset()
}

// ended is what attach answers when the lasting terminal's connection has
// ended: nothing more if the owner left. Otherwise the box closed it:
// because the agent was stopped or its box ended, or because this terminal
// took nothing for some seconds while the program wrote, as one that is
// paused does, and was let go so as not to hold the program up.
func (l *lasting) ended(out io.Writer) error {
	if l.left.Load() {
		fmt.Fprintf(out, "\nLeft %s running. To return to it: %s attach %s\n", l.agent, name.Command(), l.agent)
		return nil
	}
	return fail(fmt.Sprintf("the box closed the terminal of %s: the agent was stopped, its box ended, or this terminal was paused while the program wrote to it", l.agent),
		"see "+name.Command()+" status; if "+l.agent+" is running, attach again, and otherwise start it with "+name.Command()+" start "+l.agent)
}
