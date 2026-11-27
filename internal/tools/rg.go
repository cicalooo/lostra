package tools

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"lostra/internal/files"
)

const (
	defaultMaxRgResults = 100
	maxRgOutputBytes    = 32 * 1024
	maxRgLineBytes      = 600
	rgCommandTimeout    = 30 * time.Second
)

// RgTool searches workspace files using ripgrep (`rg`) when available, with a
// pure-Go regexp fallback.
type RgTool struct{}

func (t *RgTool) Name() string        { return "rg" }
func (t *RgTool) ReadOnly() bool      { return true }
func (t *RgTool) Description() string { return "Search file contents with ripgrep regex matching." }
func (t *RgTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern":     map[string]any{"type": "string", "description": "Regex pattern to search"},
			"path":        map[string]any{"type": "string", "description": "Optional relative file or directory"},
			"glob":        map[string]any{"type": "string", "description": "Optional filename glob filter"},
			"max_results": map[string]any{"type": "integer", "description": "Maximum matching lines (default 100)"},
		},
		"required": []string{"pattern"},
	}
}

func (t *RgTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	pattern := argString(args, "pattern")
	if strings.TrimSpace(pattern) == "" {
		return Result{OK: false, Summary: "rg: missing pattern", Output: "pattern argument is required"}, nil
	}
	subPath := strings.TrimSpace(argString(args, "path"))
	globFilter := strings.TrimSpace(argString(args, "glob"))
	maxRes := argInt(args, "max_results", defaultMaxRgResults)
	if maxRes <= 0 {
		maxRes = defaultMaxRgResults
	}

	targetRel := "."
	if subPath != "" {
		_, rel, inWS, err := ResolveWorkspacePath(ec.WorkspaceRoot, subPath)
		if err != nil || !inWS {
			return Result{OK: false, Summary: "rg: invalid path", Output: "path escapes workspace"}, nil
		}
		targetRel = rel
	}

	if rgBin, err := exec.LookPath("rg"); err == nil {
		return runRipgrepBinary(ctx, rgBin, ec.WorkspaceRoot, pattern, targetRel, globFilter, maxRes)
	}
	return runGoRegexpFallback(ctx, ec.WorkspaceRoot, pattern, targetRel, globFilter, maxRes)
}

func clipRgLine(s string) string {
	s = strings.TrimRight(s, "\r\n")
	if len(s) <= maxRgLineBytes {
		return s
	}
	return s[:maxRgLineBytes] + "..."
}

func runRipgrepBinary(ctx context.Context, rgBin, root, pattern, targetRel, globFilter string, maxRes int) (Result, error) {
	cmdArgs := []string{
		"--line-number",
		"--column",
		"--no-heading",
		"--color=never",
		"--max-columns", "400",
		"--max-columns-preview",
		"--max-filesize", "2M",
	}
	if globFilter != "" {
		cmdArgs = append(cmdArgs, "--glob", globFilter)
	}
	cmdArgs = append(cmdArgs, "--", pattern, targetRel)

	cmdCtx, cancel := context.WithTimeout(ctx, rgCommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, rgBin, cmdArgs...)
	cmd.Dir = root
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return Result{OK: false, Summary: "rg pipe failed", Output: err.Error()}, nil
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return Result{OK: false, Summary: fmt.Sprintf("rg start failed: %q", pattern), Output: err.Error()}, nil
	}

	br := bufio.NewReaderSize(stdoutPipe, 32*1024)
	var lines []string
	totalBytes := 0
	truncated := false
	for {
		line, rErr := br.ReadString('\n')
		if len(line) > 0 {
			clipped := clipRgLine(line)
			if clipped != "" {
				if len(lines) >= maxRes || (len(lines) > 0 && totalBytes+len(clipped)+1 > maxRgOutputBytes) {
					truncated = true
					cancel()
					break
				}
				lines = append(lines, clipped)
				totalBytes += len(clipped) + 1
			}
		}
		if rErr != nil {
			break
		}
	}

	waitErr := cmd.Wait()
	if truncated {
		return Result{
			OK:        true,
			Summary:   fmt.Sprintf("rg %q (%d matches, truncated)", pattern, len(lines)),
			Output:    strings.Join(lines, "\n"),
			Truncated: true,
		}, nil
	}
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return Result{
				OK:      true,
				Summary: fmt.Sprintf("rg %q (0 matches)", pattern),
				Output:  "",
			}, nil
		}
		if ctx.Err() != nil {
			return Result{OK: false, Summary: "rg cancelled", Output: ctx.Err().Error()}, ctx.Err()
		}
		if cmdCtx.Err() != nil {
			return Result{
				OK:        true,
				Summary:   fmt.Sprintf("rg %q (%d matches, timed out)", pattern, len(lines)),
				Output:    strings.Join(lines, "\n"),
				Truncated: true,
			}, nil
		}
		return Result{
			OK:      false,
			Summary: fmt.Sprintf("rg failed: %q", pattern),
			Output:  strings.TrimSpace(stderr.String() + "\n" + waitErr.Error()),
		}, nil
	}

	return Result{
		OK:        true,
		Summary:   fmt.Sprintf("rg %q (%d matches)", pattern, len(lines)),
		Output:    strings.Join(lines, "\n"),
		Truncated: truncated,
	}, nil
}

func runGoRegexpFallback(ctx context.Context, root, pattern, targetRel, globFilter string, maxRes int) (Result, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return Result{OK: false, Summary: "rg: invalid regex", Output: err.Error()}, nil
	}
	idx, err := files.NewIndexer(root)
	if err != nil {
		return Result{OK: false, Summary: "rg failed", Output: err.Error()}, nil
	}

	var out []string
	totalBytes := 0
	truncated := false
	for _, rel := range idx.Paths() {
		if ctx != nil && ctx.Err() != nil {
			return Result{OK: false, Summary: "rg cancelled", Output: ctx.Err().Error()}, ctx.Err()
		}
		if targetRel != "." && rel != targetRel && !strings.HasPrefix(rel, targetRel+"/") {
			continue
		}
		if globFilter != "" && !matchGlobPath(globFilter, rel) {
			continue
		}
		f, err := os.Open(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 4096), 256*1024)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			txt := sc.Text()
			if loc := re.FindStringIndex(txt); loc != nil {
				entry := clipRgLine(fmt.Sprintf("%s:%d:%d:%s", rel, lineNo, loc[0]+1, txt))
				if len(out) >= maxRes || (len(out) > 0 && totalBytes+len(entry)+1 > maxRgOutputBytes) {
					truncated = true
					break
				}
				out = append(out, entry)
				totalBytes += len(entry) + 1
			}
		}
		_ = f.Close()
		if truncated {
			break
		}
	}
	return Result{
		OK:        true,
		Summary:   fmt.Sprintf("rg %q (%d matches)", pattern, len(out)),
		Output:    strings.Join(out, "\n"),
		Truncated: truncated,
	}, nil
}
