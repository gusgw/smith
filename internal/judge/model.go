package judge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// The two forms of endpoint that the judge can ask.
const (
	OpenAI    = "openai"    // POST …/chat/completions, as most endpoints take
	Anthropic = "anthropic" // POST …/messages, Anthropic's own
)

// Endpoint is the one place on the network that the judge speaks to.
type Endpoint struct {
	URL     string // its base, ending in /v1
	API     string // OpenAI, which "" means too, or Anthropic
	Model   string
	KeyFile string // the judge's own key; "" if the endpoint needs none
	// Addresses are the only addresses that the judge connects to, at the
	// endpoint's port: the root service gives them, and the service's own
	// limits allow no others. With none, the endpoint's own name is used.
	Addresses []string

	client     *http.Client
	host, port string
}

// Why the model gave no verdict, as the record has it.
const (
	Unreachable = "unreachable" // no connection, or it broke
	Late        = "deadline"    // no answer within the deadline
	Status      = "status"      // the endpoint answered with an error
	Form        = "form"        // the answer was not in the form
	Ended       = "ended"       // the judge was stopped before the answer came
)

// fault is a failure to get an answer, with its kind.
type fault struct {
	kind string
	err  error
}

func (f *fault) Error() string { return f.err.Error() }

// maxReply is the most read of the endpoint's reply, and maxTokens the most
// that any one number in its count of tokens is taken for: it is the
// endpoint's word, and must not overflow the month's count.
const (
	maxReply  = 256 << 10
	maxTokens = 10_000_000
)

// dialWait is how long one of the endpoint's addresses has to answer before
// the next is tried, as where a network has IPv6 in name only.
const dialWait = 3 * time.Second

// counted adds up the endpoint's own numbers of tokens, each within reason.
func counted(numbers ...int) int {
	all := 0
	for _, n := range numbers {
		all += min(max(n, 0), maxTokens)
	}
	return all
}

