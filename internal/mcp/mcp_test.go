package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/mcp"
	"lostra/internal/tools"
)

type stdioPipe struct {
	r   *io.PipeReader
	w   *io.PipeWriter
	alt io.Closer
}

func (p *stdioPipe) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *stdioPipe) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *stdioPipe) Close() error {
	_ = p.w.Close()
	_ = p.r.Close()
	if p.alt != nil {
		_ = p.alt.Close()
	}
	return nil
}

type mockPermGate struct {
	decision string
}

func (g mockPermGate) Request(_ context.Context, req event.PermissionRequestPayload) (event.PermissionDecisionPayload, error) {
	return event.PermissionDecisionPayload{
		RequestID: req.RequestID,
		CallID:    req.CallID,
		Decision:  g.decision,
	}, nil
}

func TestMCPStdioAndHTTPSSEBridge(t *testing.T) {
	// 1. Mock stdio MCP server over io.Pipe.
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		br := bufio.NewReader(c2sR)
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var req struct {
				ID     *int64         `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(line, &req) != nil || req.ID == nil {
				continue
			}
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2024-11-05"}
			case "tools/list":
				result = map[string]any{
					"tools": []map[string]any{
						{"name": "echo", "description": "Echo via stdio MCP"},
					},
				}
			case "tools/call":
				args, _ := req.Params["arguments"].(map[string]any)
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("stdio:%v", args["msg"])}},
				}
			}
			resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
			_, _ = s2cW.Write(append(resp, '\n'))
		}
	}()
	defer func() {
		_ = c2sR.Close()
		_ = s2cW.Close()
		wg.Wait()
	}()

	// 2. Mock HTTP/SSE MCP server.
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05"}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "ping", "description": "Ping via HTTP SSE MCP"},
				},
			}
		case "tools/call":
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": "pong-sse"}},
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
	}))
	defer httpSrv.Close()

	cfg := config.DefaultConfig()
	cfg.MCP.Servers = map[string]config.MCPServerConfig{
		"remote": {Transport: "http", URL: httpSrv.URL, Enabled: true},
	}

	mgr := mcp.NewManager(cfg.MCP)
	mgr.RegisterClient(mcp.NewStdioClientFromStream("local", &stdioPipe{r: s2cR, w: c2sW, alt: s2cW}))
	defer mgr.Close()

	reg := tools.NewDefaultRegistry()
	count, err := mgr.ConnectAndRegister(context.Background(), reg)
	if err != nil {
		t.Fatalf("ConnectAndRegister: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 registered MCP tools, got %d", count)
	}

	b := bus.New()
	defer b.Close()

	// Verify stdio MCP tool invocation with allow_once permission gate.
	stdioTool, ok := reg.Get("mcp:local:echo")
	if !ok {
		t.Fatal("missing mcp:local:echo")
	}
	ecAllow := tools.ExecContext{
		WorkspaceRoot:  t.TempDir(),
		Bus:            b,
		SessionID:      "ses_mcp",
		TurnID:         "trn_1",
		CallID:         "call_1",
		Config:         cfg,
		PermissionGate: mockPermGate{decision: "allow_once"},
	}
	res1, err := stdioTool.Execute(context.Background(), ecAllow, map[string]any{"msg": "hi"})
	if err != nil || !res1.OK || !strings.Contains(res1.Output, "stdio:hi") {
		t.Fatalf("stdio MCP tool failed: %+v err=%v", res1, err)
	}

	// Verify HTTP/SSE MCP tool invocation and deny gating.
	httpTool, ok := reg.Get("mcp:remote:ping")
	if !ok {
		t.Fatal("missing mcp:remote:ping")
	}
	res2, err := httpTool.Execute(context.Background(), ecAllow, map[string]any{})
	if err != nil || !res2.OK || !strings.Contains(res2.Output, "pong-sse") {
		t.Fatalf("HTTP SSE MCP tool failed: %+v err=%v", res2, err)
	}

	ecDeny := ecAllow
	ecDeny.PermissionGate = mockPermGate{decision: "deny"}
	resDenied, err := httpTool.Execute(context.Background(), ecDeny, map[string]any{})
	if err != nil || resDenied.OK {
		t.Fatalf("expected permission denial for MCP tool, got %+v err=%v", resDenied, err)
	}
}
