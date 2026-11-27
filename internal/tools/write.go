package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"lostra/internal/diff"
	"lostra/internal/event"
)

// WriteTool creates or replaces a workspace file cleanly through inline diff
// review and post-write LSP diagnostic feedback.
type WriteTool struct{}

func (t *WriteTool) Name() string   { return "write" }
func (t *WriteTool) ReadOnly() bool { return false }
func (t *WriteTool) Description() string {
	return "Create a new file or replace an entire workspace file with inline diff review and LSP diagnostics."
}
func (t *WriteTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string", "description": "Workspace-relative file path"},
			"content": map[string]any{"type": "string", "description": "Complete file contents to write"},
		},
		"required": []string{"path", "content"},
	}
}

func (t *WriteTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	rawPath := strings.TrimSpace(argString(args, "path"))
	if rawPath == "" {
		return Result{OK: false, Summary: "write: missing path", Output: "path argument is required"}, nil
	}
	if _, hasContent := args["content"]; !hasContent {
		return Result{OK: false, Summary: "write: missing content", Output: "content argument is required"}, nil
	}
	proposed := argString(args, "content")

	absPath, relPath, inWS, err := ResolveWorkspacePath(ec.WorkspaceRoot, rawPath)
	if err != nil || !inWS {
		return Result{OK: false, Summary: "write: path outside workspace", Output: "cannot write outside workspace"}, nil
	}

	var original string
	if rawBytes, rErr := os.ReadFile(absPath); rErr == nil {
		original = string(rawBytes)
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return Result{OK: false, Summary: "write: read failed", Output: rErr.Error()}, nil
	}

	if original == proposed {
		return Result{OK: true, Summary: "No changes to " + relPath, Output: "File content unchanged"}, nil
	}

	fd := diff.Compute(relPath, original, proposed)
	finalContent := proposed
	decision := "accepted"

	if ec.DiffReviewer != nil {
		rev, rErr := ec.DiffReviewer.Review(ctx, fd)
		if rErr != nil {
			return Result{OK: false, Summary: "write review cancelled: " + relPath, Output: rErr.Error()}, rErr
		}
		decision = rev.Decision
		if rev.Decision == "rejected" {
			return Result{
				OK:      false,
				Summary: "Write rejected by user: " + relPath,
				Output:  "User rejected proposed file write; disk untouched.",
			}, nil
		}
		if rev.Decision == "partial" {
			acceptedMap := make(map[int]bool, len(rev.AcceptedHunks))
			for _, idx := range rev.AcceptedHunks {
				acceptedMap[idx] = true
			}
			applied, aErr := diff.ApplySelectedHunks(original, fd.Hunks, acceptedMap)
			if aErr != nil {
				return Result{OK: false, Summary: "write hunk apply failed", Output: aErr.Error()}, nil
			}
			finalContent = applied
		}
	} else if ec.Bus != nil {
		diffID := event.NewID("dif")
		diffEnv, _ := event.NewEnvelope(ec.SessionID, ec.TurnID, event.TypeFileDiff, event.FileDiffPayload{
			DiffID:    diffID,
			Path:      relPath,
			Unified:   fd.Unified,
			Hunks:     len(fd.Hunks),
			Additions: fd.Additions,
			Deletions: fd.Deletions,
			Status:    "accepted",
		})
		_, _ = ec.Bus.Publish(ctx, diffEnv)
	}

	if err := writeAtomicPreservingMode(absPath, []byte(finalContent), 0o644); err != nil {
		return Result{OK: false, Summary: "write failed: " + relPath, Output: err.Error()}, nil
	}

	finalDiff := diff.Compute(relPath, original, finalContent)
	summary := fmt.Sprintf("Wrote %s (%s: +%d -%d)", relPath, decision, finalDiff.Additions, finalDiff.Deletions)
	output := finalDiff.Unified

	if ec.LSP != nil {
		serverName, diags, dErr := ec.LSP.DiagnoseAfterEdit(ctx, absPath, relPath, finalContent)
		if dErr == nil && len(diags) > 0 {
			errCnt, warnCnt := 0, 0
			var diagLines []string
			for _, d := range diags {
				if d.Severity == "error" {
					errCnt++
				} else if d.Severity == "warning" {
					warnCnt++
				}
				diagLines = append(diagLines, fmt.Sprintf("  %s:%d:%d [%s] %s", relPath, d.Line, d.Col, d.Severity, d.Message))
			}
			if ec.Bus != nil {
				diagEnv, bErr := event.NewEnvelope(ec.SessionID, ec.TurnID, event.TypeLSPDiagnostics, event.LSPDiagnosticsPayload{
					Path:        relPath,
					Server:      serverName,
					Errors:      errCnt,
					Warnings:    warnCnt,
					Diagnostics: diags,
				})
				if bErr == nil {
					_, _ = ec.Bus.Publish(ctx, diagEnv)
				}
			}
			summary += fmt.Sprintf(" [LSP: %d err, %d warn]", errCnt, warnCnt)
			output += fmt.Sprintf("\n\nLSP Diagnostics (%s):\n%s", serverName, strings.Join(diagLines, "\n"))
		}
	}

	return Result{
		OK:           true,
		Summary:      summary,
		Output:       output,
		MutatedFiles: []string{relPath},
	}, nil
}
