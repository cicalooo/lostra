package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRulesSkillsBuild(t *testing.T) {
	ws, user := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("use tabs"), 0o644)
	os.WriteFile(filepath.Join(user, "RULES.md"), []byte("be brief"), 0o644)
	os.MkdirAll(filepath.Join(ws, ".lostra", "skills", "deploy"), 0o755)
	os.WriteFile(filepath.Join(ws, ".lostra", "skills", "deploy", "SKILL.md"),
		[]byte("---\nname: deploy\ndescription: ship it\n---\nrun make deploy"), 0o644)
	os.WriteFile(filepath.Join(ws, "pin.go"), []byte("package pin\n"), 0o644)

	rules := LoadRules(ws, user, nil, false)
	if len(rules) != 2 || !strings.HasSuffix(rules[0].Path, "RULES.md") {
		t.Fatalf("rules %+v", rules)
	}
	if r := LoadRules(ws, user, nil, true); len(r) != 1 {
		t.Fatalf("disable workspace rules: %+v", r)
	}
	skills := LoadSkills(SkillDirs(ws, user))
	if len(skills) != 1 || skills[0].Name != "deploy" || skills[0].Description != "ship it" {
		t.Fatalf("skills %+v", skills)
	}
	if body, _ := skills[0].Body(); strings.TrimSpace(body) != "run make deploy" {
		t.Fatalf("body %q", body)
	}
	sys := Build(Input{Workspace: ws, Model: "m", Role: "plan", RolePrompt: "read only", Rules: rules, Skills: skills,
		Pills: []string{"pin.go"}, Tools: []string{"read"}, Media: []string{"image"}})
	for _, want := range []string{"# Mode: plan", "read only", "# Rules from AGENTS.md", "use tabs", "- deploy: ship it", "pin.go", "package pin", "You can see: image"} {
		if !strings.Contains(sys, want) {
			t.Errorf("missing %q", want)
		}
	}
	// stable prefix: rules and skills come before pinned files (KV cache)
	if strings.Index(sys, "use tabs") > strings.Index(sys, "package pin") {
		t.Error("pinned files must come last")
	}
}

func TestGuidanceFollowsTools(t *testing.T) {
	build := Build(Input{Workspace: t.TempDir(), Tools: []string{"read", "edit", "write", "bash", "todo"}})
	for _, want := range []string{"Build big things in pieces", "plan it with `todo`", "what changed (files)"} {
		if !strings.Contains(build, want) {
			t.Errorf("build prompt missing %q", want)
		}
	}
	ro := Build(Input{Workspace: t.TempDir(), Tools: []string{"read", "grep"}})
	if strings.Contains(ro, "Build big things") || strings.Contains(ro, "`todo`") {
		t.Error("read-only prompt carries editing or planning guidance")
	}
	if none := Build(Input{Workspace: t.TempDir()}); strings.Contains(none, "Keep going until the task is done") {
		t.Error("tool-less prompt tells the model to keep working")
	}
}
