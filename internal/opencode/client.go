// Package opencode is a small, hand-written client for the parts of
// OpenCode's HTTP interface that the bridge uses. It is
// written by hand rather than generated, and tested against the pinned
// OpenCode release in internal/pin/opencode.pin.
package opencode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Client talks to one OpenCode server.
type Client struct {
	BaseURL  string // for example http://127.0.0.1:4096
	Password string // the server password; the user name is always "opencode"
	HTTP     *http.Client
}

// New returns a client for the server at baseURL.
func New(baseURL, password string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Password: password, HTTP: &http.Client{}}
}

// NewOnSocket returns a client for the server at baseURL that reaches it
// only through a Unix socket, whatever listens at the address itself.
func NewOnSocket(baseURL, password, socket string) *Client {
	c := New(baseURL, password)
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	c.HTTP = &http.Client{Transport: t}
	return c
}

// Error is an unexpected HTTP status from the server.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string { return fmt.Sprintf("opencode: HTTP %d: %s", e.Status, e.Body) }

// ErrNotPending means a permission request or form was already answered,
// cancelled or never existed: OpenCode answers 404, or 409 for a settled
// form. Only the first answer counts.
var ErrNotPending = errors.New("opencode: not pending")

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth("opencode", c.Password)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &Error{Status: resp.StatusCode, Body: strings.TrimSpace(string(data))}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// envelope is the {"data": ...} wrapper most routes use.
type envelope[T any] struct {
	Data T `json:"data"`
}

// Info describes the server.
type Info struct {
	Version string   `json:"version"`
	PID     int      `json:"pid"`
	URLs    []string `json:"urls"`
}

// Info reports the server's version, which the bridge checks against the pin.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var info Info
	err := c.do(ctx, http.MethodGet, "/api/info", nil, &info)
	return info, err
}

// Rule is one permission rule: an action, a resource pattern and an effect
// ("allow", "ask" or "deny"). The last matching rule wins.
type Rule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// Session is the part of a session the bridge uses.
type Session struct {
	ID          string `json:"id"`
	Permissions []Rule `json:"permissions"`
	// Location is where the session works: the folder it was made for, or
	// the one it was last moved to.
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
}

// CreateSession describes a session to create. Creating an ID that exists
// returns the existing session unchanged, so callers re-send permissions
// with SetPermissions after adopting one.
type CreateSession struct {
	ID          string
	Directory   string
	Permissions []Rule
}

// CreateSession creates the session, or adopts it if the ID exists.
func (c *Client) CreateSession(ctx context.Context, s CreateSession) (Session, error) {
	body := map[string]any{"id": s.ID, "location": map[string]string{"directory": s.Directory}}
	if s.Permissions != nil {
		body["permissions"] = s.Permissions
	}
	var out envelope[Session]
	err := c.do(ctx, http.MethodPost, "/api/session", body, &out)
	return out.Data, err
}

// GetSession reads a session as it is now.
func (c *Client) GetSession(ctx context.Context, sessionID string) (Session, error) {
	var out envelope[Session]
	err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID), nil, &out)
	return out.Data, err
}

// Move moves a session to another folder, which must exist: OpenCode's own
// way, which records the change in the conversation and tells the model
// where it now works. It also sets the session going on whatever waits in
// its queue. A session whose folder is gone can be moved, but takes no
// prompt until it has been: OpenCode answers that with "Location not
// found".
func (c *Client) Move(ctx context.Context, sessionID, directory string) error {
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/move", map[string]any{"directory": directory}, nil)
}

// Admit puts a message of the caller's own in a session's queue without
// setting the session going, to be taken before the prompts that wait
// there. OpenCode calls such a message synthetic, and gives it to the model
// as it gives a prompt. Unlike a prompt, it is taken for a session whose
// folder is gone. A message admitted twice under one id is one message:
// the first admission stands, and a second is that message again. OpenCode
// refuses an id that a record of another kind has, such as a prompt sent
// under it before, which is no error here: the message is then there
// already.
func (c *Client) Admit(ctx context.Context, sessionID, id, text string) error {
	body := map[string]any{"id": id, "text": text, "delivery": "steer", "resume": false}
	err := c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/synthetic", body, nil)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		return nil
	}
	return err
}

// SetPermissions replaces a session's permission rules.
func (c *Client) SetPermissions(ctx context.Context, sessionID string, rules []Rule) error {
	return c.do(ctx, http.MethodPatch, "/api/session/"+url.PathEscape(sessionID), map[string]any{"permissions": rules}, nil)
}

