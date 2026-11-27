package skills

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEmbeddedSkillCreatorAndWorkspaceDiscovery(t *testing.T) {
	ws := t.TempDir()

	// Embedded skill-creator is always available, including alias create-skill.
	sk, ok := Find(ws, "skill-creator")
	if !ok || sk.Source != "embedded" {
		t.Fatalf("expected embedded skill-creator, got ok=%v sk=%+v", ok, sk)
	}
	alias, ok := Find(ws, "@create-skill")
	if !ok || alias.Name != "skill-creator" {
		t.Fatalf("expected create-skill alias to resolve to skill-creator, got %+v", alias)
	}

	// Workspace skill overrides/adds cleanly.
	skDir := filepath.Join(ws, ".lostra", "skills", "go-bench")
	if err := os.MkdirAll(skDir, 0o755); err != nil {
		t.Fatal(err)
	}
	err := os.WriteFile(filepath.Join(skDir, "SKILL.md"), []byte("---\nname: go-bench\ndescription: Run Go benchmarks cleanly.\n---\n# Go Bench\nRun go test -bench=.\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	found, ok := Find(ws, "go-bench")
	if !ok || found.Source != "workspace" || found.Description != "Run Go benchmarks cleanly." {
		t.Fatalf("unexpected workspace skill: ok=%v sk=%+v", ok, found)
	}

	matches := Match(ws, "bench", 4)
	if len(matches) != 1 || matches[0].Name != "go-bench" {
		t.Fatalf("unexpected Match results: %+v", matches)
	}
}
