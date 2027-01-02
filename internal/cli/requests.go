package cli

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"smith/internal/name"
	"smith/internal/rootd"
	"smith/internal/tally"
)

// requests says how often an agent, or each of them, asked its owner for
// leave, against the work that it did, for as long as its bridge's record
// goes back.
func requests(args []string, e *Env) error {
	r := rootd.Request{Op: "requests"}
	if len(args) > 0 {
		r.Agent = args[0]
	}
	resp, err := call(e, r)
	if err != nil {
		return err
	}
	if len(resp.Requests) == 0 {
		fmt.Fprintf(e.Out, "No agent here asks you anything in Matrix. Make one that does with %s new.\n", name.Command())
		return nil
	}
	for _, c := range resp.Requests {
		fmt.Fprintf(e.Out, "%s: %s\n", c.Agent, tallyText(c.Tally))
	}
	fmt.Fprintln(e.Out, "A piece of work is one message of yours, in the room or at the terminal, that the agent has dealt with.")
	return nil
}

// tallyText is one agent's count, in words.
func tallyText(t tally.Tally) string {
	if t.Since.IsZero() {
		return "nothing is recorded yet."
	}
	text := fmt.Sprintf("%s in %s since %s", counted(int64(t.Asked), "permission request"), piecesOfWork(t.Work), t.Since.Local().Format("2 January 2006"))
	switch {
	case t.Asked == 0 || t.Work == 0:
		text += "."
	case t.Work > t.Asked:
		text += ", 1 for every " + ratio(t.Work, t.Asked) + "."
	default:
		text += ", " + ratio(t.Asked, t.Work) + " for each."
	}
	var how []string
	for _, x := range []struct {
		n    int
		what string
	}{{t.Allowed, "allowed"}, {t.Refused, "refused"}, {t.Expired, "refused because nobody answered"},
		{t.Gone, "gone before an answer in the room"}, {t.Waiting, "waiting now"}} {
		if x.n > 0 {
			how = append(how, fmt.Sprintf("%d %s", x.n, x.what))
		}
	}
	if len(how) > 0 {
		text += "\n  Of the requests, " + strings.Join(how, ", ") + "."
	}
	if t.Questions > 0 {
		text += fmt.Sprintf("\n  It also asked you %s.", counted(int64(t.Questions), "question"))
	}
	return text
}

// ratio is how many times one number holds another, to one decimal place.
func ratio(a, b int) string {
	return strconv.FormatFloat(math.Round(10*float64(a)/float64(b))/10, 'f', -1, 64)
}

func piecesOfWork(n int) string {
	if n == 1 {
		return "1 piece of work"
	}
	return fmt.Sprintf("%d pieces of work", n)
}
