package lsp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/hashline"
	"lostra/internal/lsp"
	"lostra/internal/tools"
)

type pipeStream struct {
	r   *io.PipeReader
	w   *io.PipeWriter
	alt io.Closer
}

func (p *pipeStream) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeStream) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeStream) Close() error {
	_ = p.w.Close()
	_ = p.r.Close()
	if p.alt != nil {
		_ = p.alt.Close()
	}
	return nil
}

func startMockLSPServer(t *testing.T) (*lsp.Client, func()) {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		br := bufio.NewReader(c2sR)
		writeMsg := func(v any) {
			b, _ := json.Marshal(v)
			frame := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(b), b)
			_, _ = io.WriteString(s2cW, frame)
		}
		for {
			clen := -1
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				tr := strings.TrimRight(line, "\r\n")
				if tr == "" {
					break
				}
				if strings.HasPrefix(strings.ToLower(tr), "content-length:") {
					n, _ := strconv.Atoi(strings.TrimSpace(tr[len("content-length:"):]))
					clen = n
				}
			}
			if clen <= 0 {
				continue
			}
			buf := make([]byte, clen)
			if _, err := io.ReadFull(br, buf); err != nil {
				return
			}
			var msg struct {
				ID     *int64          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(bytes.TrimSpace(buf), &msg) != nil {
				continue
			}
			switch msg.Method {
			case "initialize":
				writeMsg(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": map[string]any{"capabilities": map[string]any{}}})
			case "textDocument/didOpen", "textDocument/didChange":
				var p struct {
					TextDocument struct {
						URI  string `json:"uri"`
						Text string `json:"text"`
					} `json:"textDocument"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				u, _ := url.Parse(p.TextDocument.URI)
				_ = u
				writeMsg(map[string]any{
					"jsonrpc": "2.0",
					"method":  "textDocument/publishDiagnostics",
					"params": map[string]any{
						"uri": p.TextDocument.URI,
						"diagnostics": []map[string]any{
							{
								"range": map[string]any{
									"start": map[string]any{"line": 1, "character": 4},
								},
								"severity": 1,
								"message":  "undefined: brokenSymbol",
							},
						},
					},
				})
			}
		}
	}()

	client := lsp.NewClientFromStream(&pipeStream{r: s2cR, w: c2sW, alt: s2cW}, "mock-gopls")
	if err := client.Initialize(context.Background(), t.TempDir()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	cleanup := func() {
		_ = client.Close()
		_ = c2sR.Close()
		_ = s2cW.Close()
		wg.Wait()
	}
	return client, cleanup
}

func TestPostEditLSPDiagnosticInjectionIntoToolResult(t *testing.T) {
	ws := t.TempDir()
	goPath := filepath.Join(ws, "main.go")
	_ = os.WriteFile(goPath, []byte("package main\nfunc main() {}\n"), 0o644)

	client, cleanup := startMockLSPServer(t)
	defer cleanup()

	cfg := config.DefaultConfig()
	cfg.LSP.Enabled = true
	cfg.LSP.DiagnosticWaitMs = 500
	mgr := lsp.NewManager(cfg.LSP, ws)
	mgr.RegisterClient(".go", "mock-gopls", client)

	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	ec := tools.ExecContext{
		WorkspaceRoot: ws,
		Bus:           b,
		SessionID:     "ses_lsp",
		TurnID:        "trn_1",
		CallID:        "call_edit_1",
		Config:        cfg,
		LSP:           mgr,
	}

	res, err := (&tools.EditTool{}).Execute(context.Background(), ec, map[string]any{
		"path": "main.go",
		"edits": []any{
			map[string]any{
				"kind":     "replace",
				"start":    "2:" + hashline.HashLine("func main() {}"),
				"new_text": "func main() { brokenSymbol() }",
			},
		},
	})
	if err != nil || !res.OK {
		t.Fatalf("EditTool failed: %+v err=%v", res, err)
	}
	if !strings.Contains(res.Output, "undefined: brokenSymbol") || !strings.Contains(res.Summary, "LSP: 1 err") {
		t.Fatalf("expected LSP diagnostics injected into tool_result, got summary=%q output:\n%s", res.Summary, res.Output)
	}

	var sawLSPEvent bool
	deadline := time.After(time.Second)
	for !sawLSPEvent {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeLSPDiagnostics {
				p, _ := event.DecodePayload[event.LSPDiagnosticsPayload](env)
				if p.Errors == 1 && p.Server == "mock-gopls" {
					sawLSPEvent = true
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for lsp_diagnostics event")
		}
	}
}
