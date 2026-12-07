// Package mcp connects to Model Context Protocol servers over stdio and
// exposes their tools as lostra tools named mcp__<server>__<tool>.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lostra/internal/gate"
	"lostra/internal/tools"
)

const protocolVersion = "2025-06-18"

// Client is one connected stdio MCP server.
type Client struct {
	Name    string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	mu      sync.Mutex
	pending map[int64]chan rpcResponse
	nextID  atomic.Int64
	done    chan struct{}
	stderr  *tailBuffer
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 8192 {
		t.buf = t.buf[len(t.buf)-8192:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuffer) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.buf) }

// Start launches the server and performs the initialize handshake.
func Start(ctx context.Context, name, command string, args []string, env map[string]string) (*Client, error) {
	cmd := exec.Command(command, args...)
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(v))
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	c := &Client{Name: name, cmd: cmd, stdin: stdin, pending: map[int64]chan rpcResponse{}, done: make(chan struct{}), stderr: &tailBuffer{}}
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go c.readLoop(stdout)
	ictx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err = c.call(ictx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "lostra", "version": "2"},
	})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("mcp %s initialize: %w (stderr: %s)", name, err, strings.TrimSpace(c.stderr.String()))
	}
	_ = c.notify("notifications/initialized", map[string]any{})
	return c, nil
}

func (c *Client) readLoop(r io.Reader) {
	defer close(c.done)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var msg struct {
			ID     *json.RawMessage `json:"id"`
			Method string           `json:"method"`
			rpcResponse
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.ID == nil {
			continue // notifications and noise
		}
		if msg.Method != "" {
			// server→client request (sampling, roots…): refuse politely
			_ = c.write(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "not supported"}})
			continue
		}
		var id int64
		if json.Unmarshal(*msg.ID, &id) != nil {
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ok {
			ch <- msg.rpcResponse
		}
	}
}

func (c *Client) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

func (c *Client) notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if r.Error != nil {
			return nil, fmt.Errorf("%s: %s (%d)", method, r.Error.Message, r.Error.Code)
		}
		return r.Result, nil
	case <-c.done:
		return nil, errors.New("server exited")
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		_ = c.notify("notifications/cancelled", map[string]any{"requestId": id})
		return nil, ctx.Err()
	}
}

// ToolInfo is one tool from tools/list.
type ToolInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations struct {
		ReadOnlyHint bool `json:"readOnlyHint"`
	} `json:"annotations"`
}

// ListTools returns the server's tools (all pages).
func (c *Client) ListTools(ctx context.Context) ([]ToolInfo, error) {
	var all []ToolInfo
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var out struct {
			Tools      []ToolInfo `json:"tools"`
			NextCursor string     `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Tools...)
		if out.NextCursor == "" {
			return all, nil
		}
		cursor = out.NextCursor
	}
}

// CallTool invokes a tool and flattens text content.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (string, bool, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", true, err
	}
	var out struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			MIMEType string          `json:"mimeType"`
			Resource json.RawMessage `json:"resource"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", true, err
	}
	var b strings.Builder
	for _, p := range out.Content {
		switch p.Type {
		case "text":
			b.WriteString(p.Text + "\n")
		case "resource":
			b.WriteString(string(p.Resource) + "\n")
		default:
			fmt.Fprintf(&b, "[%s content (%s) omitted]\n", p.Type, p.MIMEType)
		}
	}
	if b.Len() == 0 && len(out.StructuredContent) > 0 {
		b.Write(out.StructuredContent)
	}
	return strings.TrimSpace(b.String()), out.IsError, nil
}

// Close ends the server.
func (c *Client) Close() {
	_ = c.stdin.Close()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
	}
	_ = c.cmd.Wait()
}

// Tool adapts an MCP tool to lostra's tool interface.
type Tool struct {
	Client *Client
	Info   ToolInfo
}

// Name is mcp__<server>__<tool>.
func (t Tool) Name() string { return "mcp__" + sanitize(t.Client.Name) + "__" + sanitize(t.Info.Name) }

// ReadOnly follows the server's readOnlyHint.
func (t Tool) ReadOnly() bool { return t.Info.Annotations.ReadOnlyHint }

// Description is the server's description.
func (t Tool) Description() string {
	return fmt.Sprintf("[MCP %s] %s", t.Client.Name, t.Info.Description)
}

// Schema is the server's input schema.
func (t Tool) Schema() json.RawMessage {
	if len(t.Info.InputSchema) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return t.Info.InputSchema
}

// Run gates and calls the tool.
func (t Tool) Run(ctx context.Context, env *tools.Env, args json.RawMessage) (tools.Result, error) {
	ans, err := env.Gate.Check(ctx, gate.Request{Tool: t.Name(), Target: string(args), ReadOnly: t.ReadOnly(),
		Summary: fmt.Sprintf("MCP %s.%s %s", t.Client.Name, t.Info.Name, clip(string(args), 200))})
	if err != nil {
		return tools.Result{}, err
	}
	if !ans.Allow {
		msg := "the user denied this MCP call"
		if ans.Feedback != "" {
			msg += "\nuser feedback: " + ans.Feedback
		}
		return tools.Result{Output: msg, IsError: true}, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	out, isErr, err := t.Client.CallTool(cctx, t.Info.Name, args)
	if err != nil {
		return tools.Errorf("%v", err), nil
	}
	return tools.Result{Output: env.Limit(out), IsError: isErr}, nil
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
