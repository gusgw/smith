package attach

import (
	"slices"
	"testing"
)

// A control key is found in each form in which a terminal may send it, with
// the lock keys on or off, on a keyboard of another layout, and with its
// sequence cut anywhere. A key let go, or a modifier by itself, is no press;
// the same key with another modifier is another key.
func TestControlKeysAreFoundInEveryForm(t *testing.T) {
	const leave, stop = Press(']'), Press('Z')
	for typed, want := range map[string][]Press{
		"\x1d":              {leave},
		"\x1d\x1d\x1d":      {leave, leave, leave},
		"\x1a":              {stop},
		"a\x1d":             {Other, leave},
		"\x1b[93;5u":        {leave},
		"\x1b[122;5u":       {stop},
		"\x1b[93;69u":       {leave}, // with Caps Lock
		"\x1b[93;133u":      {leave}, // with Num Lock
		"\x1b[93;197u":      {leave}, // with both
		"\x1b[93;5:1u":      {leave},
		"\x1b[93;5:2u":      {leave}, // held down
		"\x1b[93;5:3u":      nil,     // let go
		"\x1b[57442;5u":     nil,     // Ctrl by itself
		"\x1b[93:125;6u":    {Other}, // Ctrl and Shift
		"\x1b[93;7u":        {Other}, // Ctrl and Alt
		"\x1b[93u":          {Other},
		"\x1b[43::93;5u":    {leave}, // the key in the same place, on a German keyboard
		"\x1b[1103::122;5u": {stop},  // and on a Russian one
		"\x1b[93;5;93u":     {leave},
		"\x1b[27;5;93~":     {leave},
		"\x1b[27;5;122~":    {stop},
		"\x1b[27;2;93~":     {Other},
		"\x1b[93;5u\x1b[93;5:3u\x1b[93;5u\x1b[93;5:3u\x1b[93;5u": {leave, leave, leave},
	} {
		var k Keys
		if got := k.Presses([]byte(typed)); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", typed, got, want)
		}
		for cut := 1; cut < len(typed); cut++ {
			var k Keys
			if got := append(k.Presses([]byte(typed[:cut])), k.Presses([]byte(typed[cut:]))...); !slices.Equal(got, want) {
				t.Errorf("%q cut at %d: %q, want %q", typed, cut, got, want)
			}
		}
	}
	// What only begins like a key's sequence is let through, and does not
	// grow without end.
	var k Keys
	if got := k.Presses([]byte("\x1b[A\x1d")); !slices.Contains(got, leave) {
		t.Errorf("after an arrow key, Ctrl-] is lost: %q", got)
	}
	for range 100 {
		k.Presses([]byte("\x1b[11111111111111111"))
	}
	if len(k.tail) > longest {
		t.Errorf("%d bytes are kept of what never ends", len(k.tail))
	}
}
