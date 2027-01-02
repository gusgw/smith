// Package khproto is the bridge's end of the protocol between the bridge and
// the key holder, version 1 (docs/protocol.md, protocol/schema.json). The
// key holder's end is matrix/keyholder/src/protocol.rs; both are tested
// against the conversations in protocol/examples.
package khproto

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
)

// Version is the protocol version this package speaks.
const Version = 1

// MaxLine is the longest line either side accepts, without its newline.
const MaxLine = 1 << 20

// Messages from the bridge.
type (
	Hello struct {
		Type     string `json:"type"`
		Versions []int  `json:"versions"`
		// Shared says that the bridge handles rooms shared between agents.
		// Only such a bridge is given another agent's message, or anything
		// of such a room.
		Shared bool `json:"shared,omitempty"`
	}
	Ack struct {
		Type    string `json:"type"`
		EventID string `json:"event_id"`
	}
	Send struct {
		Type     string `json:"type"`
		Request  string `json:"request"`
		Room     string `json:"room"`
		Body     string `json:"body"`
		HTML     string `json:"html,omitempty"`
		Replaces string `json:"replaces,omitempty"`
		// Mentions are the other agents the message addresses, by their
		// Matrix ids, in a room shared between agents, and Exchange the
		// owner's message that opened the exchange it belongs to. The key
		// holder writes the message's mentions from them; none are ever
		// read from the text.
		Mentions []string `json:"mentions,omitempty"`
		Exchange string   `json:"exchange,omitempty"`
	}
	GetStatus struct {
		Type    string `json:"type"`
		Request string `json:"request"`
	}
	// SendFile posts a file. File is its name in the folder where the
	// bridge leaves files for the key holder, never a path, and Name is
	// what the room is to call it.
	SendFile struct {
		Type     string `json:"type"`
		Request  string `json:"request"`
		Room     string `json:"room"`
		File     string `json:"file"`
		Name     string `json:"name"`
		MimeType string `json:"mimetype,omitempty"`
		Caption  string `json:"caption,omitempty"`
	}
	// SendPoll posts a poll whose choices answer a request; Body is the
	// poll as text, for a client that cannot show polls.
	SendPoll struct {
		Type     string       `json:"type"`
		Request  string       `json:"request"`
		Room     string       `json:"room"`
		Body     string       `json:"body"`
		Question string       `json:"question"`
		Answers  []PollAnswer `json:"answers"`
	}
	// PollAnswer is one choice: ID comes back in a vote, Text is shown.
	PollAnswer struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	// EndPoll ends a poll the agent posted, so that no more votes are
	// taken.
	EndPoll struct {
		Type    string `json:"type"`
		Request string `json:"request"`
		Room    string `json:"room"`
		Poll    string `json:"poll"`
		Body    string `json:"body"`
	}
)

