// Package lsp implements a lightweight JSON-RPC 2.0 Language Server Protocol
// client and manager that delivers post-edit diagnostics directly into tool
// results so the model can self-correct in the same turn.
package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lostra/internal/event"
)

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type publishDiagnosticsParams struct {
	URI         string          `json:"uri"`
	Diagnostics []lspDiagnostic `json:"diagnostics"`
}

type lspDiagnostic struct {
	Range struct {
		Start struct {
			Line      int `json:"line"`
			Character int `json:"character"`
		} `json:"start"`
	} `json:"range"`
	Severity int    `json:"severity"`
	Message  string `json:"message"`
}

type diagSnapshot struct {
	gen   uint64
	items []event.DiagnosticItem
}

type procStream struct {
	io.WriteCloser
	io.ReadCloser
	cmd *exec.Cmd
}

func (p *procStream) Close() error {
	_ = p.WriteCloser.Close()
	_ = p.ReadCloser.Close()
	if p.cmd != nil {
		_ = p.cmd.Wait()
	}
	return nil
}

// Client is a JSON-RPC 2.0 Content-Length framed LSP client.
type Client struct {
	name string
	rwc  io.ReadWriteCloser
	wmu  sync.Mutex

	nextID atomic.Int64

	pendMu  sync.Mutex
	pending map[int64]chan rpcMessage

	diagMu   sync.Mutex
	diags    map[string]diagSnapshot
	notifyCh chan struct{}

	docMu    sync.Mutex
	versions map[string]int

	closeOnce sync.Once
	readerEnd chan struct{}
}

// StartCommand launches an LSP subprocess over stdio and initializes it.
func StartCommand(ctx context.Context, name, command string, args []string, rootDir string) (*Client, error) {
	cmd := exec.Command(command, args...)
	if rootDir != "" {
		cmd.Dir = rootDir
	}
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
	c := NewClientFromStream(&procStream{WriteCloser: stdin, ReadCloser: stdout, cmd: cmd}, name)
	if err := c.Initialize(ctx, rootDir); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// NewClientFromStream wraps an arbitrary io.ReadWriteCloser for LSP JSON-RPC.
func NewClientFromStream(rwc io.ReadWriteCloser, name string) *Client {
	c := &Client{
		name:      name,
		rwc:       rwc,
		pending:   make(map[int64]chan rpcMessage),
		diags:     make(map[string]diagSnapshot),
		notifyCh:  make(chan struct{}),
		versions:  make(map[string]int),
		readerEnd: make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// Name returns the server identifier.
func (c *Client) Name() string { return c.name }

// Initialize performs the LSP initialize + initialized handshake.
func (c *Client) Initialize(ctx context.Context, rootDir string) error {
	params := map[string]any{
		"processId": nil,
		"rootUri":   fileURI(rootDir),
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"publishDiagnostics": map[string]any{},
			},
		},
	}
	if _, err := c.call(ctx, "initialize", params); err != nil {
		return err
	}
	return c.notify("initialized", map[string]any{})
}

// NotifyFileChanged sends didOpen (if new) or didChange + didSave, returning
// the diagnostics generation prior to notification so callers can wait for new
// diagnostics.
func (c *Client) NotifyFileChanged(ctx context.Context, absPath, content string) (uint64, error) {
	uri := fileURI(absPath)

	c.diagMu.Lock()
	prevGen := c.diags[uri].gen
	c.diagMu.Unlock()

	c.docMu.Lock()
	ver, opened := c.versions[uri]
	if !opened {
		c.versions[uri] = 1
	} else {
		ver++
		c.versions[uri] = ver
	}
	c.docMu.Unlock()

	if !opened {
		if err := c.notify("textDocument/didOpen", map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": languageIDForPath(absPath),
				"version":    1,
				"text":       content,
			},
		}); err != nil {
			return prevGen, err
		}
	} else {
		if err := c.notify("textDocument/didChange", map[string]any{
			"textDocument": map[string]any{
				"uri":     uri,
				"version": ver,
			},
			"contentChanges": []map[string]any{
				{"text": content},
			},
		}); err != nil {
			return prevGen, err
		}
	}

	_ = c.notify("textDocument/didSave", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"text":         content,
	})
	return prevGen, nil
}

