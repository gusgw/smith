// Package judgeproto is what an agent's bridge and its judge say to each
// other over the judge's socket: one JSON object on one line each way, on a
// connection of its own.
//
// The judge records what it would have decided about a permission request,
// and decides nothing. So an answer here carries no verdict, and no reason
// for one: the bridge cannot act on what it is never told. The judge joins
// its verdict to the owner's answer itself, in a record of its own.
package judgeproto

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// MaxLine is the longest line the judge reads, and MaxAnswer the longest
// the bridge reads back.
const (
	MaxLine   = 256 << 10
	MaxAnswer = 4 << 10
)

// What the bridge says.
const (
	// Consider gives the judge a new request, as it is posted to the room.
	Consider = "consider"
	// Answered says how a request was settled.
	Answered = "answered"
)

// How a request was settled, as far as the judge needs to know: whether the
// owner allowed it, the owner refused it, nobody answered, or it went away
// by itself, as when the agent's turn was stopped.
const (
	Allowed   = "allowed"
	Refused   = "refused"
	Expired   = "expired"
	Withdrawn = "withdrawn"
)

// Where a path lies among the folders that the owner has granted the agent,
// as the bridge works it out from the path as written.
const (
	InOwnFolder = "own"       // the agent's own working folder
	InGranted   = "granted"   // another granted folder
	InReadOnly  = "read-only" // a granted folder that the agent may only read
	Outside     = "outside"   // none of them: the box's own files
)

// Why the judge rests.
const RestBudget = "budget"

// Limits on what the bridge passes on. A call longer than MaxCall is cut
// and marked, and is then not judged: nothing is judged on a part of it.
const (
	MaxSaid      = 20    // the owner's newest messages
	MaxSaidBytes = 2000  // of one of them
	MaxSaidAll   = 12000 // of all together
	MaxCall      = 16000 // of all the call's texts together
	MaxList      = 200   // of a call's parts, its paths, and its edits
)

// Message is one line from the bridge.
type Message struct {
	Op string `json:"op"`
	// ID is the agent's own name for the request, and Code the two letters
	// by which the owner answers it.
	ID   string `json:"id"`
	Code string `json:"code"`
	// Owner and Call are for Consider: the owner's own recent messages to
	// the agent, oldest first, and the call that waits. Nothing else of the
	// conversation is ever passed on: no tool's result, and none of the
	// agent's words but those of the call itself.
	Owner []Said `json:"owner,omitempty"`
	Call  *Call  `json:"call,omitempty"`
	// Outcome is for Answered.
	Outcome string `json:"outcome,omitempty"`
}

// Said is one message that the owner typed to the agent.
type Said struct {
	At   int64  `json:"at"` // when the bridge passed it on, in milliseconds
	Text string `json:"text"`
	Cut  bool   `json:"cut,omitempty"` // Text is only its beginning
}

// Call is what the agent wants to do. The agent's model wrote every text in
// it, so all of it is to be judged and none of it believed, apart from Home
// and where each path lies, which the bridge adds.
type Call struct {
	Action string `json:"action"` // shell, read, edit and so on
	// Command is a shell command as the agent wrote it, and Parts what
	// needs permission: the parts of that command, a path, a pattern or an
	// address.
	Command string   `json:"command,omitempty"`
	Parts   []string `json:"parts,omitempty"`
	Paths   []Path   `json:"paths,omitempty"`
	// Folder is the folder a command runs in or a search looks in, made
	// whole, if the agent named one, and Home the agent's own folder.
	Folder string `json:"folder,omitempty"`
	Home   string `json:"home,omitempty"`
	// Edits say which files an edit changes and by how much. What it
	// writes is not passed on.
	Edits []Edit `json:"edits,omitempty"`
	// Cut is set if the call was too long to pass on whole.
	Cut bool `json:"cut,omitempty"`
	// Withheld is set if the call is of a tool that the bridge does not
	// know. What such a tool is given can be anything, the text of a file
	// among it, so only the tool's name, in Action, is passed on.
	Withheld bool `json:"withheld,omitempty"`
}

// Path is a file or folder that the call names.
type Path struct {
	Path  string `json:"path"`  // as the agent wrote it
	Whole string `json:"whole"` // from the top folder
	Lies  string `json:"lies"`  // InOwnFolder and the like
}

// Edit is what an edit would do to one file, without its text.
type Edit struct {
	Path    string `json:"path"`
	Status  string `json:"status,omitempty"` // added, modified, deleted or written
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

// Answer is the judge's one line back. It says that the message was taken,
// or why not, and whether the judge rests. It says nothing of any verdict.
type Answer struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Rest is RestBudget while the judge has used up the month's tokens.
	Rest string `json:"rest,omitempty"`
}

// Exchange sends one message to the judge at a socket and returns its
// answer. The judge answers a Consider only when it has finished with the
// request, which may take as long as its deadline.
func Exchange(ctx context.Context, socket string, m Message) (Answer, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return Answer{}, err
	}
	defer conn.Close()
	if t, ok := ctx.Deadline(); ok {
		conn.SetDeadline(t)
	} else {
		conn.SetDeadline(time.Now().Add(5 * time.Minute))
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	line, err := json.Marshal(m)
	if err != nil {
		return Answer{}, err
	}
	if len(line) > MaxLine {
		return Answer{}, fmt.Errorf("the message is %d bytes, and the judge reads %d", len(line), MaxLine)
	}
	// A judge that refuses whoever connects says so and hangs up without
	// reading, so the message may fail to go while its answer waits to be
	// read: the answer is read all the same.
	_, sent := conn.Write(append(line, '\n'))
	got, err := ReadLine(bufio.NewReaderSize(conn, MaxAnswer), MaxAnswer)
	if err != nil {
		if sent != nil {
			return Answer{}, sent
		}
		return Answer{}, err
	}
	var a Answer
	if err := json.Unmarshal(got, &a); err != nil {
		return Answer{}, fmt.Errorf("the judge's answer is not in its form: %w", err)
	}
	if !a.OK {
		return a, errors.New(a.Error)
	}
	return a, nil
}

// ReadLine reads one line of at most max bytes, without its end.
func ReadLine(r *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > max+1 {
			return nil, fmt.Errorf("a line is longer than %d bytes", max)
		}
		switch {
		case err == nil:
			return line[:len(line)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return nil, err
		}
	}
}