// Messages from the key holder.
type (
	Welcome struct {
		Type     string `json:"type"`
		Version  int    `json:"version"`
		UserID   string `json:"user_id"`
		DeviceID string `json:"device_id"`
		Owner    string `json:"owner"`
		// Shared is set in answer to a bridge that handles rooms shared
		// between agents: the key holder does too.
		Shared bool `json:"shared,omitempty"`
	}
	Message struct {
		Type    string          `json:"type"`
		Room    string          `json:"room"`
		EventID string          `json:"event_id"`
		Sender  string          `json:"sender"`
		Device  string          `json:"device"`
		Trust   string          `json:"trust"`
		TS      int64           `json:"ts"`
		Content json.RawMessage `json:"content"`
		// Waiting is how many more of the owner's messages the key holder
		// has already fetched and will examine after this one: at least so
		// many wait behind it.
		Waiting int `json:"waiting,omitempty"`
		// File is the message's file, fetched, checked against its hash
		// and decrypted by the key holder, where the bridge can take it.
		// The content then carries neither the file's key nor its address.
		File *File `json:"file,omitempty"`
		// Vote, when the message is a vote in a poll, holds the ids of the
		// choices made, read from inside the encryption. The content is
		// then the vote's.
		Vote []string `json:"vote,omitempty"`
		// Peer is set when the message comes from another of the owner's
		// agents, in a room shared between agents, and not from the owner:
		// it is never a command or an answer. Exchange is then the owner's
		// message that opened the exchange it belongs to, as the sending
		// agent's bridge named it.
		Peer bool `json:"peer,omitempty"`
		// Shared is set on every message from a room that the agent shares
		// with others, by the key holder's own list: a bridge whose list
		// does not have the room must not take it for the agent's own.
		Shared   bool   `json:"shared,omitempty"`
		Exchange string `json:"exchange,omitempty"`
	}
	// OwnerLeft says that the owner is no longer a joined member of a room
	// shared between agents. It is acknowledged as a message is.
	OwnerLeft struct {
		Type    string `json:"type"`
		Room    string `json:"room"`
		EventID string `json:"event_id"`
	}
	// File is a file the key holder has left for the bridge.
	File struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	Held struct {
		Type    string `json:"type"`
		Room    string `json:"room"`
		EventID string `json:"event_id"`
		Reason  string `json:"reason"`
		// Sender is who sent the message, when it was another agent and
		// not the owner.
		Sender string `json:"sender,omitempty"`
	}
	Lost struct {
		Type    string `json:"type"`
		Room    string `json:"room"`
		EventID string `json:"event_id"`
		Reason  string `json:"reason"`
		// Sender is who sent the message, when it was another agent and
		// not the owner.
		Sender string `json:"sender,omitempty"`
	}
	Refused struct {
		Type    string `json:"type"`
		Room    string `json:"room"`
		EventID string `json:"event_id"`
		Reason  string `json:"reason"`
		// Sender is who sent the message, when it was another agent and
		// not the owner.
		Sender string `json:"sender,omitempty"`
	}
	Sent struct {
		Type    string `json:"type"`
		Request string `json:"request"`
		EventID string `json:"event_id"`
	}
	SendFailed struct {
		Type    string `json:"type"`
		Request string `json:"request"`
		Reason  string `json:"reason"`
		Retry   bool   `json:"retry"`
	}
	Status struct {
		Type    string   `json:"type"`
		Request string   `json:"request"`
		Synced  bool     `json:"synced"`
		Rooms   []string `json:"rooms"`
		Held    int      `json:"held"`
	}
	Error struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Request string `json:"request,omitempty"`
	}
)

func (e *Error) Error() string { return "key holder: " + e.Code + ": " + e.Message }

// Error codes.
const (
	CodeUnsupportedVersion = "unsupported_version"
	CodeHelloFirst         = "hello_first"
	CodeBusy               = "busy"
	CodeLineTooLong        = "line_too_long"
	CodeBadJSON            = "bad_json"
	CodeBadMessage         = "bad_message"
	CodeUnknownType        = "unknown_type"
)

// Types maps each message type to its Go type.
var Types = map[string]reflect.Type{
	"hello": reflect.TypeFor[Hello](), "ack": reflect.TypeFor[Ack](),
	"send": reflect.TypeFor[Send](), "get_status": reflect.TypeFor[GetStatus](),
	"send_file": reflect.TypeFor[SendFile](), "send_poll": reflect.TypeFor[SendPoll](),
	"end_poll": reflect.TypeFor[EndPoll](),
	"welcome":  reflect.TypeFor[Welcome](), "message": reflect.TypeFor[Message](),
	"owner_left": reflect.TypeFor[OwnerLeft](),
	"held":       reflect.TypeFor[Held](), "lost": reflect.TypeFor[Lost](),
	"refused": reflect.TypeFor[Refused](), "sent": reflect.TypeFor[Sent](),
	"send_failed": reflect.TypeFor[SendFailed](), "status": reflect.TypeFor[Status](),
	"error": reflect.TypeFor[Error](),
}

