package attach

import (
	"regexp"
	"strconv"
)

// A terminal sends a control key as one byte, as it has since the first of
// them, unless the program in it has asked for a newer form: that of the
// keyboard protocol which kitty, foot, Ghostty, Alacritty, WezTerm, iTerm2,
// Windows Terminal and the terminal of VS Code share
// (https://sw.kovidgoyal.net/kitty/keyboard-protocol/), or xterm's own.
// Claude Code asks for the first when a terminal that has it is attached as
// Claude Code starts. Ctrl-] then arrives as "\x1b[93;5u". Keys finds the
// control keys in what is typed, in any of these forms.
type Keys struct {
	tail []byte // the beginning of a sequence whose end has not come yet
}

// Press is one key that was pressed: a control key, by the character that
// goes with Ctrl, in capitals, or Other.
type Press byte

// Other is any key but a control key.
const Other Press = 0

var (
	// key is a press in the shared protocol: the key's code, with those of
	// the shifted key and of the key in the same place on a standard
	// keyboard, if they are given; the modifiers; whether it was pressed,
	// repeated or let go; and the text it makes, if that is given.
	key = regexp.MustCompile(`^\x1b\[(\d+)(?::(\d*))?(?::(\d*))?(?:;(\d*)(?::(\d+))?)?(?:;[\d:]*)?u`)
	// xtermKey is a press in xterm's form: the modifiers, then the key.
	xtermKey = regexp.MustCompile(`^\x1b\[27;(\d+);(\d+)~`)
	// begun is what may yet become one of these.
	begun = regexp.MustCompile(`^\x1b(\[[\d:;]*)?$`)
)

// longest is more than either form ever takes.
const longest = 64

// Presses reads what was typed, in pieces of any size, and returns each
// press in it. A key that is let go is no press, and neither is a modifier
// by itself.
func (k *Keys) Presses(typed []byte) []Press {
	b := append(k.tail, typed...)
	k.tail = nil
	var out []Press
	for len(b) > 0 {
		if b[0] != 0x1b {
			p := Other
			if b[0] < 0x20 {
				p = Press(b[0] + 0x40)
			}
			out, b = append(out, p), b[1:]
			continue
		}
		if m := key.FindSubmatch(b); m != nil {
			if p, ok := pressed(m[1], m[3], m[4], m[5]); ok {
				out = append(out, p)
			}
			b = b[len(m[0]):]
			continue
		}
		if m := xtermKey.FindSubmatch(b); m != nil {
			if p, ok := pressed(m[2], nil, m[1], nil); ok {
				out = append(out, p)
			}
			b = b[len(m[0]):]
			continue
		}
		if len(b) < longest && begun.Match(b) {
			k.tail = append([]byte(nil), b...)
			break
		}
		out, b = append(out, Other), b[1:]
	}
	return out
}

// pressed is the press that a key's numbers stand for, if it is one.
func pressed(code, place, modifiers, event []byte) (Press, bool) {
	number := func(b []byte, none int) int {
		if n, err := strconv.Atoi(string(b)); err == nil {
			return n
		}
		return none
	}
	if number(event, 1) == 3 {
		return Other, false // let go
	}
	c := number(code, 0)
	if c >= 57441 && c <= 57454 {
		return Other, false // Shift, Ctrl and the like, by themselves
	}
	// The modifiers are given as one more than their sum. The two lock
	// keys, 64 and 128, make no difference.
	if held := (number(modifiers, 1) - 1) &^ (64 | 128); held != 4 {
		return Other, true
	}
	// On a keyboard of another layout, the key in the same place counts.
	for _, n := range []int{c, number(place, 0)} {
		if n >= 'a' && n <= 'z' {
			n -= 'a' - 'A'
		}
		if n >= '@' && n <= '_' {
			return Press(n), true
		}
	}
	return Other, true
}
