package hashline

import (
	"errors"
	"strings"
	"testing"
)

func TestApplyOps(t *testing.T) {
	lines := []string{"a", "b", "c", "d", "e"}
	got, err := Apply(lines, []Op{
		{Op: "replace", Start: Anchor(2, "b"), End: Anchor(3, "c"), Content: "B\nC\nC2"},
		{Op: "insert_after", Start: "0", Content: "top"},
		{Op: "delete", Start: Anchor(5, "e")},
		{Op: "insert_before", Start: Anchor(4, "d"), Content: "pre-d"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "top a B C C2 pre-d d"
	if strings.Join(got, " ") != want {
		t.Fatalf("got %q want %q", strings.Join(got, " "), want)
	}
}

func TestStaleAnchorRefused(t *testing.T) {
	lines := []string{"x", "y", "z"}
	_, err := Apply(lines, []Op{{Op: "replace", Start: "2:000", Content: "Y"}})
	var se *StaleError
	if !errors.As(err, &se) || !strings.Contains(se.Context, Anchor(2, "y")) {
		t.Fatalf("want stale error with context, got %v", err)
	}
}

func TestOverlapRefused(t *testing.T) {
	lines := []string{"a", "b", "c"}
	_, err := Apply(lines, []Op{
		{Op: "replace", Start: Anchor(1, "a"), End: Anchor(2, "b"), Content: "x"},
		{Op: "delete", Start: Anchor(2, "b")},
	})
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("want overlap, got %v", err)
	}
}

func TestDiffAndPartialApply(t *testing.T) {
	a := strings.Split("1 2 3 4 5 6 7 8 9 10 11 12", " ")
	b := strings.Split("1 TWO 3 4 5 6 7 8 9 10 ELEVEN 12 13", " ")
	h := Diff(a, b)
	if len(h) != 3 {
		t.Fatalf("hunks %d: %+v", len(h), h)
	}
	if got := strings.Join(ApplyHunks(a, h, map[int]bool{0: true, 1: true, 2: true}), " "); got != strings.Join(b, " ") {
		t.Fatalf("full apply %q", got)
	}
	if got := strings.Join(ApplyHunks(a, h, map[int]bool{1: true}), " "); got != "1 2 3 4 5 6 7 8 9 10 ELEVEN 12" {
		t.Fatalf("partial apply %q", got)
	}
	u := Unified("f.txt", h)
	if !strings.Contains(u, "-2\n+TWO\n") || !strings.Contains(u, "+13\n") {
		t.Fatalf("unified:\n%s", u)
	}
}

func TestSplitJoin(t *testing.T) {
	for _, s := range []string{"", "a", "a\n", "a\nb\n", "a\n\nb"} {
		l, nl := Split(s)
		if Join(l, nl) != s {
			t.Errorf("roundtrip %q", s)
		}
	}
}
