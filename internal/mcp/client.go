// Package mcp implements a Model Context Protocol (MCP) client bridge
// supporting both stdio and HTTP/SSE transports with dynamic tool registration.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ToolInfo describes a single MCP tool returned by tools/list.
type ToolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// CallResult captures text output returned by tools/call.
type CallResult struct {
	Text    string
	IsError bool
}

// Client abstracts stdio and HTTP/SSE MCP server connections.
type Client interface {
	Name() string
	Initialize(ctx context.Context) error
	ListTools(ctx context.Context) ([]ToolInfo, error)
	CallTool(ctx context.Context, name string, args map[string]any) (CallResult, error)
	Close() error
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type listToolsResult struct {
	Tools []ToolInfo `json:"tools"`
}

type callToolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

type stdioProcStream struct {
	io.WriteCloser
	io.ReadCloser
	cmd *exec.Cmd
}

func (s *stdioProcStream) Close() error {
	_ = s.WriteCloser.Close()
	_ = s.ReadCloser.Close()
	if s.cmd != nil {
		_ = s.cmd.Wait()
	}
	return nil
}

// StdioClient communicates with an MCP server over newline-delimited JSON-RPC.
type StdioClient struct {
	name string
	rwc  io.ReadWriteCloser
	wmu  sync.Mutex

	nextID atomic.Int64

	pendMu  sync.Mutex
	pending map[int64]chan rpcEnvelope

	closeOnce sync.Once
	readerEnd chan struct{}
}

// StartStdioClient spawns an MCP stdio subprocess and wires JSON-RPC framing.
func StartStdioClient(name, command string, args []string) (*StdioClient, error) {
	cmd := exec.Command(command, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return NewStdioClientFromStream(name, &stdioProcStream{WriteCloser: stdin, ReadCloser: stdout, cmd: cmd}), nil
}

// NewStdioClientFromStream wraps an io.ReadWriteCloser (e.g. io.Pipe) for MCP stdio.
func NewStdioClientFromStream(name string, rwc io.ReadWriteCloser) *StdioClient {
	c := &StdioClient{
		name:      name,
		rwc:       rwc,
		pending:   make(map[int64]chan rpcEnvelope),
		readerEnd: make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func (c *StdioClient) Name() string { return c.name }

func (c *StdioClient) Initialize(ctx context.Context) error {
	if _, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "lostra", "version": "0.4.0"},
	}); err != nil {
		return err
	}
	return c.notify("notifications/initialized", map[string]any{})
}

func (c *StdioClient) ListTools(ctx context.Context) ([]ToolInfo, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var res listToolsResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return res.Tools, nil
}

func (c *StdioClient) CallTool(ctx context.Context, name string, args map[string]any) (CallResult, error) {
	raw, err := c.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return CallResult{}, err
	}
	return decodeCallToolResult(raw)
}

func (c *StdioClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.rwc.Close()
		<-c.readerEnd
	})
	return err
}

func (c *StdioClient) notify(method string, params any) error {
	return c.writeLine(rpcEnvelope{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (c *StdioClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcEnvelope, 1)
	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()

	cleanup := func() {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
	}

	if err := c.writeLine(rpcEnvelope{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	}); err != nil {
		cleanup()
		return nil, err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, fmt.Errorf("mcp %s error (%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-c.readerEnd:
		cleanup()
		return nil, errors.New("mcp: stdio stream closed")
	}
}

func (c *StdioClient) writeLine(msg rpcEnvelope) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.rwc.Write(b)
	return err
}

func (c *StdioClient) readLoop() {
	defer close(c.readerEnd)
	br := bufio.NewReaderSize(c.rwc, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var msg rpcEnvelope
			if uErr := json.Unmarshal(bytes.TrimSpace(line), &msg); uErr == nil && msg.ID != nil {
				c.pendMu.Lock()
				ch, ok := c.pending[*msg.ID]
				if ok {
					delete(c.pending, *msg.ID)
				}
				c.pendMu.Unlock()
				if ok {
					ch <- msg
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// HTTPClient communicates with an MCP server over HTTP JSON-RPC / SSE.
type HTTPClient struct {
	name       string
	url        string
	headers    map[string]string
	httpClient *http.Client
	nextID     atomic.Int64
}

// NewHTTPClient creates an HTTP/SSE MCP Client.
func NewHTTPClient(name, endpointURL string, headers map[string]string, httpClient *http.Client) *HTTPClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &HTTPClient{
		name:       name,
		url:        endpointURL,
		headers:    headers,
		httpClient: httpClient,
	}
}

func (c *HTTPClient) Name() string { return c.name }

func (c *HTTPClient) Initialize(ctx context.Context) error {
	_, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "lostra", "version": "0.4.0"},
	})
	return err
}

func (c *HTTPClient) ListTools(ctx context.Context) ([]ToolInfo, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var res listToolsResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return res.Tools, nil
}

func (c *HTTPClient) CallTool(ctx context.Context, name string, args map[string]any) (CallResult, error) {
	raw, err := c.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return CallResult{}, err
	}
	return decodeCallToolResult(raw)
}

func (c *HTTPClient) Close() error { return nil }

func (c *HTTPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	bodyBytes, err := json.Marshal(rpcEnvelope{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("mcp HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return parseSSERPCResult(resp.Body, id)
	}

	var env rpcEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, err
	}
	if env.Error != nil {
		return nil, fmt.Errorf("mcp %s error (%d): %s", method, env.Error.Code, env.Error.Message)
	}
	return env.Result, nil
}

func parseSSERPCResult(r io.Reader, expectedID int64) (json.RawMessage, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var dataBuf bytes.Buffer
	for {
		line, err := br.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" && dataBuf.Len() > 0 {
			var env rpcEnvelope
			if uErr := json.Unmarshal(bytes.TrimSpace(dataBuf.Bytes()), &env); uErr == nil {
				if env.ID == nil || *env.ID == expectedID {
					if env.Error != nil {
						return nil, fmt.Errorf("mcp SSE error (%d): %s", env.Error.Code, env.Error.Message)
					}
					return env.Result, nil
				}
			}
			dataBuf.Reset()
		} else if strings.HasPrefix(trimmed, "data:") {
			val := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(val)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && dataBuf.Len() > 0 {
				var env rpcEnvelope
				if uErr := json.Unmarshal(bytes.TrimSpace(dataBuf.Bytes()), &env); uErr == nil {
					if env.Error != nil {
						return nil, fmt.Errorf("mcp SSE error (%d): %s", env.Error.Code, env.Error.Message)
					}
					return env.Result, nil
				}
			}
			return nil, errors.New("mcp: SSE stream ended without matching JSON-RPC result")
		}
	}
}

func decodeCallToolResult(raw json.RawMessage) (CallResult, error) {
	var res callToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return CallResult{}, err
	}
	var texts []string
	for _, block := range res.Content {
		if block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return CallResult{
		Text:    strings.Join(texts, "\n"),
		IsError: res.IsError,
	}, nil
}