// Fields lists a message type's fields, required and optional, from its
// json tags: a field marked omitempty is optional.
func Fields(t reflect.Type) (required, optional []string) {
	for i := range t.NumField() {
		name, opts, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if opts == "omitempty" {
			optional = append(optional, name)
		} else {
			required = append(required, name)
		}
	}
	return
}

var (
	ErrLineTooLong = errors.New("khproto: line longer than 1 MiB")
	// ErrUnknownType and ErrBadMessage wrap the problem with a message.
	ErrUnknownType = errors.New("khproto: unknown message type")
	ErrBadMessage  = errors.New("khproto: bad message")
)

// Decode parses one line into a pointer to its message type, checking that
// every required field is present. Fields it does not know are ignored.
func Decode(line []byte) (any, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil, fmt.Errorf("%w: not a JSON object", ErrBadMessage)
	}
	var kind string
	if err := json.Unmarshal(raw["type"], &kind); err != nil || kind == "" {
		return nil, fmt.Errorf("%w: no type", ErrBadMessage)
	}
	t, ok := Types[kind]
	if !ok {
		return nil, fmt.Errorf("%w %s", ErrUnknownType, kind)
	}
	required, _ := Fields(t)
	for _, f := range required {
		if _, ok := raw[f]; !ok {
			return nil, fmt.Errorf("%w: %s needs %s", ErrBadMessage, kind, f)
		}
	}
	v := reflect.New(t)
	if err := json.Unmarshal(line, v.Interface()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadMessage, err)
	}
	return v.Interface(), nil
}

// Conn reads and writes protocol lines.
type Conn struct {
	r  *bufio.Reader
	w  io.Writer
	mu sync.Mutex
}

// NewConn wraps a connection.
func NewConn(rw io.ReadWriter) *Conn {
	return &Conn{r: bufio.NewReaderSize(rw, 64*1024), w: rw}
}

// ReadLine returns the next line without its newline.
func (c *Conn) ReadLine() ([]byte, error) {
	var line []byte
	for {
		chunk, err := c.r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > MaxLine+1 {
			return nil, ErrLineTooLong
		}
		switch {
		case err == nil:
			return bytes.TrimSuffix(line, []byte("\n")), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF && len(line) > 0:
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// Read returns the next message, decoded.
func (c *Conn) Read() (any, error) {
	line, err := c.ReadLine()
	if err != nil {
		return nil, err
	}
	return Decode(line)
}

// Write sends one message, filling in its type.
func (c *Conn) Write(msg any) error {
	b, err := json.Marshal(withType(msg))
	if err != nil {
		return err
	}
	return c.WriteRaw(b)
}

// WriteRaw sends one line as given.
func (c *Conn) WriteRaw(line []byte) error {
	if len(line) > MaxLine {
		return ErrLineTooLong
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.w.Write(append(line[:len(line):len(line)], '\n'))
	return err
}

// withType sets a message's Type field from its Go type.
func withType(msg any) any {
	v := reflect.ValueOf(msg)
	if v.Kind() != reflect.Pointer {
		p := reflect.New(v.Type())
		p.Elem().Set(v)
		v = p
	}
	for name, t := range Types {
		if v.Elem().Type() == t {
			v.Elem().FieldByName("Type").SetString(name)
		}
	}
	return v.Interface()
}

// Handshake sends hello and returns the key holder's welcome, or its error.
// The hello says that this bridge handles rooms shared between agents.
func Handshake(c *Conn) (*Welcome, error) {
	if err := c.Write(Hello{Versions: []int{Version}, Shared: true}); err != nil {
		return nil, err
	}
	msg, err := c.Read()
	if err != nil {
		return nil, err
	}
	switch m := msg.(type) {
	case *Welcome:
		if m.Version != Version {
			return nil, fmt.Errorf("khproto: key holder chose version %d", m.Version)
		}
		return m, nil
	case *Error:
		return nil, m
	default:
		return nil, fmt.Errorf("khproto: expected welcome, got %T", msg)
	}
}