// File is an attachment: a data: URL, or a file: URL the server reads.
type File struct {
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// Prompt is a message for the agent. ID makes admission idempotent: the
// first admission of an ID wins, and later ones are accepted as the same
// message. Delivery is "queue" (wait for the turn to end) or "steer" (join
// the running turn).
type Prompt struct {
	ID       string `json:"id,omitempty"`
	Text     string `json:"text"`
	Files    []File `json:"files,omitempty"`
	Delivery string `json:"delivery,omitempty"`
	// Resume, if false, admits the message and starts nothing.
	Resume *bool `json:"resume,omitempty"`
}

// PromptID derives a prompt id from a Matrix event id, so that a message
// delivered twice (after a restart, say) is admitted once.
// PromptIDPrefix begins every prompt id the bridge makes. OpenCode's own
// ids begin with a number in hexadecimal, so they never begin so.
const PromptIDPrefix = "msg_mx"

func PromptID(eventID string) string {
	sum := sha256.Sum256([]byte(eventID))
	return PromptIDPrefix + hex.EncodeToString(sum[:16])
}

// Prompt admits a message to the session and wakes the agent.
func (c *Client) Prompt(ctx context.Context, sessionID string, p Prompt) error {
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/prompt", p, nil)
}

// SwitchModel makes the session's turns use a model of a provider in the
// settings, from the next turn. A session follows the settings' model until
// one is chosen for it, as OpenCode's interface does when the owner picks a
// model; it then keeps that one whatever the settings say.
func (c *Client) SwitchModel(ctx context.Context, sessionID, providerID, model string) error {
	body := map[string]any{"model": map[string]string{"providerID": providerID, "id": model}}
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/model", body, nil)
}

// Interrupt stops the running turn.
func (c *Client) Interrupt(ctx context.Context, sessionID string) error {
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil)
}

// Message is one stored message. Type is "user", "assistant", "idle" and
// so on; an "idle" message marks the end of a turn and carries its Outcome.
type Message struct {
	ID      string   `json:"id"`
	Type    string   `json:"type"`
	Outcome string   `json:"outcome,omitempty"`
	Error   *Failure `json:"error,omitempty"`
	// Finish is how an assistant's message ended: "stop" when it was the
	// answer, "tool-calls" when the agent went on.
	Finish string `json:"finish,omitempty"`
	// Prompt is a user's message, as it was given.
	Prompt  string          `json:"text,omitempty"`
	Time    Times           `json:"time"`
	Content []Part          `json:"content,omitempty"`
	Raw     json.RawMessage `json:"-"`
}

// Failure is why a turn failed, in OpenCode's words or the model
// endpoint's. It can quote whatever the endpoint answered.
type Failure struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Part is one piece of a message: text, or a tool call with its state, its
// arguments as the model gave them, and its times.
type Part struct {
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	State struct {
		Status string          `json:"status"`
		Input  json.RawMessage `json:"input,omitempty"`
	} `json:"state"`
	Time Times `json:"time"`
}

// Times are when a message or a tool call was made, streamed, run and
// ended, in milliseconds, and zero where OpenCode gives none. Times in a
// shape this client does not know are read as zero, not as an error.
type Times struct {
	Created, Streamed, Ran, Completed int64
}

func (t *Times) UnmarshalJSON(b []byte) error {
	var v struct {
		Created   int64 `json:"created"`
		Streamed  int64 `json:"streamed"`
		Ran       int64 `json:"ran"`
		Completed int64 `json:"completed"`
	}
	if json.Unmarshal(b, &v) == nil {
		*t = Times(v)
	}
	return nil
}

// Last is the latest of the times.
func (t Times) Last() int64 { return max(t.Created, t.Streamed, t.Ran, t.Completed) }

