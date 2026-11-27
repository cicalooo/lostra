package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"lostra/internal/hashline"
)

const (
	defaultReadLimit   = 200
	maxReadLimit       = 1000
	maxReadFileBytes   = 8 * 1024 * 1024
	maxReadOutputBytes = 48 * 1024
)

// ReadTool reads a workspace file and emits lines prefixed with 1-indexed line
// numbers and 3-hex content hashes (e.g. `42:a3f| code`).
type ReadTool struct{}

func (t *ReadTool) Name() string        { return "read" }
func (t *ReadTool) ReadOnly() bool      { return true }
func (t *ReadTool) Description() string { return "Read a file with line_no:hash| content anchors for surgical edits." }
func (t *ReadTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":   map[string]any{"type": "string", "description": "Workspace-relative file path"},
			"offset": map[string]any{"type": "integer", "description": "1-indexed start line (default 1)"},
			"limit":  map[string]any{"type": "integer", "description": "Max lines to read (default 200)"},
		},
		"required": []string{"path"},
	}
}

func (t *ReadTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	rawPath := strings.TrimSpace(argString(args, "path"))
	if rawPath == "" {
		return Result{OK: false, Summary: "read: missing path", Output: "path argument is required"}, nil
	}

	absPath, relPath, inWS, err := ResolveWorkspacePath(ec.WorkspaceRoot, rawPath)
	if err != nil {
		return Result{OK: false, Summary: "read: invalid path", Output: err.Error()}, nil
	}
	if ok, reason, pErr := checkPermission(ctx, ec, t.Name(), relPath, inWS); pErr != nil {
		return Result{OK: false, Summary: "read cancelled", Output: reason}, pErr
	} else if !ok {
		return Result{OK: false, Summary: "read denied: " + relPath, Output: reason}, nil
	}

	if ImageMIMEForExt(filepath.Ext(absPath)) != "" {
		return (&ViewImageTool{}).Execute(ctx, ec, map[string]any{"path": absPath})
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return Result{OK: false, Summary: "read failed: " + relPath, Output: err.Error()}, nil
	}
	if info.IsDir() {
		return Result{OK: false, Summary: "read failed: " + relPath, Output: relPath + " is a directory"}, nil
	}
	if info.Size() > maxReadFileBytes {
		return Result{
			OK:      false,
			Summary: "read too large: " + relPath,
			Output:  fmt.Sprintf("file %s is %d bytes (limit %d bytes); use rg/ast_search or inspect a targeted snippet", relPath, info.Size(), maxReadFileBytes),
		}, nil
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return Result{OK: false, Summary: "read failed: " + relPath, Output: err.Error()}, nil
	}
	sample := data
	if len(sample) > 4096 {
		sample = sample[:4096]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return Result{OK: false, Summary: "read binary skipped: " + relPath, Output: "binary file cannot be read as text"}, nil
	}

	norm := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(norm, "\n"), "\n")
	if norm == "" {
		lines = nil
	}

	offset := argInt(args, "offset", 1)
	if offset < 1 {
		offset = 1
	}
	limit := argInt(args, "limit", defaultReadLimit)
	if limit <= 0 {
		limit = defaultReadLimit
	}
	if limit > maxReadLimit {
		limit = maxReadLimit
	}

	if len(lines) == 0 || offset > len(lines) {
		return Result{
			OK:      true,
			Summary: fmt.Sprintf("Read %s (0 lines from offset %d; total %d)", relPath, offset, len(lines)),
			Output:  "",
		}, nil
	}

	end := min(len(lines), offset-1+limit)
	slice := lines[offset-1 : end]
	anchored := hashline.FormatRange(slice, offset)
	truncated := end < len(lines)
	if len(anchored) > maxReadOutputBytes {
		cut := strings.LastIndexByte(anchored[:maxReadOutputBytes], '\n')
		if cut <= 0 {
			cut = maxReadOutputBytes
		}
		anchored = anchored[:cut] + "\n...[truncated at 48 KiB; use smaller offset/limit]"
		truncated = true
	}

	return Result{
		OK:        true,
		Summary:   fmt.Sprintf("Read %s (%d lines, %d-%d of %d)", relPath, len(slice), offset, end, len(lines)),
		Output:    anchored,
		Truncated: truncated,
	}, nil
}
