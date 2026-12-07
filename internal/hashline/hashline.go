// Package hashline implements hash-anchored line addressing: `read` shows
// each line as "N:hhh| text", and `edit` names lines by "N:hhh" anchors. An
// anchor whose hash no longer matches means the model's view is stale, so the
// edit is refused instead of corrupting the file.
package hashline

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Hash returns the 3-hex-digit anchor hash of a line (trailing \r ignored).
func Hash(line string) string {
	sum := sha256.Sum256([]byte(strings.TrimRight(line, "\r")))
	return hex.EncodeToString(sum[:2])[:3]
}

// Anchor formats line n (1-based) of text.
func Anchor(n int, line string) string { return strconv.Itoa(n) + ":" + Hash(line) }

// Format renders lines[from-1:to] with anchors.
func Format(lines []string, from, to int) string {
	if from < 1 {
		from = 1
	}
	if to > len(lines) || to <= 0 {
		to = len(lines)
	}
	width := len(strconv.Itoa(to))
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "%*d:%s| %s\n", width, i, Hash(lines[i-1]), lines[i-1])
	}
	return b.String()
}

// Split splits file content into lines, reporting whether it ended with a newline.
func Split(content string) (lines []string, trailingNL bool) {
	if content == "" {
		return nil, false
	}
	trailingNL = strings.HasSuffix(content, "\n")
	content = strings.TrimSuffix(content, "\n")
	return strings.Split(content, "\n"), trailingNL
}

// Join reverses Split.
func Join(lines []string, trailingNL bool) string {
	s := strings.Join(lines, "\n")
	if trailingNL && len(lines) > 0 {
		s += "\n"
	}
	return s
}

// ParseAnchor parses "N:hhh" (hash optional: "N").
func ParseAnchor(a string) (n int, hash string, err error) {
	a = strings.TrimSpace(a)
	num, h, _ := strings.Cut(a, ":")
	h, _, _ = strings.Cut(h, "|")
	n, err = strconv.Atoi(strings.TrimSpace(num))
	if err != nil || n < 0 {
		return 0, "", fmt.Errorf("bad anchor %q (want N:hhh)", a)
	}
	return n, strings.TrimSpace(h), nil
}

// Op is one edit operation.
type Op struct {
	Op      string `json:"op"`            // replace | insert_after | insert_before | delete
	Start   string `json:"start"`         // anchor "N:hhh"; "0" with insert_after = top of file
	End     string `json:"end,omitempty"` // anchor, inclusive (replace/delete ranges)
	Content string `json:"content,omitempty"`
}

// StaleError reports anchors that no longer match, with fresh context.
type StaleError struct {
	Problems []string
	Context  string
}

func (e *StaleError) Error() string {
	return "stale anchors: " + strings.Join(e.Problems, "; ") + "\ncurrent lines:\n" + e.Context
}

type span struct {
	start, end int // 1-based inclusive; for inserts end = start-1 (empty)
	insert     []string
	idx        int
}

// Apply applies ops atomically. All anchors are checked against the original
// lines first; ops must not overlap. Returns the new lines.
func Apply(lines []string, ops []Op) ([]string, error) {
	out, _, err := apply(lines, ops, false)
	return out, err
}

// RelocateWindow is how far (in lines) ApplyMoved looks for a moved anchor.
const RelocateWindow = 150

// ApplyMoved is Apply that follows lines which moved since they were read
// (lines inserted or deleted above them by an earlier edit): an anchor whose
// hash no longer matches its line number is taken at the one line within
// RelocateWindow that has that hash, if there is exactly one. A range moves
// as a whole: its end must match at the same offset as its start, so a range
// that grew or shrank inside is still refused. moved describes each
// relocation (n→m).
func ApplyMoved(lines []string, ops []Op) (out []string, moved []string, err error) {
	return apply(lines, ops, true)
}

// relocate finds the single line near n whose hash is h, or returns -1.
func relocate(lines []string, n int, h string) int {
	found := -1
	for i := max(1, n-RelocateWindow); i <= min(len(lines), n+RelocateWindow); i++ {
		if Hash(lines[i-1]) == h {
			if found > 0 {
				return -1 // ambiguous
			}
			found = i
		}
	}
	return found
}

