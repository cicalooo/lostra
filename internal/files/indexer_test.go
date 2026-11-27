package files

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestIndexerGitignoreAndFuzzyMatch(t *testing.T) {
	root := t.TempDir()

	write := func(rel, content string) {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(".gitignore", "*.log\ndist/\n!important.log\n")
	write(".git/HEAD", "ref: refs/heads/main\n")
	write("dist/bundle.js", "ignored")
	write("debug.log", "ignored")
	write("important.log", "kept via negation")
	write("cmd/lostra/main.go", "package main")
	write("internal/bus/bus.go", "package bus")
	write("internal/tui/app.go", "package tui")

	idx, err := NewIndexer(root)
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}
	paths := idx.Paths()

	for _, ignored := range []string{".git/HEAD", "dist/bundle.js", "debug.log"} {
		if slices.Contains(paths, ignored) {
			t.Fatalf("expected %q to be ignored, got paths=%v", ignored, paths)
		}
	}
	for _, kept := range []string{"important.log", "cmd/lostra/main.go", "internal/bus/bus.go", "internal/tui/app.go"} {
		if !slices.Contains(paths, kept) {
			t.Fatalf("expected %q to be indexed, got paths=%v", kept, paths)
		}
	}

	matches := idx.Match("busgo", 5)
	if len(matches) == 0 || matches[0].Path != "internal/bus/bus.go" {
		t.Fatalf("expected internal/bus/bus.go first for query 'busgo', got %+v", matches)
	}
}
