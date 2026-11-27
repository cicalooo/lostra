package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"lostra/internal/files"
)

const maxGlobResults = 200

// GlobTool finds workspace files matching a glob pattern while respecting .gitignore.
type GlobTool struct{}

func (t *GlobTool) Name() string        { return "glob" }
func (t *GlobTool) ReadOnly() bool      { return true }
func (t *GlobTool) Description() string { return "Find workspace file paths matching a glob pattern." }
func (t *GlobTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string", "description": "Glob pattern (e.g. **/*.go or internal/*/*.go)"},
			"path":    map[string]any{"type": "string", "description": "Optional subdirectory filter"},
		},
		"required": []string{"pattern"},
	}
}

func (t *GlobTool) Execute(_ context.Context, ec ExecContext, args map[string]any) (Result, error) {
	pattern := strings.TrimSpace(argString(args, "pattern"))
	if pattern == "" {
		return Result{OK: false, Summary: "glob: missing pattern", Output: "pattern argument is required"}, nil
	}
	subDir := strings.TrimSpace(argString(args, "path"))
	if subDir != "" {
		_, rel, inWS, err := ResolveWorkspacePath(ec.WorkspaceRoot, subDir)
		if err != nil || !inWS {
			return Result{OK: false, Summary: "glob: invalid path", Output: "path escapes workspace"}, nil
		}
		subDir = filepath.ToSlash(filepath.Clean(rel))
		if subDir == "." {
			subDir = ""
		}
	}

	idx, err := files.NewIndexer(ec.WorkspaceRoot)
	if err != nil {
		return Result{OK: false, Summary: "glob failed", Output: err.Error()}, nil
	}

	var matched []string
	truncated := false
	for _, p := range idx.Paths() {
		if subDir != "" && p != subDir && !strings.HasPrefix(p, subDir+"/") {
			continue
		}
		if matchGlobPath(pattern, p) {
			matched = append(matched, p)
			if len(matched) >= maxGlobResults {
				truncated = true
				break
			}
		}
	}

	return Result{
		OK:        true,
		Summary:   fmt.Sprintf("glob %q (%d matches)", pattern, len(matched)),
		Output:    strings.Join(matched, "\n"),
		Truncated: truncated,
	}, nil
}

func matchGlobPath(pattern, path string) bool {
	pat := filepath.ToSlash(pattern)
	if !strings.Contains(pat, "/") {
		ok, err := filepath.Match(pat, filepath.Base(path))
		return err == nil && ok
	}
	if strings.Contains(pat, "**") {
		parts := strings.Split(pat, "**")
		if len(parts) == 2 {
			prefix := strings.TrimSuffix(parts[0], "/")
			suffix := strings.TrimPrefix(parts[1], "/")
			if prefix != "" && !strings.HasPrefix(path, prefix+"/") && path != prefix {
				return false
			}
			if suffix == "" {
				return true
			}
			// Match suffix against basename or any trailing path segment.
			if ok, err := filepath.Match(suffix, filepath.Base(path)); err == nil && ok {
				return true
			}
			segs := strings.Split(path, "/")
			for i := range segs {
				if ok, err := filepath.Match(suffix, strings.Join(segs[i:], "/")); err == nil && ok {
					return true
				}
			}
			return false
		}
	}
	ok, err := filepath.Match(pat, path)
	return err == nil && ok
}
