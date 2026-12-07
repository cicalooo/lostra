// Package lsp runs language servers to report diagnostics after edits.
package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lostra/internal/config"
)

// Manager starts servers lazily per file extension.
type Manager struct {
	ws      string
	cfg     config.LSP
	mu      sync.Mutex
	clients map[string]*client // by server name
	failed  map[string]bool
}

// NewManager builds a manager; nothing starts until a matching file is edited.
func NewManager(ws string, cfg config.LSP) *Manager {
	return &Manager{ws: ws, cfg: cfg, clients: map[string]*client{}, failed: map[string]bool{}}
}

// Diagnostics opens path in its language server and returns error/warning
// diagnostics as text ("" when none or no server applies).
func (m *Manager) Diagnostics(ctx context.Context, path string) string {
	if m == nil || !m.cfg.Enabled {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(path))
	m.mu.Lock()
	var name string
	var srv config.LSPServer
	for n, s := range m.cfg.Servers {
		for _, e := range s.Extensions {
			if strings.EqualFold(e, ext) || strings.EqualFold("."+strings.TrimPrefix(e, "."), ext) {
				name, srv = n, s
			}
		}
	}
	if name == "" || m.failed[name] {
		m.mu.Unlock()
		return ""
	}
	c := m.clients[name]
	m.mu.Unlock()
	if c == nil {
		var err error
		c, err = startClient(ctx, m.ws, srv)
		m.mu.Lock()
		if err != nil {
			m.failed[name] = true
			m.mu.Unlock()
			return "lsp " + name + " unavailable: " + err.Error()
		}
		m.clients[name] = c
		m.mu.Unlock()
	}
	diags, err := c.check(ctx, path)
	if err != nil || len(diags) == 0 {
		return ""
	}
	rel, _ := filepath.Rel(m.ws, path)
	var b strings.Builder
	fmt.Fprintf(&b, "diagnostics for %s (%s):\n", rel, name)
	for i, d := range diags {
		if i == 20 {
			fmt.Fprintf(&b, "… %d more\n", len(diags)-20)
			break
		}
		sev := "error"
		if d.Severity == 2 {
			sev = "warning"
		}
		fmt.Fprintf(&b, "%s:%d:%d %s: %s\n", rel, d.Range.Start.Line+1, d.Range.Start.Character+1, sev, d.Message)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Stop shuts every server down.
func (m *Manager) Stop() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.clients {
		c.close()
	}
	m.clients = map[string]*client{}
}

type diagnostic struct {
	Range struct {
		Start struct{ Line, Character int } `json:"start"`
	} `json:"range"`
	Severity int    `json:"severity"`
	Message  string `json:"message"`
}

type client struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	wmu     sync.Mutex
	id      atomic.Int64
	mu      sync.Mutex
	pending map[int64]chan json.RawMessage
	diags   map[string]chan []diagnostic // uri -> waiter
	opened  map[string]int               // uri -> version
	done    chan struct{}
}

func startClient(ctx context.Context, ws string, s config.LSPServer) (*client, error) {
	cmd := exec.Command(s.Command, s.Args...)
	cmd.Dir = ws
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &client{cmd: cmd, in: in, pending: map[int64]chan json.RawMessage{}, diags: map[string]chan []diagnostic{},
		opened: map[string]int{}, done: make(chan struct{})}
	go c.read(out)
	ictx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	root := uri(ws)
	if _, err := c.call(ictx, "initialize", map[string]any{
		"processId": os.Getpid(), "rootUri": root,
		"workspaceFolders": []any{map[string]any{"uri": root, "name": filepath.Base(ws)}},
		"capabilities": map[string]any{"textDocument": map[string]any{
			"publishDiagnostics": map[string]any{"relatedInformation": false},
			"synchronization":    map[string]any{"didSave": true}}},
	}); err != nil {
		c.close()
		return nil, err
	}
	_ = c.send(map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}})
	return c, nil
}

func uri(p string) string { return (&url.URL{Scheme: "file", Path: p}).String() }

func (c *client) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = fmt.Fprintf(c.in, "Content-Length: %d\r\n\r\n%s", len(b), b)
	return err
}

func (c *client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.id.Add(1)
	ch := make(chan json.RawMessage, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		return r, nil
	case <-c.done:
		return nil, fmt.Errorf("language server exited")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *client) read(r io.Reader) {
	defer close(c.done)
	br := bufio.NewReader(r)
	for {
		n := 0
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
				n, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		if n <= 0 {
			continue
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(br, body); err != nil {
			return
		}
		var msg struct {
			ID     *json.RawMessage `json:"id"`
			Method string           `json:"method"`
			Params json.RawMessage  `json:"params"`
			Result json.RawMessage  `json:"result"`
		}
		if json.Unmarshal(body, &msg) != nil {
			continue
		}
		switch {
		case msg.Method == "textDocument/publishDiagnostics":
			var p struct {
				URI         string       `json:"uri"`
				Diagnostics []diagnostic `json:"diagnostics"`
			}
			if json.Unmarshal(msg.Params, &p) == nil {
				c.mu.Lock()
				ch := c.diags[p.URI]
				delete(c.diags, p.URI)
				c.mu.Unlock()
				if ch != nil {
					ch <- p.Diagnostics
				}
			}
		case msg.Method != "" && msg.ID != nil:
			// server request (workspace/configuration etc.): answer null
			_ = c.send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": nil})
		case msg.ID != nil:
			var id int64
			if json.Unmarshal(*msg.ID, &id) == nil {
				c.mu.Lock()
				ch := c.pending[id]
				delete(c.pending, id)
				c.mu.Unlock()
				if ch != nil {
					ch <- msg.Result
				}
			}
		}
	}
}

// check (re)opens the file and waits briefly for diagnostics.
func (c *client) check(ctx context.Context, path string) ([]diagnostic, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	u := uri(path)
	ch := make(chan []diagnostic, 1)
	c.mu.Lock()
	c.diags[u] = ch
	ver, open := c.opened[u]
	c.opened[u] = ver + 1
	c.mu.Unlock()
	if !open {
		err = c.send(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": map[string]any{
			"textDocument": map[string]any{"uri": u, "languageId": langID(path), "version": ver + 1, "text": string(data)}}})
	} else {
		err = c.send(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": map[string]any{
			"textDocument":   map[string]any{"uri": u, "version": ver + 1},
			"contentChanges": []any{map[string]any{"text": string(data)}}}})
		_ = c.send(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didSave", "params": map[string]any{
			"textDocument": map[string]any{"uri": u}}})
	}
	if err != nil {
		return nil, err
	}
	select {
	case d := <-ch:
		var out []diagnostic
		for _, x := range d {
			if x.Severity == 0 || x.Severity <= 2 {
				out = append(out, x)
			}
		}
		return out, nil
	case <-time.After(4 * time.Second):
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *client) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = c.call(ctx, "shutdown", nil)
	_ = c.send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	_ = c.in.Close()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		_ = c.cmd.Process.Kill()
	}
	_ = c.cmd.Wait()
}

func langID(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".ts":
		return "typescript"
	case ".tsx":
		return "typescriptreact"
	case ".js":
		return "javascript"
	case ".rs":
		return "rust"
	case ".c", ".h":
		return "c"
	case ".cpp", ".cc", ".hpp":
		return "cpp"
	}
	return strings.TrimPrefix(filepath.Ext(path), ".")
}
