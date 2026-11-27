package hashline

import (
	"errors"
	"strings"
	"testing"
)

func TestHashLineAndFormat(t *testing.T) {
	h1 := HashLine("func main() {")
	h2 := HashLine("func main() {\r\n")
	h3 := HashLine("func main() {\n")

	if len(h1) != 3 {
		t.Fatalf("hash length = %d, want 3 (%q)", len(h1), h1)
	}
	if h1 != h2 || h1 != h3 {
		t.Fatalf("line ending normalization mismatch: %q vs %q vs %q", h1, h2, h3)
	}

	formatted := FormatLine(42, "func main() {\n")
	if !strings.HasPrefix(formatted, "42:"+h1+"| func main() {") {
		t.Fatalf("unexpected FormatLine output: %q", formatted)
	}

	block := FormatRange([]string{"package main", "func main() {}"}, 1)
	lines := strings.Split(block, "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "1:") || !strings.HasPrefix(lines[1], "2:") {
		t.Fatalf("unexpected FormatRange output: %q", block)
	}
}

func TestParseAnchor(t *testing.T) {
	a, err := ParseAnchor("42:A3F")
	if err != nil {
		t.Fatalf("ParseAnchor valid: %v", err)
	}
	if a.Line != 42 || a.Hash != "a3f" {
		t.Fatalf("unexpected Anchor: %+v", a)
	}

	invalid := []string{"", "0:abc", "-1:abc", "42:ab", "42:abcd", "42:xyz", "abc:123"}
	for _, s := range invalid {
		if _, err := ParseAnchor(s); err == nil {
			t.Errorf("ParseAnchor(%q) expected error", s)
		}
	}
}

func TestApplyEditsAndConflictDetection(t *testing.T) {
	original := "line1\nline2\nline3\nline4\nline5\n"
	lines := strings.Split(strings.TrimSuffix(original, "\n"), "\n")

	// Multi-op edit: replace line 2, insert after line 4, delete line 5.
	end5 := Anchor{Line: 5, Hash: HashLine(lines[4])}
	got, err := ApplyEdits("test.txt", original, []EditOp{
		{Kind: EditReplace, Start: Anchor{Line: 2, Hash: HashLine(lines[1])}, NewText: "line2_updated"},
		{Kind: EditInsertAfter, Start: Anchor{Line: 4, Hash: HashLine(lines[3])}, NewText: "line4_extra"},
		{Kind: EditDelete, Start: end5, End: &end5},
	})
	if err != nil {
		t.Fatalf("ApplyEdits valid: %v", err)
	}
	want := "line1\nline2_updated\nline3\nline4\nline4_extra\n"
	if got != want {
		t.Fatalf("ApplyEdits got:\n%q\nwant:\n%q", got, want)
	}

	// Conflict detection: wrong hash must return *HashMismatchError with fresh context.
	_, err = ApplyEdits("test.txt", original, []EditOp{
		{Kind: EditReplace, Start: Anchor{Line: 3, Hash: "000"}, NewText: "bad"},
	})
	var mm *HashMismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("expected *HashMismatchError, got %v", err)
	}
	if mm.Line != 3 || mm.ExpectedHash != "000" || mm.ActualHash != HashLine("line3") {
		t.Fatalf("unexpected HashMismatchError fields: %+v", mm)
	}
	if !strings.Contains(mm.Context, "3:"+HashLine("line3")+"| line3") {
		t.Fatalf("expected anchored ±3 context in mismatch, got:\n%s", mm.Context)
	}

	// Overlapping edits must fail before applying.
	end3 := Anchor{Line: 3, Hash: HashLine(lines[2])}
	_, err = ApplyEdits("test.txt", original, []EditOp{
		{Kind: EditReplace, Start: Anchor{Line: 1, Hash: HashLine(lines[0])}, End: &end3, NewText: "a"},
		{Kind: EditDelete, Start: Anchor{Line: 2, Hash: HashLine(lines[1])}},
	})
	if err == nil || !strings.Contains(err.Error(), "overlapping") {
		t.Fatalf("expected overlapping error, got %v", err)
	}
}
