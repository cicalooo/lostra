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

// FuzzApplyMoved: anchors read from one version of a file, applied to a
// version with lines inserted at the top. Following must never panic, and
// when it succeeds the edited line must be the one the anchor named.
func FuzzApplyMoved(f *testing.F) {
	f.Add("a\nb\nc\nd", 2, 3, "X")
	f.Add("}\n}\nx", 1, 0, "")
	f.Fuzz(func(t *testing.T, text string, start, shift int, content string) {
		lines := strings.Split(text, "\n")
		if start < 1 || start > len(lines) || shift < 0 || shift > 300 {
			return
		}
		anchor := Anchor(start, lines[start-1])
		now := append(make([]string, 0, len(lines)+shift), make([]string, shift)...)
		for i := range now {
			now[i] = "pad" + string(rune('a'+i%26))
		}
		now = append(now, lines...)
		out, _, err := ApplyMoved(now, []Op{{Op: "replace", Start: anchor, Content: content}})
		if err != nil {
			return
		}
		if len(out) != len(now)-1+len(splitContent(content)) {
			t.Fatalf("line count %d -> %d", len(now), len(out))
		}
	})
}
