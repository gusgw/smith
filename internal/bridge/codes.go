package bridge

import (
	"crypto/rand"
	"math/big"
)

// codeLetters leaves out I, L and O, which are easy to misread.
const codeLetters = "ABCDEFGHJKMNPQRSTUVWXYZ"

// notCodes are two-letter words and abbreviations a message might begin
// with, such as "no it" or "yes ok". None is ever a code, so a casual
// message is never read as an answer. Two letters are enough.
var notCodes = map[string]bool{}

func init() {
	for _, w := range []string{
		"AM", "AN", "AS", "AT", "AW", "AX", "AY", "BE", "BY", "DA", "DR", "EH", "EM", "EN", "ER", "ES", "EU",
		"EX", "FA", "FB", "GB", "HA", "HE", "HM", "HR", "KB", "KM", "MA", "MB", "ME", "MR", "MS", "MT", "MU",
		"MY", "NA", "ND", "NE", "NP", "NU", "PA", "PC", "PE", "PM", "PR", "PS", "RD", "RE", "SH", "ST", "TA",
		"TB", "TE", "TH", "TV", "TX", "TY", "UH", "UK", "UM", "UN", "UP", "US", "VS", "WE", "WK", "YA", "YE",
		"YR", "YT", "YU",
	} {
		notCodes[w] = true
	}
}

// newCode returns a two-letter code from a secure random source that is
// not a word, not used before, and not waiting in pending. When every code
// has been used it starts again, keeping those still waiting, so a code
// returns only after all the others.
func newCode(used map[string]bool, pending map[string]*Pending) string {
	var free []string
	for _, a := range codeLetters {
		for _, b := range codeLetters {
			c := string(a) + string(b)
			if !notCodes[c] && !used[c] && pending[c] == nil {
				free = append(free, c)
			}
		}
	}
	if len(free) == 0 {
		for c := range used {
			if pending[c] == nil {
				delete(used, c)
			}
		}
		return newCode(used, pending)
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(free))))
	if err != nil {
		panic(err) // the system's random source failed
	}
	return free[n.Int64()]
}
