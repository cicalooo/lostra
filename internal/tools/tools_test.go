package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/diff"
	"lostra/internal/event"
	"lostra/internal/hashline"
)

type stubDiffReviewer struct {
	fn func(diff.FileDiff) DiffReviewResult
}

func (s stubDiffReviewer) Review(_ context.Context, fd diff.FileDiff) (DiffReviewResult, error) {
	return s.fn(fd), nil
}

type stubPermGate struct {
	calls int
	dec   string
}

func (g *stubPermGate) Request(_ context.Context, req event.PermissionRequestPayload) (event.PermissionDecisionPayload, error) {
	g.calls++
	return event.PermissionDecisionPayload{
		RequestID: req.RequestID,
		CallID:    req.CallID,
		Decision:  g.dec,
	}, nil
}

func TestReadGlobRgAndASTSearch(t *testing.T) {
	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, "pkg"), 0o755)
	goFile := filepath.Join(ws, "pkg", "sample.go")
	src := "package pkg\n\ntype Widget struct {\n\tName string\n}\n\nfunc BuildWidget(name string) Widget {\n\treturn Widget{Name: name}\n}\n"
	_ = os.WriteFile(goFile, []byte(src), 0o644)

	ec := ExecContext{WorkspaceRoot: ws, Config: config.DefaultConfig()}

	// read emits line:hash| lines.
	readRes, err := (&ReadTool{}).Execute(context.Background(), ec, map[string]any{"path": "pkg/sample.go"})
	if err != nil || !readRes.OK {
		t.Fatalf("read failed: res=%+v err=%v", readRes, err)
	}
	wantLine7 := "7:" + hashline.HashLine("func BuildWidget(name string) Widget {") + "| func BuildWidget(name string) Widget {"
	if !strings.Contains(readRes.Output, wantLine7) {
		t.Fatalf("expected anchored line %q in read output:\n%s", wantLine7, readRes.Output)
	}

	// glob matches **/*.go.
	globRes, err := (&GlobTool{}).Execute(context.Background(), ec, map[string]any{"pattern": "**/*.go"})
	if err != nil || !globRes.OK || !strings.Contains(globRes.Output, "pkg/sample.go") {
		t.Fatalf("glob failed: %+v err=%v", globRes, err)
	}

	// rg finds BuildWidget.
	rgRes, err := (&RgTool{}).Execute(context.Background(), ec, map[string]any{"pattern": "BuildWidget"})
	if err != nil || !rgRes.OK || !strings.Contains(rgRes.Output, "BuildWidget") {
		t.Fatalf("rg failed: %+v err=%v", rgRes, err)
	}

	// ast_search finds struct Widget and func BuildWidget.
	astRes, err := (&ASTSearchTool{}).Execute(context.Background(), ec, map[string]any{"kind": "func", "query": "BuildWidget"})
	if err != nil || !astRes.OK || !strings.Contains(astRes.Output, "[func BuildWidget]") {
		t.Fatalf("ast_search failed: %+v err=%v", astRes, err)
	}
}

func TestEditToolConflictAndPartialHunkReview(t *testing.T) {
	ws := t.TempDir()
	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, "val_"+string(rune('A'+i-1)))
	}
	orig := strings.Join(lines, "\n") + "\n"
	target := filepath.Join(ws, "multi.txt")
	_ = os.WriteFile(target, []byte(orig), 0o644)

	editTool := &EditTool{}
	ec := ExecContext{WorkspaceRoot: ws, Config: config.DefaultConfig()}

	// 1. Wrong hash triggers conflict diagnostic without writing.
	conflictRes, err := editTool.Execute(context.Background(), ec, map[string]any{
		"path": "multi.txt",
		"edits": []any{
			map[string]any{"kind": "replace", "start": "2:000", "new_text": "changed"},
		},
	})
	if err != nil || conflictRes.OK || !strings.Contains(conflictRes.Output, "hashline mismatch") {
		t.Fatalf("expected conflict diagnostic, got %+v err=%v", conflictRes, err)
	}

	// 2. Valid anchors with partial hunk reviewer accepting only hunk 0.
	ec.DiffReviewer = stubDiffReviewer{
		fn: func(fd diff.FileDiff) DiffReviewResult {
			if len(fd.Hunks) != 2 {
				t.Fatalf("expected 2 hunks, got %d", len(fd.Hunks))
			}
			return DiffReviewResult{
				Decision:      "partial",
				AcceptedHunks: []int{0},
				RejectedHunks: []int{1},
			}
		},
	}

	res, err := editTool.Execute(context.Background(), ec, map[string]any{
		"path": "multi.txt",
		"edits": []any{
			map[string]any{"kind": "replace", "start": "2:" + hashline.HashLine(lines[1]), "new_text": "val_B_new"},
			map[string]any{"kind": "replace", "start": "18:" + hashline.HashLine(lines[17]), "new_text": "val_R_new"},
		},
	})
	if err != nil || !res.OK {
		t.Fatalf("partial edit failed: %+v err=%v", res, err)
	}
	disk, _ := os.ReadFile(target)
	if !strings.Contains(string(disk), "val_B_new") || strings.Contains(string(disk), "val_R_new") {
		t.Fatalf("disk content did not match partial hunk selection:\n%s", string(disk))
	}
}

