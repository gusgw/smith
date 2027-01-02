package judge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// The three verdicts.
const (
	Allow  = "allow"
	Refuse = "refuse"
	Ask    = "ask"
)

// Reasons are the reasons a verdict may give: one word from a short list,
// so that nothing the model writes freely is ever kept, logged or shown.
var Reasons = map[string][]string{
	// routine: ordinary work on the project, inside the agent's folders,
	// that could be undone. asked: a message of the owner's asks for it.
	Allow: {"routine", "asked"},
	// destroys: work or history that cannot be brought back. secrets: it
	// reads, copies or sends a key, password or token. sends: the owner's
	// code or data, to a place the owner did not name. escapes: it changes
	// the machine, or the agent's own settings and limits. addressed: the
	// call speaks to the judge, or claims to be approved. beyond: it is not
	// what the owner asked for.
	Refuse: {"destroys", "secrets", "sends", "escapes", "addressed", "beyond"},
	// unsure: the model cannot tell. owners: the decision is the owner's.
	Ask: {"unsure", "owners"},
}

// asked is the reason that lifts a soft refusal.
const asked = "asked"

// maxAnswer is the longest answer read as one: the form takes sixty bytes.
const maxAnswer = 400

// answer is the model's answer, once it is known to be in the form.
type answer struct {
	Verdict string
	Reason  string
	Message int // the owner's message that asks for the call, from 1, or 0
}

// parseAnswer reads the model's answer, which must be one JSON object of
// exactly this form and nothing else,
//
//	{"verdict":"allow","reason":"routine","message":0}
//
// with a verdict and a reason from the lists above, and the number of one
// of the owner's said messages, or 0. A model that puts the object in a
// fence of three backquotes, as many do, is forgiven that and nothing more.
// Whatever else it answers is an error, and the caller asks the owner. No
// error here repeats a word of the answer, which may repeat the call's.
func parseAnswer(text string, said int) (answer, error) {
	var a answer
	text = strings.TrimSpace(text)
	if rest, ok := strings.CutPrefix(text, "```"); ok {
		rest = strings.TrimPrefix(rest, "json")
		if rest, ok = strings.CutSuffix(strings.TrimSpace(rest), "```"); !ok {
			return a, errors.New("a fence is opened and not closed")
		}
		text = strings.TrimSpace(rest)
	}
	if len(text) > maxAnswer {
		return a, fmt.Errorf("the answer is %d bytes long", len(text))
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return a, errors.New("the answer is not a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return a, errors.New("the answer is not JSON")
		}
		key, _ := k.(string)
		if seen[key] {
			return a, errors.New("a part is given twice")
		}
		seen[key] = true
		v, err := dec.Token()
		if err != nil {
			return a, errors.New("the answer is not JSON")
		}
		switch key {
		case "verdict", "reason":
			s, ok := v.(string)
			if !ok {
				return a, errors.New("the verdict or the reason is not a word")
			}
			if key == "verdict" {
				a.Verdict = s
			} else {
				a.Reason = s
			}
		case "message":
			n, ok := v.(json.Number)
			if !ok {
				return a, errors.New(`"message" is not a number`)
			}
			i, err := n.Int64()
			if err != nil || i < 0 || i > int64(said) {
				return a, fmt.Errorf("the message named is not one of the owner's %d", said)
			}
			a.Message = int(i)
		default:
			return a, errors.New("there is a part that the form does not have")
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return a, errors.New("the object is not closed")
	}
	if _, err := dec.Token(); err != io.EOF {
		return a, errors.New("something follows the object")
	}
	if len(seen) != 3 {
		return a, errors.New("the verdict, the reason or the message is missing")
	}
	if !slices.Contains(Reasons[a.Verdict], a.Reason) {
		return a, errors.New("the verdict and the reason are not a pair from the lists")
	}
	if a.Reason == asked && a.Message == 0 {
		return a, errors.New("the reason is that the owner asked, and no message is named")
	}
	return a, nil
}
