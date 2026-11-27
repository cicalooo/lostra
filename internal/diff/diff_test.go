package diff

import (
	"strings"
	"testing"
)

func TestComputeAndPartialHunkApplication(t *testing.T) {
	var origLines []string
	for i := 1; i <= 20; i++ {
		origLines = append(origLines, "line_"+string(rune('A'+i-1)))
	}
	original := strings.Join(origLines, "\n") + "\n"

	propLines := append([]string(nil), origLines...)
	// Modify two separated regions (>6 lines apart) so Compute produces 2 distinct hunks.
	propLines[1] = "line_B_edited"
	propLines[17] = "line_R_edited"
	proposed := strings.Join(propLines, "\n") + "\n"

	fd := Compute("sample.txt", original, proposed)
	if len(fd.Hunks) != 2 {
		t.Fatalf("expected 2 hunks, got %d:\n%s", len(fd.Hunks), fd.Unified)
	}
	if fd.Additions != 2 || fd.Deletions != 2 {
		t.Fatalf("unexpected counts: +%d -%d", fd.Additions, fd.Deletions)
	}

	// Accept only hunk 0, reject hunk 1.
	onlyZero, err := ApplySelectedHunks(original, fd.Hunks, map[int]bool{0: true, 1: false})
	if err != nil {
		t.Fatalf("ApplySelectedHunks(0): %v", err)
	}
	if !strings.Contains(onlyZero, "line_B_edited") || strings.Contains(onlyZero, "line_R_edited") || !strings.Contains(onlyZero, "line_R\n") {
		t.Fatalf("unexpected partial hunk 0 output:\n%s", onlyZero)
	}

	// Accept only hunk 1, reject hunk 0.
	onlyOne, err := ApplySelectedHunks(original, fd.Hunks, map[int]bool{0: false, 1: true})
	if err != nil {
		t.Fatalf("ApplySelectedHunks(1): %v", err)
	}
	if strings.Contains(onlyOne, "line_B_edited") || !strings.Contains(onlyOne, "line_B\n") || !strings.Contains(onlyOne, "line_R_edited") {
		t.Fatalf("unexpected partial hunk 1 output:\n%s", onlyOne)
	}

	// Accept all.
	all, err := ApplySelectedHunks(original, fd.Hunks, map[int]bool{0: true, 1: true})
	if err != nil {
		t.Fatalf("ApplySelectedHunks(all): %v", err)
	}
	if all != proposed {
		t.Fatalf("accepting all hunks did not match proposed:\ngot:\n%s\nwant:\n%s", all, proposed)
	}

	// Reject all.
	none, err := ApplySelectedHunks(original, fd.Hunks, map[int]bool{})
	if err != nil {
		t.Fatalf("ApplySelectedHunks(none): %v", err)
	}
	if none != original {
		t.Fatalf("rejecting all hunks modified original")
	}
}
