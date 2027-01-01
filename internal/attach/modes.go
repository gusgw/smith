package attach

import (
	"bytes"
	"sort"
	"strconv"
)

// A terminal that is joined late has missed what the program said to it
// earlier: that it is drawing on the alternate screen, that it wants the
// mouse, that pasted text is to be bracketed. Modes follows a program's
// output and remembers these settings, so that a terminal that arrives can
// be put into them, and one that leaves can be put back as it was. It knows
// the settings that programs commonly make and that outlast the text around
// them; it is not a terminal, and keeps nothing of what is on the screen.

// scanner reads a terminal's output and tells its text from its control
// sequences, whatever pieces the output arrives in.
type scanner struct {
	state byte
	seq   []byte // the control sequence being read, from its escape
}

// The scanner's states.
const (
	inText         = iota
	inEscape       // after an escape
	inCharset      // after an escape and a byte that takes more
	inCSI          // in a control sequence, after escape and [
	inString       // in a control string, which a string terminator ends
	inStringEscape // in a control string, after an escape
)

// maxSequence is the longest control sequence kept; a longer one is not
// one that Modes or a replay need to understand.
const maxSequence = 256

const (
	escape = 0x1b
	bell   = 0x07
)

// scan reads p. It calls text with each run of ordinary bytes, the plain
// control characters among them, and control with each whole control
// sequence that is not a control string; control strings, such as a
// window's title or the clipboard, are passed over. Either may be nil.
func (s *scanner) scan(p []byte, text func([]byte), control func(seq []byte)) {
	start := -1 // where the present run of text began
	flush := func(end int) {
		if start >= 0 && end > start && text != nil {
			text(p[start:end])
		}
		start = -1
	}
	done := func() {
		if control != nil {
			control(s.seq)
		}
		s.seq, s.state = s.seq[:0], inText
	}
	for i := 0; i < len(p); i++ {
		b := p[i]
		switch s.state {
		case inText:
			if b == escape {
				flush(i)
				s.seq, s.state = append(s.seq[:0], b), inEscape
			} else if start < 0 {
				start = i
			}
		case inEscape:
			s.seq = append(s.seq, b)
			switch {
			case b == '[':
				s.state = inCSI
			case b == ']' || b == 'P' || b == 'X' || b == '^' || b == '_':
				s.state = inString
			case b == escape:
				s.seq = s.seq[:1]
			case b >= 0x20 && b <= 0x2f:
				// Such as the choice of a character set: more follows.
				s.state = inCharset
			default:
				done()
			}
		case inCharset:
			s.seq = append(s.seq, b)
			if b < 0x20 || b > 0x2f || len(s.seq) > 8 {
				done()
			}
		case inCSI:
			switch {
			case b == escape:
				// Broken off by another sequence.
				s.seq, s.state = append(s.seq[:0], b), inEscape
			case b >= 0x40 && b <= 0x7e:
				s.seq = append(s.seq, b)
				done()
			case len(s.seq) >= maxSequence:
				s.seq, s.state = s.seq[:0], inText
			default:
				s.seq = append(s.seq, b)
			}
		case inString:
			switch {
			case b == escape:
				s.state = inStringEscape
			case b == bell && len(s.seq) > 1 && s.seq[1] == ']', b == 0x18, b == 0x1a:
				s.seq, s.state = s.seq[:0], inText
			}
		case inStringEscape:
			if b == '\\' {
				s.seq, s.state = s.seq[:0], inText
			} else {
				// Not the string's end but a new sequence: read b again
				// as what follows its escape.
				s.seq, s.state = append(s.seq[:0], escape), inEscape
				i--
			}
		}
	}
	flush(len(p))
}

// csi is a control sequence taken apart: the mark after its opening, if it
// has one of < = > ?, its numbers, its intermediate bytes and its last byte.
type csi struct {
	mark   byte
	params []int
	inter  string
	final  byte
}