// WaitForDiagnostics waits up to waitTimeout for diagnostics newer than afterGen.
func (c *Client) WaitForDiagnostics(ctx context.Context, absPath string, afterGen uint64, waitTimeout time.Duration) []event.DiagnosticItem {
	uri := fileURI(absPath)
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	for {
		c.diagMu.Lock()
		snap := c.diags[uri]
		ch := c.notifyCh
		c.diagMu.Unlock()

		if snap.gen > afterGen {
			out := make([]event.DiagnosticItem, len(snap.items))
			copy(out, snap.items)
			return out
		}

		select {
		case <-ch:
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return nil
		case <-c.readerEnd:
			return nil
		}
	}
}

// Close shuts down the LSP client and closes its underlying stream cleanly.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.rwc.Close()
		<-c.readerEnd
	})
	return err
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcMessage, 1)

	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()

	cleanup := func() {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
	}

	rawParams, err := json.Marshal(params)
	if err != nil {
		cleanup()
		return nil, err
	}
	msg := rpcMessage{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  rawParams,
	}
	if err := c.writeFrame(msg); err != nil {
		cleanup()
		return nil, err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, fmt.Errorf("lsp %s error (%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-c.readerEnd:
		cleanup()
		return nil, errors.New("lsp: stream closed")
	}
}

func (c *Client) notify(method string, params any) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.writeFrame(rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  rawParams,
	})
}

func (c *Client) writeFrame(msg rpcMessage) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	frame := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = io.WriteString(c.rwc, frame)
	return err
}

func (c *Client) readLoop() {
	defer close(c.readerEnd)
	br := bufio.NewReader(c.rwc)
	for {
		contentLen := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
				val := strings.TrimSpace(trimmed[len("content-length:"):])
				if n, pErr := strconv.Atoi(val); pErr == nil {
					contentLen = n
				}
			}
		}
		if contentLen <= 0 {
			continue
		}
		buf := make([]byte, contentLen)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
		var msg rpcMessage
		if err := json.Unmarshal(bytes.TrimSpace(buf), &msg); err != nil {
			continue
		}
		if msg.ID != nil {
			c.pendMu.Lock()
			ch, ok := c.pending[*msg.ID]
			if ok {
				delete(c.pending, *msg.ID)
			}
			c.pendMu.Unlock()
			if ok {
				ch <- msg
			}
			continue
		}
		if msg.Method == "textDocument/publishDiagnostics" {
			c.handlePublishDiagnostics(msg.Params)
		}
	}
}

func (c *Client) handlePublishDiagnostics(raw json.RawMessage) {
	var p publishDiagnosticsParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	items := make([]event.DiagnosticItem, 0, len(p.Diagnostics))
	for _, d := range p.Diagnostics {
		items = append(items, event.DiagnosticItem{
			Line:     d.Range.Start.Line + 1,
			Col:      d.Range.Start.Character + 1,
			Severity: severityName(d.Severity),
			Message:  d.Message,
		})
	}

	c.diagMu.Lock()
	snap := c.diags[p.URI]
	snap.gen++
	snap.items = items
	c.diags[p.URI] = snap
	close(c.notifyCh)
	c.notifyCh = make(chan struct{})
	c.diagMu.Unlock()
}

func severityName(s int) string {
	switch s {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "info"
	case 4:
		return "hint"
	default:
		return "error"
	}
}

func fileURI(absPath string) string {
	clean := filepath.ToSlash(filepath.Clean(absPath))
	u := url.URL{Scheme: "file", Path: clean}
	return u.String()
}

func languageIDForPath(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".go":
		return "go"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx":
		return "javascript"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	default:
		return "plaintext"
	}
}
