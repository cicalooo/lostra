package hashline

import (
	"strings"
	"testing"
)

func FuzzApply(f *testing.F) {
	f.Add("a\nb\nc", "replace", 2, 2, "B")
	f.Add("x", "insert_after", 0, 0, "top")
	f.Add("1\n2\n3\n4", "delete", 2, 3, "")
	f.Fuzz(func(t *testing.T, text, op string, start, end int, content string) {
		lines := strings.Split(text, "\n")
		anchor := func(n int) string {
			if n >= 1 && n <= len(lines) {
				return Anchor(n, lines[n-1])
			}
			return "0"
		}
		o := Op{Op: op, Start: anchor(start), Content: content}
		if end > 0 {
			o.End = anchor(end)
		}
		out, err := Apply(lines, []Op{o})
		if err != nil {
			return
		}
		if op == "replace" && start >= 1 && start <= len(lines) && end == start {
			if len(out) != len(lines)-1+len(splitContent(content)) {
				t.Fatalf("replace changed line count unexpectedly: %d -> %d", len(lines), len(out))
			}
		}
	})
}
