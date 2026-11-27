package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/tools"
)

// Manager connects configured stdio and HTTP/SSE MCP servers and dynamically
// registers discovered tools into tools.Registry with permission gating.
type Manager struct {
	cfg     config.MCPConfig
	mu      sync.Mutex
	clients []Client
}

// NewManager creates an MCP Manager from config.MCPConfig.
func NewManager(cfg config.MCPConfig) *Manager {
	return &Manager{cfg: cfg}
}

// RegisterClient adds a pre-constructed Client (e.g. pipe or test server)
// before calling ConnectAndRegister.
func (m *Manager) RegisterClient(c Client) {
	if c == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clients = append(m.clients, c)
}

// ConnectAndRegister initializes all configured enabled servers plus any
// pre-registered clients, discovers their tools, and registers each as an
// MCPTool (`mcp:<server>:<tool>`) in reg.
func (m *Manager) ConnectAndRegister(ctx context.Context, reg *tools.Registry) (int, error) {
	if reg == nil {
		return 0, nil
	}

	for name, srv := range m.cfg.Servers {
		if !srv.Enabled {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(srv.Transport)) {
		case "stdio":
			if srv.Command == "" {
				continue
			}
			c, err := StartStdioClient(name, srv.Command, srv.Args)
			if err != nil {
				return 0, fmt.Errorf("mcp %s stdio: %w", name, err)
			}
			m.RegisterClient(c)
		case "http", "sse":
			if srv.URL == "" {
				continue
			}
			m.RegisterClient(NewHTTPClient(name, srv.URL, srv.Headers, nil))
		}
	}

	m.mu.Lock()
	clients := append([]Client(nil), m.clients...)
	m.mu.Unlock()

	registered := 0
	for _, c := range clients {
		if err := c.Initialize(ctx); err != nil {
			return registered, fmt.Errorf("mcp %s init: %w", c.Name(), err)
		}
		toolInfos, err := c.ListTools(ctx)
		if err != nil {
			return registered, fmt.Errorf("mcp %s tools/list: %w", c.Name(), err)
		}
		for _, ti := range toolInfos {
			reg.Register(&MCPTool{
				serverName: c.Name(),
				info:       ti,
				client:     c,
			})
			registered++
		}
	}
	return registered, nil
}

// Close closes all managed MCP clients.
func (m *Manager) Close() error {
	m.mu.Lock()
	clients := append([]Client(nil), m.clients...)
	m.clients = nil
	m.mu.Unlock()

	var firstErr error
	for _, c := range clients {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// MCPTool wraps a remote MCP tool as a first-class tools.Tool with scoped
// permission gating and streaming tool_output_delta support.
type MCPTool struct {
	serverName string
	info       ToolInfo
	client     Client
}

func (t *MCPTool) Name() string        { return fmt.Sprintf("mcp:%s:%s", t.serverName, t.info.Name) }
func (t *MCPTool) ReadOnly() bool      { return false }
func (t *MCPTool) Description() string { return t.info.Description }
func (t *MCPTool) Parameters() map[string]any {
	if t.info.InputSchema != nil {
		return t.info.InputSchema
	}
	return map[string]any{"type": "object"}
}

func (t *MCPTool) Execute(ctx context.Context, ec tools.ExecContext, args map[string]any) (tools.Result, error) {
	if ok, reason, pErr := tools.CheckPermission(ctx, ec, t.Name(), t.info.Name, true); pErr != nil {
		return tools.Result{OK: false, Summary: t.Name() + " cancelled", Output: reason}, pErr
	} else if !ok {
		return tools.Result{OK: false, Summary: t.Name() + " denied", Output: reason}, nil
	}

	res, err := t.client.CallTool(ctx, t.info.Name, args)
	if err != nil {
		return tools.Result{OK: false, Summary: t.Name() + " failed", Output: err.Error()}, nil
	}

	if ec.Bus != nil && res.Text != "" {
		env, eErr := event.NewEnvelope(ec.SessionID, ec.TurnID, event.TypeToolOutputDelta, event.ToolOutputDeltaPayload{
			CallID: ec.CallID,
			Stream: "stdout",
			Delta:  res.Text,
		})
		if eErr == nil {
			_, _ = ec.Bus.Publish(ctx, env)
		}
	}

	return tools.Result{
		OK:      !res.IsError,
		Summary: fmt.Sprintf("%s (%s)", t.Name(), statusWord(!res.IsError)),
		Output:  res.Text,
	}, nil
}

func statusWord(ok bool) string {
	if ok {
		return "ok"
	}
	return "error"
}
