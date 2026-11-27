// Package diff computes unified diffs and supports selective per-hunk
// application for inline diff review.
package diff

import (
	"fmt"
	"strings"
)

const defaultContextLines = 3

// LineKind classifies a line inside a diff hunk.
type LineKind string

const (
	LineContext LineKind = "context"
	LineAdd     LineKind = "add"
	LineDel     LineKind = "del"
)

// DiffLine represents one line in a unified diff hunk.
type DiffLine struct {
	Kind    LineKind `json:"kind"`
	Text    string   `json:"text"`
	OldLine int      `json:"old_line,omitempty"`
	NewLine int      `json:"new_line,omitempty"`
}

// Hunk represents a contiguous change block with surrounding context lines.
type Hunk struct {
	Index     int        `json:"index"`
	OldStart  int        `json:"old_start"`
	OldLines  int        `json:"old_lines"`
	NewStart  int        `json:"new_start"`
	NewLines  int        `json:"new_lines"`
	Header    string     `json:"header"`
	Lines     []DiffLine `json:"lines"`
	Additions int        `json:"additions"`
	Deletions int        `json:"deletions"`
}

// FileDiff holds the structured hunks and rendered unified diff for a file.
type FileDiff struct {
	Path      string `json:"path"`
	Hunks     []Hunk `json:"hunks"`
	Unified   string `json:"unified"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

type rawOp struct {
	kind    LineKind
	text    string
	oldLine int
	newLine int
}

// Compute generates a unified FileDiff between original and proposed contents.
func Compute(path, original, proposed string) FileDiff {
	if original == proposed {
		return FileDiff{Path: path}
	}

	oldLines, _ := splitLines(original)
	newLines, _ := splitLines(proposed)
	ops := myersLineOps(oldLines, newLines)
	hunks := buildHunks(ops, defaultContextLines)

	var adds, dels int
	var b strings.Builder
	if len(hunks) > 0 {
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
		for i, h := range hunks {
			adds += h.Additions
			dels += h.Deletions
			b.WriteString(h.Header)
			b.WriteByte('\n')
			for _, ln := range h.Lines {
				switch ln.Kind {
				case LineAdd:
					b.WriteByte('+')
				case LineDel:
					b.WriteByte('-')
				default:
					b.WriteByte(' ')
				}
				b.WriteString(ln.Text)
				b.WriteByte('\n')
			}
			_ = i
		}
	}

	return FileDiff{
		Path:      path,
		Hunks:     hunks,
		Unified:   strings.TrimSuffix(b.String(), "\n"),
		Additions: adds,
		Deletions: dels,
	}
}

// ApplySelectedHunks applies only the hunks where accepted[h.Index] is true to
// original, leaving rejected hunks as their original lines.
func ApplySelectedHunks(original string, hunks []Hunk, accepted map[int]bool) (string, error) {
	if len(hunks) == 0 {
		return original, nil
	}

	origLines, hadTrailingNL := splitLines(original)
	// Work on a mutable copy of lines in reverse hunk order so earlier hunk
	// line numbers remain exact without cumulative offset drift.
	result := append([]string(nil), origLines...)

	for i := len(hunks) - 1; i >= 0; i-- {
		h := hunks[i]
		if !accepted[h.Index] {
			continue
		}

		// Extract replacement lines (context + additions) for this hunk.
		var replacement []string
		for _, dl := range h.Lines {
			if dl.Kind == LineContext || dl.Kind == LineAdd {
				replacement = append(replacement, dl.Text)
			}
		}

		startIdx := h.OldStart - 1
		if h.OldLines == 0 {
			// Pure insertion hunk: OldStart is the 1-based line after which insertion happens,
			// or 0 for start of file.
			startIdx = h.OldStart
			if startIdx < 0 {
				startIdx = 0
			}
		}
		if startIdx < 0 || startIdx > len(result) || startIdx+h.OldLines > len(result) {
			return "", fmt.Errorf("diff: hunk %d out of bounds (start=%d oldLines=%d total=%d)",
				h.Index, h.OldStart, h.OldLines, len(result))
		}

		tail := append([]string(nil), result[startIdx+h.OldLines:]...)
		result = append(result[:startIdx], replacement...)
		result = append(result, tail...)
	}

	return joinLines(result, hadTrailingNL), nil
}

func splitLines(s string) ([]string, bool) {
	if s == "" {
		return nil, false
	}
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	hasTrailing := strings.HasSuffix(normalized, "\n")
	if hasTrailing {
		normalized = strings.TrimSuffix(normalized, "\n")
	}
	if normalized == "" && hasTrailing {
		return []string{""}, true
	}
	return strings.Split(normalized, "\n"), hasTrailing
}

func joinLines(lines []string, trailingNL bool) string {
	if len(lines) == 0 {
		return ""
	}
	out := strings.Join(lines, "\n")
	if trailingNL {
		out += "\n"
	}
	return out
}

// myersLineOps computes an LCS-backed minimal edit script between a and b.
func myersLineOps(a, b []string) []rawOp {
	n, m := len(a), len(b)
	// Standard DP LCS table is fast and exact for typical edited source files.
	// Use O((n+1)*(m+1)) when bounded, otherwise trim common prefix/suffix first.
	prefix := 0
	for prefix < n && prefix < m && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < (n-prefix) && suffix < (m-prefix) && a[n-1-suffix] == b[m-1-suffix] {
		suffix++
	}

	var ops []rawOp
	for i := 0; i < prefix; i++ {
		ops = append(ops, rawOp{kind: LineContext, text: a[i], oldLine: i + 1, newLine: i + 1})
	}

	midA := a[prefix : n-suffix]
	midB := b[prefix : m-suffix]
	na, nb := len(midA), len(midB)

	dp := make([][]int, na+1)
	for i := range dp {
		dp[i] = make([]int, nb+1)
	}
	for i := na - 1; i >= 0; i-- {
		for j := nb - 1; j >= 0; j-- {
			if midA[i] == midB[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	i, j := 0, 0
	for i < na && j < nb {
		if midA[i] == midB[j] {
			ops = append(ops, rawOp{
				kind:    LineContext,
				text:    midA[i],
				oldLine: prefix + i + 1,
				newLine: prefix + j + 1,
			})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			ops = append(ops, rawOp{
				kind:    LineDel,
				text:    midA[i],
				oldLine: prefix + i + 1,
			})
			i++
		} else {
			ops = append(ops, rawOp{
				kind:    LineAdd,
				text:    midB[j],
				newLine: prefix + j + 1,
			})
			j++
		}
	}
	for i < na {
		ops = append(ops, rawOp{kind: LineDel, text: midA[i], oldLine: prefix + i + 1})
		i++
	}
	for j < nb {
		ops = append(ops, rawOp{kind: LineAdd, text: midB[j], newLine: prefix + j + 1})
		j++
	}

	for k := 0; k < suffix; k++ {
		oi := n - suffix + k
		ni := m - suffix + k
		ops = append(ops, rawOp{kind: LineContext, text: a[oi], oldLine: oi + 1, newLine: ni + 1})
	}
	return ops
}

func buildHunks(ops []rawOp, ctx int) []Hunk {
	type span struct{ start, end int }
	var changeSpans []span
	for i, op := range ops {
		if op.kind == LineContext {
			continue
		}
		s := max(0, i-ctx)
		e := min(len(ops), i+ctx+1)
		if len(changeSpans) > 0 && s <= changeSpans[len(changeSpans)-1].end {
			if e > changeSpans[len(changeSpans)-1].end {
				changeSpans[len(changeSpans)-1].end = e
			}
		} else {
			changeSpans = append(changeSpans, span{start: s, end: e})
		}
	}

	hunks := make([]Hunk, 0, len(changeSpans))
	for idx, sp := range changeSpans {
		var h Hunk
		h.Index = idx
		firstOld, firstNew := 0, 0
		for i := sp.start; i < sp.end; i++ {
			op := ops[i]
			dl := DiffLine{
				Kind:    op.kind,
				Text:    op.text,
				OldLine: op.oldLine,
				NewLine: op.newLine,
			}
			h.Lines = append(h.Lines, dl)
			switch op.kind {
			case LineContext:
				if firstOld == 0 {
					firstOld = op.oldLine
				}
				if firstNew == 0 {
					firstNew = op.newLine
				}
				h.OldLines++
				h.NewLines++
			case LineDel:
				if firstOld == 0 {
					firstOld = op.oldLine
				}
				h.OldLines++
				h.Deletions++
			case LineAdd:
				if firstNew == 0 {
					firstNew = op.newLine
				}
				h.NewLines++
				h.Additions++
			}
		}

		if firstOld == 0 {
			// Pure insertion: find preceding old line if any.
			if sp.start > 0 {
				firstOld = ops[sp.start-1].oldLine
			}
		}
		if firstNew == 0 {
			if sp.start > 0 {
				firstNew = ops[sp.start-1].newLine
			}
		}
		h.OldStart = firstOld
		h.NewStart = firstNew
		h.Header = fmt.Sprintf("@@ -%d,%d +%d,%d @@", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
		hunks = append(hunks, h)
	}
	return hunks
}