// Prepare checks the endpoint's address and makes its one way out: to the
// endpoint, through no proxy, following no redirection.
func (e *Endpoint) Prepare() error {
	u, err := url.Parse(e.URL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("the endpoint %q is not an http or https address", e.URL)
	}
	if e.API != "" && e.API != OpenAI && e.API != Anthropic {
		return fmt.Errorf("the endpoint's form %q is neither %s nor %s", e.API, OpenAI, Anthropic)
	}
	if e.Model == "" {
		return errors.New("no model is named")
	}
	e.host, e.port = u.Hostname(), u.Port()
	if e.port == "" {
		e.port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	for _, a := range e.Addresses {
		if net.ParseIP(a) == nil {
			return fmt.Errorf("%q is not an address", a)
		}
	}
	e.client = &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           e.dial,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 5 * time.Minute,
			MaxIdleConns:          2,
			IdleConnTimeout:       time.Minute,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return nil
}

// dial connects to the endpoint and to nothing else: whatever is asked for,
// it must be the endpoint's own host and port, and the connection goes to
// one of the addresses given for it.
func (e *Endpoint) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != e.host || port != e.port {
		return nil, fmt.Errorf("%s is not the endpoint", addr)
	}
	var d net.Dialer
	if len(e.Addresses) == 0 {
		return d.DialContext(ctx, "tcp", addr)
	}
	for _, a := range e.Addresses {
		one, cancel := context.WithTimeout(ctx, dialWait)
		var conn net.Conn
		conn, err = d.DialContext(one, "tcp", net.JoinHostPort(a, e.port))
		cancel()
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
}

// key reads the judge's key, or "" if it has none.
func (e *Endpoint) key() (string, error) {
	if e.KeyFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(e.KeyFile)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// Ask gives the model its instructions and one document, and returns what
// it answered and how many tokens the endpoint says that took. A failure
// is a *fault, and says how many tokens were probably spent all the same.
//
// The request holds nothing but the model's name and the two texts. No
// setting of how the model chooses its words is sent, nor a limit on the
// answer's length in the common form: endpoints name and refuse these
// differently, and some refuse a request that holds one they do not know.
// Anthropic's form cannot do without the limit, so it alone sends one.
func (e *Endpoint) Ask(ctx context.Context, system, user string) (string, int, error) {
	key, err := e.key()
	if err != nil {
		return "", 0, &fault{Unreachable, fmt.Errorf("reading the judge's key: %w", err)}
	}
	var body []byte
	path := "/chat/completions"
	head := http.Header{"Content-Type": {"application/json"}}
	if e.API == Anthropic {
		path = "/messages"
		body, _ = json.Marshal(map[string]any{"model": e.Model, "max_tokens": 2048, "system": system,
			"messages": []any{map[string]string{"role": "user", "content": user}}})
		head.Set("anthropic-version", "2023-06-01")
		if key != "" {
			head.Set("x-api-key", key)
		}
	} else {
		body, _ = json.Marshal(map[string]any{"model": e.Model, "stream": false,
			"messages": []any{map[string]string{"role": "system", "content": system}, map[string]string{"role": "user", "content": user}}})
		if key != "" {
			head.Set("Authorization", "Bearer "+key)
		}
	}
	// What was sent and not answered is paid for all the same, as far as
	// anyone can tell: a third of its bytes is a fair count of its tokens.
	sent := len(body)/3 + 1
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(e.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return "", 0, &fault{Unreachable, err}
	}
	req.Header = head
	resp, err := e.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", sent, &fault{Late, errors.New("the endpoint did not answer in time")}
		}
		return "", 0, &fault{Unreachable, errors.New("the endpoint could not be reached")}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	switch {
	case err != nil && ctx.Err() != nil:
		return "", sent, &fault{Late, errors.New("the endpoint did not answer in time")}
	case err != nil:
		return "", sent, &fault{Unreachable, errors.New("the endpoint's answer broke off")}
	case resp.StatusCode != http.StatusOK:
		return "", 0, &fault{Status, fmt.Errorf("the endpoint answered with status %d", resp.StatusCode)}
	case len(raw) > maxReply:
		return "", sent + maxReply/3, &fault{Form, errors.New("the endpoint's answer is too long")}
	}
	text, tokens, ok := e.read(raw)
	if tokens <= 0 {
		tokens = sent + len(raw)/3
	}
	if !ok {
		return "", tokens, &fault{Form, errors.New("the endpoint's answer holds no text")}
	}
	return text, tokens, nil
}

// read takes the model's text, and the tokens used, out of a reply.
func (e *Endpoint) read(raw []byte) (text string, tokens int, ok bool) {
	if e.API == Anthropic {
		var out struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Stop  string `json:"stop_reason"`
			Usage struct {
				In      int `json:"input_tokens"`
				Out     int `json:"output_tokens"`
				Written int `json:"cache_creation_input_tokens"`
				Read    int `json:"cache_read_input_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(raw, &out) != nil {
			return "", 0, false
		}
		for _, b := range out.Content {
			if b.Type == "text" {
				text += b.Text
				ok = true
			}
		}
		// An answer that was cut short, or refused, is no answer.
		ok = ok && (out.Stop == "" || out.Stop == "end_turn" || out.Stop == "stop_sequence")
		return text, counted(out.Usage.In, out.Usage.Out, out.Usage.Written, out.Usage.Read), ok
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
			Total      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return "", 0, false
	}
	tokens = max(counted(out.Usage.Total), counted(out.Usage.Prompt, out.Usage.Completion))
	if len(out.Choices) != 1 {
		return "", tokens, false
	}
	c := out.Choices[0]
	// The text is a string, or, from some endpoints, a list of parts.
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	switch {
	case json.Unmarshal(c.Message.Content, &text) == nil:
		ok = true
	case json.Unmarshal(c.Message.Content, &parts) == nil:
		for _, p := range parts {
			if p.Type == "text" {
				text += p.Text
				ok = true
			}
		}
	}
	return text, tokens, ok && (c.Finish == "" || c.Finish == "stop")
}
