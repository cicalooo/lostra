package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"lostra/internal/diff"
	"lostra/internal/event"
	"lostra/internal/hashline"
)

// EditTool applies hash-anchored edits after inline diff review (y/n/h).
type EditTool struct{}

func (t *EditTool) Name() string   { return "edit" }
func (t *EditTool) ReadOnly() bool { return false }
func (t *EditTool) Description() string {
	return "Apply hash-anchored line edits (replace, insert_after, delete) using line:hash anchors from read."
}
func (t *EditTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string", "description": "Workspace-relative file path"},
			"edits": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"kind":     map[string]any{"type": "string", "enum": []string{"replace", "insert_after", "delete"}},
						"start":    map[string]any{"type": "string", "description": "Anchor line:hash (e.g. 42:a3f)"},
						"end":      map[string]any{"type": "string", "description": "Optional inclusive end anchor line:hash"},
						"new_text": map[string]any{"type": "string", "description": "Replacement or inserted text"},
					},
					"required": []string{"kind", "start"},
				},
			},
		},
		"required": []string{"path", "edits"},
	}
}

func (t *EditTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	rawPath := strings.TrimSpace(argString(args, "path"))
	if rawPath == "" {
		return Result{OK: false, Summary: "edit: missing path", Output: "path argument is required"}, nil
	}

	absPath, relPath, inWS, err := ResolveWorkspacePath(ec.WorkspaceRoot, rawPath)
	if err != nil || !inWS {
		return Result{OK: false, Summary: "edit: path outside workspace", Output: "cannot edit outside workspace"}, nil
	}

	ops, err := parseEditOps(args["edits"])
	if err != nil {
		return Result{OK: false, Summary: "edit: invalid edits", Output: err.Error()}, nil
	}

	var original string
	if rawBytes, rErr := os.ReadFile(absPath); rErr == nil {
		original = string(rawBytes)
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return Result{OK: false, Summary: "edit: read failed", Output: rErr.Error()}, nil
	}

	proposed, err := hashline.ApplyEdits(relPath, original, ops)
	if err != nil {
		var mm *hashline.HashMismatchError
		if errors.As(err, &mm) {
			return Result{
				OK:      false,
				Summary: fmt.Sprintf("Hash mismatch at %s:%d", relPath, mm.Line),
				Output:  mm.Error() + "\nFresh anchored lines:\n" + mm.Context,
			}, nil
		}
		return Result{OK: false, Summary: "edit validation failed", Output: err.Error()}, nil
	}

	fd := diff.Compute(relPath, original, proposed)
	if len(fd.Hunks) == 0 {
		return Result{OK: true, Summary: "No changes to " + relPath, Output: "File content unchanged"}, nil
	}

	finalContent := proposed
	decision := "accepted"

	if ec.DiffReviewer != nil {
		rev, rErr := ec.DiffReviewer.Review(ctx, fd)
		if rErr != nil {
			return Result{OK: false, Summary: "edit review cancelled: " + relPath, Output: rErr.Error()}, rErr
		}
		decision = rev.Decision
		if rev.Decision == "rejected" {
			return Result{
				OK:      false,
				Summary: "Edit rejected by user: " + relPath,
				Output:  "User rejected proposed changes; file untouched.",
			}, nil
		}
		if rev.Decision == "partial" {
			acceptedMap := make(map[int]bool, len(rev.AcceptedHunks))
			for _, idx := range rev.AcceptedHunks {
				acceptedMap[idx] = true
			}
			applied, aErr := diff.ApplySelectedHunks(original, fd.Hunks, acceptedMap)
			if aErr != nil {
				return Result{OK: false, Summary: "edit hunk apply failed", Output: aErr.Error()}, nil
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

	if finalContent == original {
		return Result{
			OK:      false,
			Summary: "No hunks accepted for " + relPath,
			Output:  "All hunks rejected; file untouched.",
		}, nil
	}

	if err := writeAtomicPreservingMode(absPath, []byte(finalContent), 0o644); err != nil {
		return Result{OK: false, Summary: "edit write failed: " + relPath, Output: err.Error()}, nil
	}

	finalDiff := diff.Compute(relPath, original, finalContent)
	summary := fmt.Sprintf("Edited %s (%s: +%d -%d)", relPath, decision, finalDiff.Additions, finalDiff.Deletions)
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

func parseEditOps(raw any) ([]hashline.EditOp, error) {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil, errors.New("edits must be a non-empty array")
	}
	ops := make([]hashline.EditOp, 0, len(items))
	for i, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("edit[%d] must be an object", i)
		}
		kind := hashline.EditOpKind(strings.TrimSpace(argString(m, "kind")))
		startAnchor, err := parseAnchorValue(m["start"])
		if err != nil {
			return nil, fmt.Errorf("edit[%d].start: %w", i, err)
		}
		var endAnchor *hashline.Anchor
		if m["end"] != nil {
			ea, err := parseAnchorValue(m["end"])
			if err != nil {
				return nil, fmt.Errorf("edit[%d].end: %w", i, err)
			}
			endAnchor = &ea
		}
		ops = append(ops, hashline.EditOp{
			Kind:    kind,
			Start:   startAnchor,
			End:     endAnchor,
			NewText: argString(m, "new_text"),
		})
	}
	return ops, nil
}

func parseAnchorValue(v any) (hashline.Anchor, error) {
	switch val := v.(type) {
	case string:
		return hashline.ParseAnchor(val)
	case map[string]any:
		line := argInt(val, "line", 0)
		hash := argString(val, "hash")
		return hashline.ParseAnchor(fmt.Sprintf("%d:%s", line, hash))
	default:
		return hashline.Anchor{}, errors.New("anchor must be a 'line:hash' string or {line, hash} object")
	}
}