// parseCSI takes a control sequence apart; ok is false for any other
// sequence. A number left out is -1.
func parseCSI(seq []byte) (c csi, ok bool) {
	if len(seq) < 3 || seq[0] != escape || seq[1] != '[' {
		return c, false
	}
	body := seq[2 : len(seq)-1]
	c.final = seq[len(seq)-1]
	if len(body) > 0 && body[0] >= '<' && body[0] <= '?' {
		c.mark, body = body[0], body[1:]
	}
	end := len(body)
	for end > 0 && body[end-1] >= 0x20 && body[end-1] <= 0x2f {
		end--
	}
	c.inter = string(body[end:])
	for _, f := range bytes.Split(body[:end], []byte{';'}) {
		// A number may carry parts after colons, which do not matter here.
		f, _, _ = bytes.Cut(f, []byte{':'})
		n, err := strconv.Atoi(string(f))
		if err != nil {
			n = -1
		}
		c.params = append(c.params, n)
	}
	return c, true
}

// Modes are the settings of a terminal that a program's output has made.
// Its zero value is a terminal as it starts.
type Modes struct {
	sc scanner
	// private are the terminal's private modes, each as it was last set
	// (true) or reset.
	private map[int]bool
	keypad  bool  // the keypad sends application codes
	keys    []int // the keyboard protocol's flags, as they were pushed
	modKeys int   // how modified keys are reported, 0 for the usual way
	cursor  int   // the cursor's shape, 0 for the terminal's own
}

// altScreens are the private modes that choose the alternate screen, the
// newest first.
var altScreens = []int{1049, 1047, 47}

// synchronised marks a screenful being drawn, and ends with it: it is not a
// setting to carry to another terminal.
const synchronised = 2026

// What is followed is bounded, whatever a program writes: so many private
// modes, with numbers and values no larger than terminals use, since all of
// it is written again to the terminals that arrive and leave.
const (
	mostModes   = 64
	largestMode = 9999
	largestFlag = 255
)

// Write follows a piece of the program's output.
func (m *Modes) Write(p []byte) (int, error) {
	m.sc.scan(p, nil, m.control)
	return len(p), nil
}

func (m *Modes) control(seq []byte) {
	if len(seq) == 2 {
		switch seq[1] {
		case '=':
			m.keypad = true
		case '>':
			m.keypad = false
		case 'c':
			*m = Modes{sc: m.sc} // a full reset
		}
		return
	}
	c, ok := parseCSI(seq)
	if !ok {
		return
	}
	first := 0
	if len(c.params) > 0 && c.params[0] > 0 {
		first = c.params[0]
	}
	switch {
	case c.mark == '?' && (c.final == 'h' || c.final == 'l') && c.inter == "":
		for _, n := range c.params {
			if n < 0 || n > largestMode || n == synchronised {
				continue
			}
			if _, known := m.private[n]; !known && len(m.private) >= mostModes {
				continue
			}
			if m.private == nil {
				m.private = map[int]bool{}
			}
			m.private[n] = c.final == 'h'
		}
	case first > largestFlag:
		// Not a setting that a terminal has.
	case c.mark == '>' && c.final == 'u':
		if len(m.keys) < 32 {
			m.keys = append(m.keys, first)
		}
	case c.mark == '<' && c.final == 'u':
		m.keys = m.keys[:max(0, len(m.keys)-max(1, first))]
	case c.mark == '=' && c.final == 'u':
		if len(m.keys) == 0 {
			m.keys = []int{0}
		}
		m.keys[len(m.keys)-1] = first
	case c.mark == '>' && c.final == 'm' && first == 4:
		m.modKeys = 0
		if len(c.params) > 1 && c.params[1] > 0 && c.params[1] <= largestFlag {
			m.modKeys = c.params[1]
		}
	case c.mark == 0 && c.final == 'q' && c.inter == " ":
		m.cursor = first
	case c.mark == 0 && c.final == 'p' && c.inter == "!":
		*m = Modes{sc: m.sc} // a soft reset
	}
}

// AltScreen reports whether the program draws on the alternate screen, as
// one that draws the whole screen does.
func (m *Modes) AltScreen() bool {
	for _, n := range altScreens {
		if m.private[n] {
			return true
		}
	}
	return false
}

