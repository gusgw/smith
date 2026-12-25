package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Tool is a tool the bridge offers the agent over OpenCode's client tool
// connection (the experimental "client MCP"). The model sees it as
// "<client name>_<tool name>".
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any // JSON Schema properties; "type":"object" is added
	Handler     func(ctx context.Context, args map[string]any, sessionID string) (string, error)
}

const sessionMetaKey = "ai.opencode/sessionID"

// ToolServer describes the tools the bridge offers under one client name.
type ToolServer struct {
	Name      string // the client name; tools appear as Name_tool
	Directory string // the sessions' working folder
	Tools     []Tool
	// OnConnect, if set, is called each time the server has initialised
	// the connection, so the caller can report that tools are available.
	OnConnect func()
}

// ServeTools offers the tools to the server, reconnecting with back-off
// until ctx ends. A handler's error reaches the model as a tool error.
func (c *Client) ServeTools(ctx context.Context, s ToolServer) error {
	delay := 500 * time.Millisecond
	for {
		connected := false
		_ = c.serveOnce(ctx, s, func() {
			connected = true
			if s.OnConnect != nil {
				s.OnConnect()
			}
		})
		if connected {
			delay = 500 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, 10*time.Second)
	}
}

func (c *Client) serveOnce(ctx context.Context, s ToolServer, initialised func()) error {
	name, directory, tools := s.Name, s.Directory, s.Tools
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return err
	}
	u.Scheme = strings.Replace(u.Scheme, "http", "ws", 1)
	u.Path = strings.TrimRight(u.Path, "/") + "/api/experimental/client-mcp"
	q := url.Values{}
	q.Set("name", name)
	q.Set("location[directory]", directory)
	u.RawQuery = q.Encode()
	hdr := http.Header{}
	req, _ := http.NewRequest(http.MethodGet, c.BaseURL, nil)
	req.SetBasicAuth("opencode", c.Password)
	hdr.Set("Authorization", req.Header.Get("Authorization"))
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPHeader: hdr, HTTPClient: c.HTTP})
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(16 * 1024 * 1024)
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string         `json:"protocolVersion"`
				Name            string         `json:"name"`
				Arguments       map[string]any `json:"arguments"`
				Meta            map[string]any `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.Method == "notifications/initialized" {
			initialised()
		}
		if len(msg.ID) == 0 || msg.Method == "" {
			continue // notifications and responses need no reply
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
		switch msg.Method {
		case "initialize":
			pv := msg.Params.ProtocolVersion
			if pv == "" {
				pv = "2025-11-25"
			}
			reply["result"] = map[string]any{"protocolVersion": pv, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": name, "version": "1.0.0"}}
		case "ping":
			reply["result"] = map[string]any{}
		case "tools/list":
			list := make([]any, len(tools))
			for i, t := range tools {
				schema := map[string]any{"type": "object"}
				for k, v := range t.InputSchema {
					schema[k] = v
				}
				list[i] = map[string]any{"name": t.Name, "description": t.Description, "inputSchema": schema}
			}
			reply["result"] = map[string]any{"tools": list}
		case "tools/call":
			reply["result"] = callTool(ctx, tools, msg.Params.Name, msg.Params.Arguments, msg.Params.Meta)
		default:
			reply["error"] = map[string]any{"code": -32601, "message": "Method not found: " + msg.Method}
		}
		b, _ := json.Marshal(reply)
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			return err
		}
	}
}

func callTool(ctx context.Context, tools []Tool, name string, args, meta map[string]any) map[string]any {
	for _, t := range tools {
		if t.Name != name {
			continue
		}
		sid, _ := meta[sessionMetaKey].(string)
		text, err := t.Handler(ctx, args, sid)
		if err != nil {
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": err.Error()}}, "isError": true}
		}
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
	}
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": fmt.Sprintf("unknown tool %q", name)}}, "isError": true}
}
