package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"lostra/internal/diff"
)

type stubWriteDiffReviewer struct {
	res DiffReviewResult
}

func (s stubWriteDiffReviewer) Review(context.Context, diff.FileDiff) (DiffReviewResult, error) {
	return s.res, nil
}

func TestWriteToolCreateRejectAndOutsideWorkspace(t *testing.T) {
	ws := t.TempDir()
	wt := &WriteTool{}

	// 1. Accepted create
	res, err := wt.Execute(context.Background(), ExecContext{
		WorkspaceRoot: ws,
		DiffReviewer:  stubWriteDiffReviewer{res: DiffReviewResult{Decision: "accepted"}},
	}, map[string]any{
		"path":    "sub/hello.txt",
		"content": "hello cleanroom\n",
	})
	if err != nil || !res.OK {
		t.Fatalf("expected write create to succeed, got err=%v res=%+v", err, res)
	}
	got, err := os.ReadFile(filepath.Join(ws, "sub/hello.txt"))
	if err != nil || string(got) != "hello cleanroom\n" {
		t.Fatalf("unexpected written content: %q err=%v", string(got), err)
	}

	// 2. Rejected overwrite leaves disk untouched
	res, err = wt.Execute(context.Background(), ExecContext{
		WorkspaceRoot: ws,
		DiffReviewer:  stubWriteDiffReviewer{res: DiffReviewResult{Decision: "rejected"}},
	}, map[string]any{
		"path":    "sub/hello.txt",
		"content": "should not persist\n",
	})
	if err != nil || res.OK {
		t.Fatalf("expected rejected write to report OK=false, got err=%v res=%+v", err, res)
	}
	got2, _ := os.ReadFile(filepath.Join(ws, "sub/hello.txt"))
	if string(got2) != "hello cleanroom\n" {
		t.Fatalf("disk modified despite rejected diff")
	}

	// 3. Outside workspace blocked
	res, err = wt.Execute(context.Background(), ExecContext{WorkspaceRoot: ws}, map[string]any{
		"path":    "../escape.txt",
		"content": "nope",
	})
	if err != nil || res.OK {
		t.Fatalf("expected outside-workspace write to fail, got err=%v res=%+v", err, res)
	}
}