// setting is the sequence that sets or resets a private mode.
func setting(n int, on bool) string {
	if on {
		return "\x1b[?" + strconv.Itoa(n) + "h"
	}
	return "\x1b[?" + strconv.Itoa(n) + "l"
}

// others are the private modes followed, but for the alternate screen's, in
// order.
func (m *Modes) others() []int {
	var out []int
	for n := range m.private {
		if n != 1049 && n != 1047 && n != 47 {
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

// State is what puts a terminal into these settings: the alternate screen
// first, if the program is on it, so that what is drawn next is drawn
// there, and then every setting followed, as it now is. Leaving the
// alternate screen is never said, because a terminal that is not on it
// would move its cursor.
func (m *Modes) State() []byte {
	var b []byte
	for _, n := range altScreens {
		if m.private[n] {
			b = append(b, setting(n, true)...)
			break
		}
	}
	for _, n := range m.others() {
		b = append(b, setting(n, m.private[n])...)
	}
	if m.keypad {
		b = append(b, "\x1b="...)
	}
	if m.modKeys > 0 {
		b = append(b, "\x1b[>4;"+strconv.Itoa(m.modKeys)+"m"...)
	}
	for _, flags := range m.keys {
		b = append(b, "\x1b[>"+strconv.Itoa(flags)+"u"...)
	}
	if m.cursor > 0 {
		b = append(b, "\x1b["+strconv.Itoa(m.cursor)+" q"...)
	}
	return b
}

// usual is how a terminal starts for a private mode: lines wrap and the
// cursor shows, and everything else is off.
func usual(n int) bool { return n == 7 || n == 25 }

// Reset is what puts a terminal in these settings back as a terminal
// starts: the settings undone, colours and the like ended, and the
// alternate screen left last, which brings back what was on the screen
// before.
func (m *Modes) Reset() []byte {
	var b []byte
	if len(m.keys) > 0 {
		b = append(b, "\x1b[<"+strconv.Itoa(len(m.keys))+"u"...)
	}
	if m.modKeys > 0 {
		b = append(b, "\x1b[>4m"...)
	}
	if m.keypad {
		b = append(b, "\x1b>"...)
	}
	if m.cursor > 0 {
		b = append(b, "\x1b[0 q"...)
	}
	for _, n := range m.others() {
		if m.private[n] != usual(n) {
			b = append(b, setting(n, usual(n))...)
		}
	}
	b = append(b, "\x1b[0m"...)
	for _, n := range altScreens {
		if m.private[n] {
			b = append(b, setting(n, false)...)
		}
	}
	return b
}

// replayable is a terminal's earlier output as it can be shown again to a
// terminal that has just arrived: the text, its colours, its movements and
// its settings, without what would make the terminal answer, as a question
// about its size or its colours does (the answer would be typed into the
// program), and without what acts beyond the screen: a window's title, the
// clipboard, the bell, the keyboard's protocol and the lines scrolled off
// the top.
func replayable(history []byte) []byte {
	out := make([]byte, 0, len(history))
	var sc scanner
	sc.scan(history, func(text []byte) {
		for _, b := range text {
			// The bell, and the request for an answerback.
			if b != bell && b != 0x05 {
				out = append(out, b)
			}
		}
	}, func(seq []byte) {
		if len(seq) == 2 {
			// A request for the terminal's kind, and a full reset.
			if seq[1] != 'Z' && seq[1] != 'c' {
				out = append(out, seq...)
			}
			return
		}
		c, ok := parseCSI(seq)
		if !ok {
			out = append(out, seq...)
			return
		}
		switch {
		case c.final == 'c', c.final == 'n', c.final == 'x', c.final == 't':
			// What the terminal is, where its cursor is, its window.
		case c.mark != 0 && (c.final == 'u' || c.final == 'm' || c.final == 'q' || c.final == 'S'):
			// The keyboard's protocol, and questions about it.
		case c.final == 'p' && (c.inter == "$" || c.inter == "!"):
			// A question about a mode, and a soft reset.
		case c.final == 'J' && len(c.params) > 0 && c.params[0] == 3:
			// The lines scrolled off the top, which are the owner's.
		default:
			out = append(out, seq...)
		}
	})
	return out
}
