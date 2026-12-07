package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"lostra/internal/config"
	"lostra/internal/gate"
	"lostra/internal/tools"
)

// TestMain doubles as a tiny MCP server when LOSTRA_FAKE_MCP is set.
func TestMain(m *testing.M) {
	if os.Getenv("LOSTRA_FAKE_MCP") == "1" {
		fakeServer()
		return
	}
	os.Exit(m.Run())
}

func fakeServer() {
	sc := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil || req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "fake"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "echo", "description": "echo text",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
				"annotations": map[string]any{"readOnlyHint": true}}}}
		case "tools/call":
			var p struct {
				Arguments struct{ Text string } `json:"arguments"`
			}
			json.Unmarshal(req.Params, &p)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo: " + p.Arguments.Text}}}
		default:
			out.Encode(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "error": map[string]any{"code": -32601, "message": "nope"}})
			continue
		}
		out.Encode(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	}
}

func TestStdioRoundTrip(t *testing.T) {
	exe, _ := os.Executable()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Start(ctx, "fake srv", exe, []string{"-test.run=^$"}, map[string]string{"LOSTRA_FAKE_MCP": "1"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	list, err := c.ListTools(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("%v %v", list, err)
	}
	tool := Tool{Client: c, Info: list[0]}
	if tool.Name() != "mcp__fake_srv__echo" || !tool.ReadOnly() {
		t.Fatalf("name %s ro %v", tool.Name(), tool.ReadOnly())
	}
	g, _ := gate.New(config.Permissions{Default: "ask"})
	res, err := tool.Run(ctx, &tools.Env{Gate: g, OutputLimit: 1000}, json.RawMessage(`{"text":"hi"}`))
	if err != nil || res.Output != "echo: hi" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := c.call(ctx, "bogus", nil); err == nil {
		t.Fatal("want rpc error")
	}
}
