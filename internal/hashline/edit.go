package hashline

import (
	"fmt"
	"sort"
	"strings"
)

// ApplyEdits validates all hash-anchored EditOps against original and applies
// them atomically in descending line order. If any anchor hash mismatches or a
// span is out of bounds, it returns an error without partial modifications.
func ApplyEdits(path, original string, ops []EditOp) (string, error) {
	if len(ops) == 0 {
		return original, nil
	}

	normalized := strings.ReplaceAll(original, "\r\n", "\n")
	hasTrailingNL := strings.HasSuffix(normalized, "\n")
	var lines []string
	if normalized != "" {
		trimmed := strings.TrimSuffix(normalized, "\n")
		if trimmed != "" || !hasTrailingNL {
			lines = strings.Split(trimmed, "\n")
		} else {
			lines = []string{""}
		}
	}

	type resolvedOp struct {
		op       EditOp
		startIdx int // 1-based start line (0 allowed for insert_after into empty file)
		endIdx   int // 1-based inclusive end line
	}

	resolved := make([]resolvedOp, 0, len(ops))
	for _, op := range ops {
		switch op.Kind {
		case EditReplace, EditDelete, EditInsertAfter:
		default:
			return "", fmt.Errorf("hashline: unsupported edit kind %q", op.Kind)
		}

		if op.Kind == EditInsertAfter && op.Start.Line == 0 && len(lines) == 0 {
			resolved = append(resolved, resolvedOp{op: op, startIdx: 0, endIdx: 0})
			continue
		}

		if op.Start.Line < 1 || op.Start.Line > len(lines) {
			return "", fmt.Errorf("hashline: line %d out of range [1..%d] in %s", op.Start.Line, len(lines), path)
		}
		if err := validateAnchor(path, lines, op.Start); err != nil {
			return "", err
		}

		endLine := op.Start.Line
		if op.End != nil {
			if op.End.Line < op.Start.Line || op.End.Line > len(lines) {
				return "", fmt.Errorf("hashline: end line %d out of range [%d..%d] in %s", op.End.Line, op.Start.Line, len(lines), path)
			}
			if err := validateAnchor(path, lines, *op.End); err != nil {
				return "", err
			}
			endLine = op.End.Line
		}
		resolved = append(resolved, resolvedOp{op: op, startIdx: op.Start.Line, endIdx: endLine})
	}

	// Check for overlapping edit spans before applying.
	sortedAsc := append([]resolvedOp(nil), resolved...)
	sort.Slice(sortedAsc, func(i, j int) bool {
		if sortedAsc[i].startIdx != sortedAsc[j].startIdx {
			return sortedAsc[i].startIdx < sortedAsc[j].startIdx
		}
		return sortedAsc[i].endIdx < sortedAsc[j].endIdx
	})
	for i := 1; i < len(sortedAsc); i++ {
		prev := sortedAsc[i-1]
		curr := sortedAsc[i]
		if curr.startIdx <= prev.endIdx {
			return "", fmt.Errorf("hashline: overlapping edit spans [%d..%d] and [%d..%d] in %s",
				prev.startIdx, prev.endIdx, curr.startIdx, curr.endIdx, path)
		}
	}

	// Apply in descending line order so earlier edits never shift target indices.
	sort.Slice(resolved, func(i, j int) bool {
		if resolved[i].startIdx != resolved[j].startIdx {
			return resolved[i].startIdx > resolved[j].startIdx
		}
		return resolved[i].endIdx > resolved[j].endIdx
	})

	result := append([]string(nil), lines...)
	for _, r := range resolved {
		newLines := splitReplacementLines(r.op.NewText)
		switch r.op.Kind {
		case EditReplace:
			s := r.startIdx - 1
			e := r.endIdx
			tail := append([]string(nil), result[e:]...)
			result = append(result[:s], newLines...)
			result = append(result, tail...)
		case EditDelete:
			s := r.startIdx - 1
			e := r.endIdx
			result = append(result[:s], result[e:]...)
		case EditInsertAfter:
			idx := r.startIdx
			tail := append([]string(nil), result[idx:]...)
			result = append(result[:idx], newLines...)
			result = append(result, tail...)
		}
	}

	if len(result) == 0 {
		return "", nil
	}
	out := strings.Join(result, "\n")
	if hasTrailingNL || len(lines) == 0 {
		out += "\n"
	}
	return out, nil
}

func validateAnchor(path string, lines []string, a Anchor) error {
	actual := HashLine(lines[a.Line-1])
	expected := strings.ToLower(strings.TrimSpace(a.Hash))
	if actual != expected {
		ctxStart := max(1, a.Line-3)
		ctxEnd := min(len(lines), a.Line+3)
		ctx := FormatRange(lines[ctxStart-1:ctxEnd], ctxStart)
		return &HashMismatchError{
			Path:         path,
			Line:         a.Line,
			ExpectedHash: expected,
			ActualHash:   actual,
			Context:      ctx,
		}
	}
	return nil
}

func splitReplacementLines(text string) []string {
	if text == "" {
		return nil
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}
