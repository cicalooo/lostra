package app

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"lostra/internal/event"
	"lostra/internal/lsp"
	"lostra/internal/mcp"
	"lostra/internal/tools"
)

// Extensions owns optional integrations: web tools, ast-grep, MCP, LSP.
type Extensions struct {
	e    *Env
	lsp  *lsp.Manager
	mu   sync.Mutex
	mcps []*mcp.Client
}

// NewExtensions builds the extension set.
func NewExtensions(e *Env) *Extensions {
	return &Extensions{e: e, lsp: lsp.NewManager(e.Opt.Workspace, e.Cfg.LSP)}
}

// RegisterTools adds tools that need no background process.
func (x *Extensions) RegisterTools() {
	cfg := x.e.Cfg
	x.e.Registry.Add(tools.ViewMedia{})
	if cfg.Web.Enabled {
		wc := tools.WebConfig{FirecrawlURL: cfg.Web.FirecrawlURL, SearchURL: cfg.Web.SearchURL,
			Timeout: cfg.Web.Timeout.D(), MaxBytes: cfg.Web.MaxBytes}
		x.e.Registry.Add(tools.WebFetch{Cfg: wc})
		if wc.SearchURL != "" || wc.FirecrawlURL != "" {
			x.e.Registry.Add(tools.WebSearch{Cfg: wc})
		}
	}
	if bin := tools.FindASTGrep(); bin != "" {
		x.e.Registry.Add(tools.ASTSearch{Bin: bin})
	}
}

// Start connects MCP servers in the background; their tools appear as they come up.
func (x *Extensions) Start(ctx context.Context) {
	names := make([]string, 0, len(x.e.Cfg.MCP.Servers))
	for n := range x.e.Cfg.MCP.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		srv := x.e.Cfg.MCP.Servers[name]
		if !srv.On() {
			continue
		}
		go func() {
			sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			c, err := mcp.Start(sctx, name, srv.Command, srv.Args, srv.Env)
			if err != nil {
				x.notice("warn", err.Error())
				return
			}
			list, err := c.ListTools(sctx)
			if err != nil {
				x.notice("warn", fmt.Sprintf("mcp %s: %v", name, err))
				c.Close()
				return
			}
			x.mu.Lock()
			x.mcps = append(x.mcps, c)
			x.mu.Unlock()
			for _, t := range list {
				x.e.Registry.Add(mcp.Tool{Client: c, Info: t})
			}
			x.notice("info", fmt.Sprintf("mcp %s: %d tools", name, len(list)))
		}()
	}
}

func (x *Extensions) notice(level, text string) {
	// ephemeral: shown in the UI, not written to the session log
	x.e.Bus.Emit("", event.EngineStatus, event.EngineStatusP{Phase: "info", Message: text, Percent: -1})
}

// AfterEdit returns LSP diagnostics for a just-written file.
func (x *Extensions) AfterEdit(ctx context.Context, path string) string {
	return x.lsp.Diagnostics(ctx, path)
}

// Stop closes MCP and LSP servers.
func (x *Extensions) Stop() {
	x.mu.Lock()
	cs := x.mcps
	x.mcps = nil
	x.mu.Unlock()
	for _, c := range cs {
		c.Close()
	}
	x.lsp.Stop()
}
