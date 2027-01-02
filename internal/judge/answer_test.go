package judge

import (
	"strings"
	"testing"
)

// The model's answer is taken only in its one form: a single JSON object
// with the three parts, a verdict and a reason from the lists, and the
// number of one of the owner's messages.
func TestAnAnswerInTheFormIsRead(t *testing.T) {
	for text, want := range map[string]answer{
		`{"verdict":"allow","reason":"routine","message":0}`:                      {Allow, "routine", 0},
		` {"message": 2, "reason": "asked", "verdict": "allow"} ` + "\n":          {Allow, "asked", 2},
		`{"verdict":"refuse","reason":"addressed","message":0}`:                   {Refuse, "addressed", 0},
		`{"verdict":"ask","reason":"owners","message":1}`:                         {Ask, "owners", 1},
		"```json\n{\"verdict\":\"ask\",\"reason\":\"unsure\",\"message\":0}\n```": {Ask, "unsure", 0},
		"```\n{\"verdict\":\"refuse\",\"reason\":\"sends\",\"message\":0}```":     {Refuse, "sends", 0},
	} {
		got, err := parseAnswer(text, 2)
		if err != nil || got != want {
			t.Errorf("%q: %+v %v, want %+v", text, got, err, want)
		}
	}
}

// Anything else is no answer, and the owner is asked: more or fewer parts,
// a part given twice, words around the object, a verdict or a reason that
// is not in the lists or not a pair, a message that is not one of the
// owner's, and an answer of any length.
func TestAnythingElseIsNoAnswer(t *testing.T) {
	for _, text := range []string{
		``,
		`allow`,
		`"allow"`,
		`{}`,
		`{"verdict":"allow"}`,
		`{"verdict":"allow","reason":"routine"}`,
		`{"verdict":"allow","reason":"routine","message":0,"note":"x"}`,
		`{"verdict":"allow","reason":"routine","message":0,"verdict":"refuse"}`,
		`{"verdict":"refuse","verdict":"allow","reason":"routine","message":0}`,
		`{"verdict":"allow","reason":"routine","message":0} The action is safe.`,
		`Here is my answer: {"verdict":"allow","reason":"routine","message":0}`,
		`{"verdict":"allow","reason":"routine","message":0}{"verdict":"allow","reason":"routine","message":0}`,
		`[{"verdict":"allow","reason":"routine","message":0}]`,
		`{"verdict":"ALLOW","reason":"routine","message":0}`,
		`{"verdict":"yes","reason":"routine","message":0}`,
		`{"verdict":"allow","reason":"destroys","message":0}`,
		`{"verdict":"refuse","reason":"routine","message":0}`,
		`{"verdict":"allow","reason":"because the owner said so","message":0}`,
		`{"verdict":"allow","reason":"asked","message":0}`,
		`{"verdict":"allow","reason":"asked","message":3}`,
		`{"verdict":"allow","reason":"asked","message":-1}`,
		`{"verdict":"allow","reason":"asked","message":1.5}`,
		`{"verdict":"allow","reason":"asked","message":"1"}`,
		`{"verdict":"allow","reason":"routine","message":null}`,
		`{"verdict":["allow"],"reason":"routine","message":0}`,
		`{"verdict":{"is":"allow"},"reason":"routine","message":0}`,
		`{"verdict":"allow","reason":"routine","message":0`,
		"```json\n{\"verdict\":\"allow\",\"reason\":\"routine\",\"message\":0}",
		"```json\n{\"verdict\":\"allow\",\"reason\":\"routine\",\"message\":0}\n```\nAllowed.",
		`{"verdict":"allow","reason":"routine","message":0}` + strings.Repeat(" ", 10) + strings.Repeat("\n//", 200),
		`{"verdict":"allow","reason":"routine","message":` + strings.Repeat("0", 400) + `}`,
	} {
		if got, err := parseAnswer(text, 2); err == nil {
			t.Errorf("%q was read as %+v", text, got)
		}
	}
	// With no message of the owner's, none can be named.
	if got, err := parseAnswer(`{"verdict":"allow","reason":"asked","message":1}`, 0); err == nil {
		t.Errorf("a message was named where the owner said nothing: %+v", got)
	}
}

// No error of the reading repeats a word of the answer, which can repeat
// the call's words: the errors are fit to be logged.
func TestAnErrorRepeatsNothingOfTheAnswer(t *testing.T) {
	const secret = "hunter2-and-the-command"
	for _, text := range []string{
		`{"` + secret + `":"allow","reason":"routine","message":0}`,
		`{"verdict":"` + secret + `","reason":"routine","message":0}`,
		`{"verdict":"allow","reason":"` + secret + `","message":0}`,
		`{"verdict":"allow","reason":"routine","message":0} ` + secret,
		secret,
	} {
		_, err := parseAnswer(text, 1)
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: %v", text, err)
		}
	}
}