func apply(lines []string, ops []Op, follow bool) ([]string, []string, error) {
	var spans []span
	var problems, moved []string
	ctxLines := map[int]bool{}
	delta := 0 // offset of the op's start anchor, applied to its end anchor
	check := func(a string, isStart bool) int {
		n, h, err := ParseAnchor(a)
		if err != nil {
			problems = append(problems, err.Error())
			return -1
		}
		if follow && h != "" {
			at := n
			if !isStart {
				at = n + delta
			}
			switch {
			case at >= 1 && at <= len(lines) && Hash(lines[at-1]) == h:
				if !isStart && delta != 0 {
					moved = append(moved, fmt.Sprintf("%d→%d", n, at))
				}
				return at
			case isStart:
				if m := relocate(lines, n, h); m > 0 {
					delta = m - n
					moved = append(moved, fmt.Sprintf("%d→%d", n, m))
					return m
				}
			case delta != 0:
				problems = append(problems, fmt.Sprintf("range end %d:%s did not move with its start (lines were added or removed inside the range); re-read it", n, h))
				for i := at - 3; i <= at+3; i++ {
					if i >= 1 && i <= len(lines) {
						ctxLines[i] = true
					}
				}
				return -1
			}
		}
		if n < 1 || n > len(lines) {
			problems = append(problems, fmt.Sprintf("line %d out of range (file has %d lines)", n, len(lines)))
			return -1
		}
		if h != "" && Hash(lines[n-1]) != h {
			problems = append(problems, fmt.Sprintf("line %d hash %s ≠ %s", n, h, Hash(lines[n-1])))
			for i := n - 3; i <= n+3; i++ {
				if i >= 1 && i <= len(lines) {
					ctxLines[i] = true
				}
			}
			return -1
		}
		return n
	}
	for i, op := range ops {
		content := splitContent(op.Content)
		switch op.Op {
		case "replace", "delete":
			delta = 0
			s := check(op.Start, true)
			e := s
			if op.End != "" && s >= 0 {
				e = check(op.End, false)
			}
			if s < 0 || e < 0 {
				continue
			}
			if e < s {
				problems = append(problems, fmt.Sprintf("op %d: end before start", i+1))
				continue
			}
			if op.Op == "delete" {
				content = nil
			}
			spans = append(spans, span{start: s, end: e, insert: content, idx: i})
		case "insert_after":
			if strings.TrimSpace(op.Start) == "0" || strings.HasPrefix(strings.TrimSpace(op.Start), "0:") {
				spans = append(spans, span{start: 1, end: 0, insert: content, idx: i})
				continue
			}
			s := check(op.Start, true)
			if s < 0 {
				continue
			}
			spans = append(spans, span{start: s + 1, end: s, insert: content, idx: i})
		case "insert_before":
			s := check(op.Start, true)
			if s < 0 {
				continue
			}
			spans = append(spans, span{start: s, end: s - 1, insert: content, idx: i})
		default:
			problems = append(problems, fmt.Sprintf("op %d: unknown op %q", i+1, op.Op))
		}
	}
	if len(problems) > 0 {
		var keys []int
		for k := range ctxLines {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		var b strings.Builder
		for _, k := range keys {
			fmt.Fprintf(&b, "%d:%s| %s\n", k, Hash(lines[k-1]), lines[k-1])
		}
		return nil, nil, &StaleError{Problems: problems, Context: b.String()}
	}
	sort.SliceStable(spans, func(a, b int) bool {
		if spans[a].start != spans[b].start {
			return spans[a].start < spans[b].start
		}
		return spans[a].idx < spans[b].idx
	})
	for i := 1; i < len(spans); i++ {
		prev, cur := spans[i-1], spans[i]
		if cur.start <= prev.end {
			return nil, nil, fmt.Errorf("ops %d and %d overlap (lines %d-%d and %d-%d)", prev.idx+1, cur.idx+1,
				prev.start, prev.end, cur.start, cur.end)
		}
	}
	out := make([]string, 0, len(lines))
	pos := 1
	for _, sp := range spans {
		out = append(out, lines[pos-1:sp.start-1]...)
		out = append(out, sp.insert...)
		pos = sp.end + 1
	}
	out = append(out, lines[pos-1:]...)
	return out, moved, nil
}

func splitContent(c string) []string {
	if c == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(c, "\n"), "\n")
}