func TestBashToolPermissionsAndStreamingOutput(t *testing.T) {
	ws := t.TempDir()
	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	gate := &stubPermGate{dec: "allow_always"}
	allows := NewSessionAllowList()
	bash := &BashTool{}

	ec := ExecContext{
		WorkspaceRoot:  ws,
		Bus:            b,
		SessionID:      "ses_bash",
		TurnID:         "trn_1",
		CallID:         "call_1",
		Config:         config.DefaultConfig(),
		PermissionGate: gate,
		SessionAllows:  allows,
	}

	// Denied command blocked without invoking gate.
	denyRes, err := bash.Execute(context.Background(), ec, map[string]any{"command": "rm -rf /etc"})
	if err != nil || denyRes.OK || gate.calls != 0 {
		t.Fatalf("expected deny without prompt, got %+v gateCalls=%d err=%v", denyRes, gate.calls, err)
	}

	// Ask command prompts once; allow_always caches so second run skips gate.
	res1, err := bash.Execute(context.Background(), ec, map[string]any{"command": "echo hello_lostra"})
	if err != nil || !res1.OK || !strings.Contains(res1.Output, "hello_lostra") || gate.calls != 1 {
		t.Fatalf("first bash failed: %+v calls=%d err=%v", res1, gate.calls, err)
	}
	res2, err := bash.Execute(context.Background(), ec, map[string]any{"command": "echo hello_lostra"})
	if err != nil || !res2.OK || gate.calls != 1 {
		t.Fatalf("second bash should reuse session allow: %+v calls=%d err=%v", res2, gate.calls, err)
	}

	// Confirm tool_output_delta was streamed on the bus.
	var sawDelta bool
	for {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeToolOutputDelta {
				sawDelta = true
			}
		default:
			goto done
		}
	}
done:
	if !sawDelta {
		t.Fatal("expected at least one tool_output_delta event")
	}
}

func TestReadAndRgBoundedForHugeContext(t *testing.T) {
	ws := t.TempDir()
	binPath := filepath.Join(ws, "blob.bin")
	_ = os.WriteFile(binPath, []byte{0x00, 0x01, 0x02, 'a', 'b'}, 0o644)

	ec := ExecContext{WorkspaceRoot: ws, Config: config.DefaultConfig()}
	readTool := &ReadTool{}
	binRes, err := readTool.Execute(context.Background(), ec, map[string]any{"path": "blob.bin"})
	if err != nil || binRes.OK {
		t.Fatalf("expected binary read skip, got %+v err=%v", binRes, err)
	}

	// Giant text file (>48 KiB output in one read) must truncate cleanly.
	var bigLines []string
	line := strings.Repeat("A", 200)
	for i := 0; i < 400; i++ {
		bigLines = append(bigLines, line)
	}
	bigPath := filepath.Join(ws, "huge.txt")
	_ = os.WriteFile(bigPath, []byte(strings.Join(bigLines, "\n")), 0o644)

	bigRes, err := readTool.Execute(context.Background(), ec, map[string]any{"path": "huge.txt", "limit": 500})
	if err != nil || !bigRes.OK || !bigRes.Truncated {
		t.Fatalf("expected truncated read result, got ok=%v trunc=%v err=%v", bigRes.OK, bigRes.Truncated, err)
	}
	if len(bigRes.Output) > maxReadOutputBytes+256 {
		t.Fatalf("read output exceeded cap: %d bytes", len(bigRes.Output))
	}

	// RgTool must cap single-line lengths and total output bytes cleanly.
	longLine := "MATCH_TOKEN " + strings.Repeat("Z", 1200)
	_ = os.WriteFile(filepath.Join(ws, "long.txt"), []byte(longLine+"\n"), 0o644)
	rgRes, err := (&RgTool{}).Execute(context.Background(), ec, map[string]any{"pattern": "MATCH_TOKEN"})
	if err != nil || !rgRes.OK {
		t.Fatalf("rg failed: %+v err=%v", rgRes, err)
	}
	if len(rgRes.Output) > maxRgLineBytes+16 {
		t.Fatalf("rg single line not clipped: len=%d", len(rgRes.Output))
	}
}