// Text joins the message's text parts.
func (m Message) Text() string {
	var b strings.Builder
	for _, p := range m.Content {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// maxPages is how many pages of messages MessagesUntil reads at most. A
// page holds up to 200, the most that OpenCode gives at once.
const maxPages = 10

// Messages lists a session's newest 50 stored messages, newest first.
func (c *Client) Messages(ctx context.Context, sessionID string) ([]Message, error) {
	msgs, _, err := c.page(ctx, sessionID, "")
	return msgs, err
}

// MessagesUntil lists a session's stored messages, newest first, back to
// where enough says that they suffice, or to the first.
func (c *Client) MessagesUntil(ctx context.Context, sessionID string, enough func([]Message) bool) ([]Message, error) {
	var all []Message
	query := ""
	for range maxPages {
		msgs, next, err := c.page(ctx, sessionID, query)
		if err != nil {
			return nil, err
		}
		all = append(all, msgs...)
		if next == "" || len(msgs) == 0 || enough(all) {
			break
		}
		query = "?limit=200&cursor=" + url.QueryEscape(next)
	}
	return all, nil
}

// page lists one page of messages, and the cursor of the page before it.
func (c *Client) page(ctx context.Context, sessionID, query string) ([]Message, string, error) {
	var out struct {
		Data   []json.RawMessage `json:"data"`
		Cursor struct {
			Next string `json:"next"`
		} `json:"cursor"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/message"+query, nil, &out); err != nil {
		return nil, "", err
	}
	msgs := make([]Message, 0, len(out.Data))
	for _, raw := range out.Data {
		var m Message
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, "", err
		}
		m.Raw = raw
		msgs = append(msgs, m)
	}
	return msgs, out.Cursor.Next, nil
}

// Active lists the sessions that OpenCode is working on now. It works on
// none after a restart, whatever their messages say, until it is prompted.
func (c *Client) Active(ctx context.Context) ([]string, error) {
	var out envelope[map[string]any]
	if err := c.do(ctx, http.MethodGet, "/api/session/active", nil, &out); err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(out.Data)), nil
}

// Waiting is a prompt that waits in a session's queue.
type Waiting struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// Queue lists the prompts that wait in a session's queue, oldest first.
func (c *Client) Queue(ctx context.Context, sessionID string) ([]Waiting, error) {
	var out envelope[[]Waiting]
	err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/inbox", nil, &out)
	return out.Data, err
}

// Release puts a waiting prompt at the front of the queue, which sets the
// agent going if it is idle.
func (c *Client) Release(ctx context.Context, sessionID, promptID string) error {
	return c.do(ctx, http.MethodPatch, "/api/session/"+url.PathEscape(sessionID)+"/inbox/"+url.PathEscape(promptID),
		map[string]any{"delivery": "steer"}, nil)
}

// Parent is the session for which a session was made, as an agent makes one
// for a helper, or "".
func (c *Client) Parent(ctx context.Context, sessionID string) (string, error) {
	var out envelope[struct {
		ParentID string `json:"parentID"`
	}]
	err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID), nil, &out)
	return out.Data.ParentID, err
}

// PermissionRequest is a request from the agent for permission to act.
type PermissionRequest struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionID"`
	Action    string          `json:"action"`
	Resources []string        `json:"resources"`
	Save      []string        `json:"save"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	Source    struct {
		Type      string `json:"type"`
		MessageID string `json:"messageID"`
		ID        string `json:"id"`
	} `json:"source"`
}

// Permissions lists a session's pending permission requests.
func (c *Client) Permissions(ctx context.Context, sessionID string) ([]PermissionRequest, error) {
	var out envelope[[]PermissionRequest]
	err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/permission", nil, &out)
	return out.Data, err
}

// ReplyPermission answers a request with "once", "always" or "reject". A
// reject with a message lets the agent carry on. It returns ErrNotPending
// if the request was already answered or no longer exists.
func (c *Client) ReplyPermission(ctx context.Context, sessionID, requestID, decision, message string) error {
	body := map[string]any{"decision": decision}
	if message != "" {
		body["message"] = message
	}
	err := c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/permission/"+url.PathEscape(requestID)+"/reply", body, nil)
	return notPending(err)
}

// Form is a question from the agent, with set answers.
type Form struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionID"`
	Raw       json.RawMessage `json:"-"`
}

// Forms lists a session's pending forms.
func (c *Client) Forms(ctx context.Context, sessionID string) ([]Form, error) {
	var out envelope[[]json.RawMessage]
	if err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/form", nil, &out); err != nil {
		return nil, err
	}
	forms := make([]Form, 0, len(out.Data))
	for _, raw := range out.Data {
		var f Form
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, err
		}
		f.Raw = raw
		forms = append(forms, f)
	}
	return forms, nil
}

// ReplyForm answers a form; answer maps each field key (q0, q1, ...) to a
// value.
func (c *Client) ReplyForm(ctx context.Context, sessionID, formID string, answer map[string]any) error {
	err := c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/form/"+url.PathEscape(formID)+"/reply",
		map[string]any{"answer": answer}, nil)
	return notPending(err)
}

// CancelForm cancels a form. With a message, the agent can carry on.
func (c *Client) CancelForm(ctx context.Context, sessionID, formID, message string) error {
	path := "/api/session/" + url.PathEscape(sessionID) + "/form/" + url.PathEscape(formID)
	if message != "" {
		path += "?message=" + url.QueryEscape(message)
	}
	return notPending(c.do(ctx, http.MethodDelete, path, nil, nil))
}

// ToolServers lists the names of the outside tool servers (MCP servers)
// configured for sessions in directory. The bridge expects none.
func (c *Client) ToolServers(ctx context.Context, directory string) ([]string, error) {
	var out envelope[[]struct {
		Name string `json:"name"`
	}]
	if err := c.do(ctx, http.MethodGet, "/api/mcp?location%5Bdirectory%5D="+url.QueryEscape(directory), nil, &out); err != nil {
		return nil, err
	}
	names := make([]string, len(out.Data))
	for i, s := range out.Data {
		names[i] = s.Name
	}
	return names, nil
}

func notPending(err error) error {
	var e *Error
	if errors.As(err, &e) && (e.Status == http.StatusNotFound || e.Status == http.StatusConflict) {
		return ErrNotPending
	}
	return err
}
