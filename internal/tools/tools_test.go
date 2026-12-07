package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lostra/internal/config"
	"lostra/internal/gate"
	"lostra/internal/hashline"
)

func testEnv(t *testing.T, perms config.Permissions) *Env {
	t.Helper()
	if perms.Default == "" {
		perms.Default = "allow"
	}
	g, err := gate.New(perms)
	if err != nil {
		t.Fatal(err)
	}
	return &Env{Workspace: t.TempDir(), Gate: g, BashTimeout: 5 * time.Second, OutputLimit: 4096}
}

func run(t *testing.T, tool Tool, env *Env, args any) Result {
	t.Helper()
	b, _ := json.Marshal(args)
	r, err := tool.Run(context.Background(), env, b)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReadEditWrite(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	r := run(t, Write{}, env, map[string]any{"path": "a/b.txt", "content": "one\ntwo\nthree"})
	if r.IsError || !strings.Contains(r.Output, "created a/b.txt") {
		t.Fatalf("write: %+v", r)
	}
	data, _ := os.ReadFile(filepath.Join(env.Workspace, "a/b.txt"))
	if string(data) != "one\ntwo\nthree\n" {
		t.Fatalf("content %q", data)
	}
	r = run(t, Read{}, env, map[string]any{"path": "a/b.txt"})
	if !strings.Contains(r.Output, "2:"+hashline.Hash("two")+"| two") {
		t.Fatalf("read: %s", r.Output)
	}
	r = run(t, Edit{}, env, map[string]any{"path": "a/b.txt", "ops": []map[string]string{
		{"op": "replace", "start": hashline.Anchor(2, "two"), "content": "TWO"}}})
	if r.IsError || !strings.Contains(r.Diff, "+TWO") {
		t.Fatalf("edit: %+v", r)
	}
	r = run(t, Edit{}, env, map[string]any{"path": "a/b.txt", "ops": []map[string]string{
		{"op": "replace", "start": hashline.Anchor(2, "two"), "content": "again"}}})
	if !r.IsError || !strings.Contains(r.Output, "stale") {
		t.Fatalf("stale edit should fail: %+v", r)
	}
}

func TestEditPartialHunks(t *testing.T) {
	env := testEnv(t, config.Permissions{ReviewEdits: true})
	env.Gate.SetPrompter(func(ctx context.Context, r gate.Request, s string) (gate.Answer, error) {
		if len(r.Hunks) != 2 {
			t.Errorf("hunks %d", len(r.Hunks))
		}
		return gate.Answer{Allow: true, Hunks: map[int]bool{1: true}}, nil
	})
	p := filepath.Join(env.Workspace, "f.txt")
	os.WriteFile(p, []byte("a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"), 0o644)
	r := run(t, Write{}, env, map[string]any{"path": "f.txt", "content": "A\nb\nc\nd\ne\nf\ng\nh\ni\nJ\n"})
	if r.IsError || !strings.Contains(r.Output, "only some hunks") {
		t.Fatalf("%+v", r)
	}
	data, _ := os.ReadFile(p)
	if string(data) != "a\nb\nc\nd\ne\nf\ng\nh\ni\nJ\n" {
		t.Fatalf("content %q", data)
	}
}

func TestDeniedWrite(t *testing.T) {
	env := testEnv(t, config.Permissions{Deny: []string{"write(secret*)"}})
	r := run(t, Write{}, env, map[string]any{"path": "secret.txt", "content": "x"})
	if !r.IsError || !strings.Contains(r.Output, "denied") {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(env.Workspace, "secret.txt")); err == nil {
		t.Fatal("file written despite deny")
	}
}

func TestBash(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	var streamed strings.Builder
	env.Output = func(s string) { streamed.WriteString(s) }
	r := run(t, Bash{}, env, map[string]any{"command": "echo hi; echo err >&2; exit 3"})
	if !r.IsError || !strings.Contains(r.Output, "hi") || !strings.Contains(r.Output, "[exit 3]") || !strings.Contains(streamed.String(), "err") {
		t.Fatalf("%+v streamed=%q", r, streamed.String())
	}
	r = run(t, Bash{}, env, map[string]any{"command": "sleep 30 & sleep 30", "timeout_s": 1})
	if !r.IsError || !strings.Contains(r.Output, "timed out") {
		t.Fatalf("%+v", r)
	}
}

func TestGlobGrep(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	for _, f := range []string{"a.go", "x/b.go", "x/y/c.go", "x/readme.md"} {
		p := filepath.Join(env.Workspace, f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("package main\nfunc Hello() {}\n"), 0o644)
	}
	r := run(t, Glob{}, env, map[string]any{"pattern": "**/*.go"})
	if strings.Count(r.Output, ".go") != 3 {
		t.Fatalf("glob: %s", r.Output)
	}
	r = run(t, Glob{}, env, map[string]any{"pattern": "x/*.go"})
	if strings.TrimSpace(r.Output) != "x/b.go" {
		t.Fatalf("glob x/*.go: %q", r.Output)
	}
	r = run(t, Grep{}, env, map[string]any{"pattern": "func Hel+o", "glob": "*.go"})
	if strings.Count(r.Output, "Hello") != 3 {
		t.Fatalf("grep: %s", r.Output)
	}
	res, _ := grepFallback(context.Background(), env, "hello", ".", "*.md", true, 10)
	if !strings.Contains(res.Output, "readme.md:2:") {
		t.Fatalf("fallback: %s", res.Output)
	}
}
