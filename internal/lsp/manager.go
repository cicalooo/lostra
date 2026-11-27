package lsp

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lostra/internal/config"
	"lostra/internal/event"
)

const defaultDiagWait = 400 * time.Millisecond

// Manager lazily attaches configured project language servers on file edits
// and collects post-edit diagnostics for model self-correction.
type Manager struct {
	cfg           config.LSPConfig
	workspaceRoot string
	waitTimeout   time.Duration

	mu      sync.Mutex
	clients map[string]*Client // serverName -> client
	extMap  map[string]string  // ".ext" -> serverName
}

// NewManager creates an LSP Manager from config.LSPConfig.
func NewManager(cfg config.LSPConfig, workspaceRoot string) *Manager {
	wait := defaultDiagWait
	if cfg.DiagnosticWaitMs > 0 {
		wait = time.Duration(cfg.DiagnosticWaitMs) * time.Millisecond
	}
	extMap := make(map[string]string)
	for name, entry := range cfg.Servers {
		for _, ext := range entry.Extensions {
			norm := strings.ToLower(strings.TrimSpace(ext))
			if norm != "" && !strings.HasPrefix(norm, ".") {
				norm = "." + norm
			}
			if norm != "" {
				extMap[norm] = name
			}
		}
	}
	return &Manager{
		cfg:           cfg,
		workspaceRoot: workspaceRoot,
		waitTimeout:   wait,
		clients:       make(map[string]*Client),
		extMap:        extMap,
	}
}

// RegisterClient attaches a pre-initialized LSP Client for extension ext.
func (m *Manager) RegisterClient(ext, serverName string, client *Client) {
	norm := strings.ToLower(strings.TrimSpace(ext))
	if norm != "" && !strings.HasPrefix(norm, ".") {
		norm = "." + norm
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.extMap[norm] = serverName
	m.clients[serverName] = client
}

// DiagnoseAfterEdit notifies the matching LSP server for absPath and waits
// briefly for updated diagnostics.
func (m *Manager) DiagnoseAfterEdit(ctx context.Context, absPath, relPath, content string) (string, []event.DiagnosticItem, error) {
	if !m.cfg.Enabled {
		return "", nil, nil
	}
	ext := strings.ToLower(filepath.Ext(absPath))
	client, serverName, err := m.clientForExt(ctx, ext)
	if err != nil || client == nil {
		return serverName, nil, err
	}

	prevGen, err := client.NotifyFileChanged(ctx, absPath, content)
	if err != nil {
		return serverName, nil, err
	}
	diags := client.WaitForDiagnostics(ctx, absPath, prevGen, m.waitTimeout)
	return serverName, diags, nil
}

func (m *Manager) clientForExt(ctx context.Context, ext string) (*Client, string, error) {
	m.mu.Lock()
	serverName, ok := m.extMap[ext]
	if !ok {
		m.mu.Unlock()
		return nil, "", nil
	}
	if client, exists := m.clients[serverName]; exists {
		m.mu.Unlock()
		return client, serverName, nil
	}
	entry, hasCfg := m.cfg.Servers[serverName]
	root := m.workspaceRoot
	m.mu.Unlock()

	if !hasCfg || strings.TrimSpace(entry.Command) == "" {
		return nil, serverName, nil
	}
	client, err := StartCommand(ctx, serverName, entry.Command, entry.Args, root)
	if err != nil {
		return nil, serverName, err
	}

	m.mu.Lock()
	if existing, exists := m.clients[serverName]; exists {
		m.mu.Unlock()
		_ = client.Close()
		return existing, serverName, nil
	}
	m.clients[serverName] = client
	m.mu.Unlock()
	return client, serverName, nil
}

// Close shuts down every active LSP client.
func (m *Manager) Close() error {
	m.mu.Lock()
	clients := make([]*Client, 0, len(m.clients))
	for _, c := range m.clients {
		clients = append(clients, c)
	}
	m.clients = make(map[string]*Client)
	m.mu.Unlock()

	var firstErr error
	for _, c := range clients {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// FormatDiagnostics renders LSP diagnostics into a compact block suitable for
// appending directly to EditTool's tool_result.
func FormatDiagnostics(serverName, relPath string, diags []event.DiagnosticItem) string {
	if len(diags) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nLSP Diagnostics (%s) for %s:", serverName, relPath)
	for _, d := range diags {
		fmt.Fprintf(&b, "\n  %s:%d:%d [%s] %s", relPath, d.Line, d.Col, d.Severity, d.Message)
	}
	return b.String()
}
