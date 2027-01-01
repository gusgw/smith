package attach

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
)

// The settings a program makes are followed however its output is cut into
// pieces, and are given back in the order a terminal needs: the alternate
// screen first when arriving, and last when leaving.
func TestSettingsAreFollowedAcrossPieces(t *testing.T) {
	out := "hello\x1b[?1049h\x1b[?25l\x1b[?1000;1006h\x1b=\x1b[?2026hdrawn\x1b[?2026l\x1b[2 q"
	for _, size := range []int{1, 2, 3, 7, len(out)} {
		var m Modes
		for i := 0; i < len(out); i += size {
			m.Write([]byte(out[i:min(i+size, len(out))]))
		}
		if !m.AltScreen() {
			t.Fatalf("in pieces of %d: the alternate screen was missed", size)
		}
		state := string(m.State())
		if want := "\x1b[?1049h\x1b[?25l\x1b[?1000h\x1b[?1006h\x1b=\x1b[2 q"; state != want {
			t.Errorf("in pieces of %d: state %q, want %q", size, state, want)
		}
		reset := string(m.Reset())
		if want := "\x1b>\x1b[0 q\x1b[?25h\x1b[?1000l\x1b[?1006l\x1b[0m\x1b[?1049l"; reset != want {
			t.Errorf("in pieces of %d: reset %q, want %q", size, reset, want)
		}
	}
}

// A terminal is never told to leave the alternate screen unless it is on
// it, because a terminal on its ordinary screen would move its cursor to
// where it once was.
func TestStateNeverLeavesTheAlternateScreen(t *testing.T) {
	var m Modes
	m.Write([]byte("\x1b[?1049h\x1b[?2004hpicture\x1b[?1049l$ "))
	if m.AltScreen() {
		t.Fatal("still on the alternate screen")
	}
	if state := string(m.State()); state != "\x1b[?2004h" {
		t.Errorf("state %q", state)
	}
	if reset := string(m.Reset()); reset != "\x1b[?2004l\x1b[0m" {
		t.Errorf("reset %q", reset)
	}
}

// What a program asked of the keyboard is given to a terminal that
// arrives, and taken back, by as many steps, from one that leaves.
func TestTheKeyboardsProtocolIsCarriedAndTakenBack(t *testing.T) {
	var m Modes
	m.Write([]byte("\x1b[>1u\x1b[>5u\x1b[<u\x1b[>3u\x1b[>4;2m"))
	if state := string(m.State()); state != "\x1b[>4;2m\x1b[>1u\x1b[>3u" {
		t.Errorf("state %q", state)
	}
	if reset := string(m.Reset()); reset != "\x1b[<2u\x1b[>4m\x1b[0m" {
		t.Errorf("reset %q", reset)
	}
	// A full reset by the program ends them all.
	m.Write([]byte("\x1bc"))
	if state := string(m.State()); state != "" {
		t.Errorf("after a full reset, state %q", state)
	}
}

// What is shown again to a terminal that arrives keeps the text, its
// colours and its movements, and leaves out everything that would make the
// terminal answer, ring, change its window's title or clipboard, or lose
// the lines scrolled off its top.
func TestAnArrivingTerminalIsNotAskedQuestions(t *testing.T) {
	keep := []string{"one\r\n", "\x1b[31mred\x1b[0m", "\x1b[2A\x1b[K", "\x1b[?1049h", "\x1b(B", "\x1b7", "two\ttabbed\b", "\x1b[2J\x1b[H", "\x1b[u"}
	drop := []string{
		"\x1b[6n", "\x1b[5n", "\x1b[?6n", // where the cursor is
		"\x1b[c", "\x1b[>c", "\x1b[=c", "\x1bZ", // what the terminal is
		"\x1b[?u", "\x1b[>1u", "\x1b[<u", "\x1b[>4;2m", "\x1b[>q", // the keyboard, and the terminal's name
		"\x1b[?1049$p", "\x1b[!p", "\x1bc", // a mode asked after, and resets
		"\x1b[18t", "\x1b[8;24;80t", // the window
		"\x1b]0;a title\x07", "\x1b]52;c;aGVsbG8=\x1b\\", "\x1b]11;?\x07", // the title, the clipboard, a colour asked after
		"\x1bP+q544e\x1b\\", "\x1b_Ga=q\x1b\\", // capabilities asked after, and a picture
		"\x07", "\x05", "\x1b[3J",
	}
	var all strings.Builder
	for i := range max(len(keep), len(drop)) {
		if i < len(keep) {
			all.WriteString(keep[i])
		}
		if i < len(drop) {
			all.WriteString(drop[i])
		}
	}
	if got, want := string(replayable([]byte(all.String()))), strings.Join(keep, ""); got != want {
		t.Errorf("shown again:\n%q\nwant:\n%q", got, want)
	}
}

// A control string that is never ended does not swallow what follows for
// ever: an escape that is not its end begins a new sequence.
func TestABrokenControlStringEndsAtTheNextSequence(t *testing.T) {
	if got := string(replayable([]byte("a\x1b]0;title\x1b[31mb"))); got != "a\x1b[31mb" {
		t.Errorf("got %q", got)
	}
}

// However many settings a program makes, and however large their numbers,
// what is kept of them is bounded, since all of it is written again to
// every terminal that arrives or leaves.
func TestWhatIsFollowedIsBounded(t *testing.T) {
	var m Modes
	for n := range 5000 {
		m.Write([]byte("\x1b[?" + strconv.Itoa(n+1) + "h\x1b[>" + strconv.Itoa(n) + "u"))
	}
	m.Write([]byte("\x1b[?123456789h\x1b[99999 q\x1b[>4;99999m"))
	if state := m.State(); len(state) > 1200 || bytes.Contains(state, []byte("123456789")) || bytes.Contains(state, []byte("99999")) {
		t.Errorf("the state is %d bytes: %q", len(state), state)
	}
	if reset := m.Reset(); len(reset) > 1200 {
		t.Errorf("the reset is %d bytes", len(reset))
	}
	// A setting already followed is still followed when the room is full.
	m.Write([]byte("\x1b[?3l"))
	if bytes.Contains(m.State(), []byte("\x1b[?3h")) || !bytes.Contains(m.State(), []byte("\x1b[?3l")) {
		t.Errorf("a followed setting was not updated: %q", m.State())
	}
}
