package checkpoint

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotRestore(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	write := func(p, s string) {
		os.MkdirAll(filepath.Dir(filepath.Join(ws, p)), 0o755)
		os.WriteFile(filepath.Join(ws, p), []byte(s), 0o644)
	}
	write("a.txt", "one")
	write("keep/b.txt", "two")
	write(".gitignore", "ignored.log\n")
	write("ignored.log", "log1")

	s, err := Open(ctx, filepath.Join(t.TempDir(), "shadow.git"), ws, "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.Snapshot(ctx, "before bash")
	if err != nil {
		t.Fatal(err)
	}
	// a "bash" run mutates, creates and deletes
	write("a.txt", "CHANGED")
	write("new/c.txt", "created")
	os.Remove(filepath.Join(ws, "keep/b.txt"))
	write("ignored.log", "log2")

	changed, err := s.Restore(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 3 {
		t.Fatalf("changed %v", changed)
	}
	read := func(p string) string { b, _ := os.ReadFile(filepath.Join(ws, p)); return string(b) }
	if read("a.txt") != "one" || read("keep/b.txt") != "two" {
		t.Fatalf("not restored: a=%q b=%q", read("a.txt"), read("keep/b.txt"))
	}
	if _, err := os.Stat(filepath.Join(ws, "new/c.txt")); !os.IsNotExist(err) {
		t.Fatal("created file survived restore")
	}
	if read("ignored.log") != "log2" {
		t.Fatal("ignored file must be left alone")
	}
	// identical snapshot dedupes
	r1, _ := s.Snapshot(ctx, "x")
	r2, _ := s.Snapshot(ctx, "y")
	if r1 != r2 {
		t.Fatal("identical snapshots should share a commit")
	}
}
