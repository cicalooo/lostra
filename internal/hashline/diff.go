package hashline

import (
	"fmt"
	"strings"
)

// Hunk is one contiguous change: old lines [OldStart, OldStart+len(Old)) are
// replaced by New. OldStart is 1-based.
type Hunk struct {
	OldStart int
	Old      []string
	New      []string
	// context lines for display
	Before, After []string
	NewStart      int
}

// Diff computes line hunks between a and b (Myers via LCS on lines; fine for source files).
func Diff(a, b []string) []Hunk {
	// trim common prefix/suffix
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	am, bm := a[pre:len(a)-suf], b[pre:len(b)-suf]
	ops := lcsOps(am, bm)
	var hunks []Hunk
	var cur *Hunk
	ai, bi := 0, 0
	flush := func() {
		if cur != nil {
			hunks = append(hunks, *cur)
			cur = nil
		}
	}
	for _, op := range ops {
		switch op {
		case '=':
			flush()
			ai++
			bi++
		case '-':
			if cur == nil {
				cur = &Hunk{OldStart: pre + ai + 1, NewStart: pre + bi + 1}
			}
			cur.Old = append(cur.Old, am[ai])
			ai++
		case '+':
			if cur == nil {
				cur = &Hunk{OldStart: pre + ai + 1, NewStart: pre + bi + 1}
			}
			cur.New = append(cur.New, bm[bi])
			bi++
		}
	}
	flush()
	for i := range hunks {
		h := &hunks[i]
		s := h.OldStart - 1
		h.Before = a[max(0, s-3):s]
		e := s + len(h.Old)
		h.After = a[e:min(len(a), e+3)]
	}
	return hunks
}

func lcsOps(a, b []string) []byte {
	n, m := len(a), len(b)
	if n == 0 || m == 0 || n*m > 25_000_000 {
		// trivial or huge: replace wholesale
		ops := make([]byte, 0, n+m)
		for range a {
			ops = append(ops, '-')
		}
		for range b {
			ops = append(ops, '+')
		}
		return ops
	}
	dp := make([][]int32, n+1)
	for i := range dp {
		dp[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var ops []byte
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, '=')
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, '-')
			i++
		default:
			ops = append(ops, '+')
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, '-')
	}
	for ; j < m; j++ {
		ops = append(ops, '+')
	}
	return ops
}

// ApplyHunks applies only the hunks whose index is in keep to a.
func ApplyHunks(a []string, hunks []Hunk, keep map[int]bool) []string {
	out := make([]string, 0, len(a))
	pos := 0
	for i, h := range hunks {
		s := h.OldStart - 1
		out = append(out, a[pos:s]...)
		if keep[i] {
			out = append(out, h.New...)
		} else {
			out = append(out, h.Old...)
		}
		pos = s + len(h.Old)
	}
	return append(out, a[pos:]...)
}

// Unified renders hunks as a unified diff for path.
func Unified(path string, hunks []Hunk) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
	for _, h := range hunks {
		b.WriteString(HunkText(h))
	}
	return b.String()
}

// HunkText renders one hunk with its header.
func HunkText(h Hunk) string {
	var b strings.Builder
	oldStart := h.OldStart - len(h.Before)
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, len(h.Before)+len(h.Old)+len(h.After),
		h.NewStart-len(h.Before), len(h.Before)+len(h.New)+len(h.After))
	for _, l := range h.Before {
		b.WriteString(" " + l + "\n")
	}
	for _, l := range h.Old {
		b.WriteString("-" + l + "\n")
	}
	for _, l := range h.New {
		b.WriteString("+" + l + "\n")
	}
	for _, l := range h.After {
		b.WriteString(" " + l + "\n")
	}
	return b.String()
}

// Stat counts added and removed lines.
func Stat(hunks []Hunk) (added, removed int) {
	for _, h := range hunks {
		added += len(h.New)
		removed += len(h.Old)
	}
	return
}
