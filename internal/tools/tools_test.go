package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

func TestExploreParallelTasks(t *testing.T) {
	var mu sync.Mutex
	running, peak := 0, 0
	env := &Env{Workspace: t.TempDir(), OutputLimit: 100000, Parallel: 2,
		Spawn: func(ctx context.Context, role, task string) (string, error) {
			mu.Lock()
			running++
			peak = max(peak, running)
			mu.Unlock()
			time.Sleep(30 * time.Millisecond)
			mu.Lock()
			running--
			mu.Unlock()
			return "report for " + task, nil
		}}
	var progress []string
	env.Output = func(s string) { mu.Lock(); progress = append(progress, s); mu.Unlock() }
	r, _ := Explore{}.Run(context.Background(), env, json.RawMessage(`{"tasks":["a","b","c","d","e"]}`))
	if peak != 2 {
		t.Fatalf("peak concurrency %d, want 2", peak)
	}
	for _, want := range []string{"## 1. a\nreport for a", "## 4. d\nreport for d"} {
		if !strings.Contains(r.Output, want) {
			t.Fatalf("missing %q in %s", want, r.Output)
		}
	}
	if strings.Contains(r.Output, "report for e") || len(progress) != 4 {
		t.Fatalf("cap 4 tasks: %s / %v", r.Output, progress)
	}
	if r, _ := (Explore{}).Run(context.Background(), env, json.RawMessage(`{}`)); !r.IsError {
		t.Fatal("empty explore must error")
	}
}

func TestLimitSpillsWholeOutput(t *testing.T) {
	dir := t.TempDir()
	env := &Env{OutputLimit: 100, SpillDir: filepath.Join(dir, "spill")}
	full := strings.Repeat("0123456789", 50)
	out := env.Limit(full)
	i := strings.Index(out, filepath.Join(dir, "spill"))
	if i < 0 || len(out) > 400 {
		t.Fatalf("no spill note: %q", out)
	}
	path := strings.Fields(out[i:])[0]
	path = strings.TrimRight(path, ":")
	b, err := os.ReadFile(path)
	if err != nil || string(b) != full {
		t.Fatalf("spill %q: %v", path, err)
	}
	if (&Env{OutputLimit: 100}).Limit(full) == out {
		t.Fatal("spill note missing difference")
	}
}

func TestReadPagesWholeLines(t *testing.T) {
	env := testEnv(t, config.Permissions{}) // OutputLimit 4096
	var b strings.Builder
	for i := 1; i <= 500; i++ {
		b.WriteString(strings.Repeat("x", 40) + "\n")
	}
	b.WriteString(strings.Repeat("y", 5000) + "\n")
	if err := os.WriteFile(filepath.Join(env.Workspace, "big.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	r := run(t, Read{}, env, map[string]any{"path": "big.txt"})
	if strings.Contains(r.Output, "omitted") || len(r.Output) > 4096+200 {
		t.Fatalf("read cut mid-output (%d bytes):\n%s", len(r.Output), r.Output[len(r.Output)-300:])
	}
	if !strings.Contains(r.Output, "of 501") || !strings.Contains(r.Output, "next offset") {
		t.Fatalf("no paging footer:\n%s", r.Output[len(r.Output)-300:])
	}
	// the next page starts right after the last line shown
	lines := strings.Split(strings.TrimSpace(r.Output), "\n")
	last := lines[len(lines)-2]
	n, _, _ := hashline.ParseAnchor(strings.TrimSpace(last[:strings.Index(last, "|")]))
	r2 := run(t, Read{}, env, map[string]any{"path": "big.txt", "offset": n + 1})
	if !strings.HasPrefix(strings.TrimSpace(r2.Output), strconv.Itoa(n+1)+":") {
		t.Fatalf("page 2 starts wrong:\n%s", r2.Output[:100])
	}
	// a huge line is clipped, keeps its anchor
	r3 := run(t, Read{}, env, map[string]any{"path": "big.txt", "offset": 501})
	if !strings.Contains(r3.Output, "line clipped: 5000 bytes") || !strings.HasPrefix(r3.Output, "501:"+hashline.Hash(strings.Repeat("y", 5000))) {
		t.Fatalf("long line: %.200s", r3.Output)
	}
}

func TestSyntaxCheckAfterWrite(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	r := run(t, Write{}, env, map[string]any{"path": "x.json", "content": "{\n  \"a\": 1,\n  \"b\": \n}\n"})
	if !strings.Contains(r.Output, "syntax error (json): line 4") {
		t.Fatalf("%s", r.Output)
	}
	r = run(t, Write{}, env, map[string]any{"path": "y.json", "content": "{\"a\": 1}\n"})
	if !strings.Contains(r.Output, "syntax ok (json)") {
		t.Fatalf("%s", r.Output)
	}
	if _, err := exec.LookPath("node"); err == nil {
		r = run(t, Write{}, env, map[string]any{"path": "a.user.js", "content": "(function () {\n  const x = ;\n})();\n"})
		if !strings.Contains(r.Output, "syntax error (node --check)") || !strings.Contains(r.Output, "a.user.js:2") {
			t.Fatalf("%s", r.Output)
		}
	}
	env.NoSyntaxCheck = true
	r = run(t, Write{}, env, map[string]any{"path": "z.json", "content": "{"})
	if strings.Contains(r.Output, "syntax") {
		t.Fatalf("check ran while off: %s", r.Output)
	}
}

func TestWriteAppendBuildsInParts(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	r := run(t, Write{}, env, map[string]any{"path": "a.json", "content": "[\n  1,"})
	if !strings.Contains(r.Output, "created a.json (2 lines)") || !strings.Contains(r.Output, "it ends:") || !strings.Contains(r.Output, "2:"+hashline.Hash("  1,")+"|   1,") {
		t.Fatalf("create: %s", r.Output)
	}
	if !strings.Contains(r.Output, "syntax error (json)") {
		t.Fatalf("partial file should fail the check: %s", r.Output)
	}
	r = run(t, Write{}, env, map[string]any{"path": "a.json", "content": "  2\n]\n", "append": true})
	b, _ := os.ReadFile(filepath.Join(env.Workspace, "a.json"))
	if string(b) != "[\n  1,\n  2\n]\n" || !strings.Contains(r.Output, "syntax ok (json)") {
		t.Fatalf("append: %q\n%s", b, r.Output)
	}
	r = run(t, Write{}, env, map[string]any{"path": "b.txt", "content": "x\n", "append": true}) // creates
	if b, _ := os.ReadFile(filepath.Join(env.Workspace, "b.txt")); string(b) != "x\n" || r.IsError {
		t.Fatalf("append to missing file: %q %s", b, r.Output)
	}
}

func TestBashChecksFilesItWrites(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	r := run(t, Bash{}, env, map[string]any{"command": "cat > c.json <<'EOF'\n{\"a\": }\nEOF\necho wrote"})
	if !strings.Contains(r.Output, "c.json: syntax error (json)") {
		t.Fatalf("%s", r.Output)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(env.Workspace, "c.json"), old, old); err != nil {
		t.Fatal(err)
	}
	r = run(t, Bash{}, env, map[string]any{"command": "ls c.json"})
	if r.IsError || strings.Contains(r.Output, "syntax") {
		t.Fatalf("checked an untouched file: %s", r.Output)
	}
}

func TestEditOldStringAndMovedAnchors(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	path := filepath.Join(env.Workspace, "m.js")
	os.WriteFile(path, []byte("const a = 1;\nconst b = 2;\nconst b2 = 2;\n"), 0o644)
	r := run(t, Edit{}, env, map[string]any{"path": "m.js", "old_string": "const a = 1;", "new_string": "const a = 10;"})
	if b, _ := os.ReadFile(path); r.IsError || string(b) != "const a = 10;\nconst b = 2;\nconst b2 = 2;\n" {
		t.Fatalf("%s / %q", r.Output, b)
	}
	if r := run(t, Edit{}, env, map[string]any{"path": "m.js", "old_string": "= 2;", "new_string": "= 3;"}); !r.IsError || !strings.Contains(r.Output, "occurs 2 times") {
		t.Fatalf("ambiguous: %s", r.Output)
	}
	run(t, Edit{}, env, map[string]any{"path": "m.js", "old_string": "= 2;", "new_string": "= 3;", "replace_all": true})
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "b = 3;\nconst b2 = 3;") {
		t.Fatalf("replace_all: %q", b)
	}
	r = run(t, Edit{}, env, map[string]any{"path": "m.js", "old_string": "const b = 4;", "new_string": "x"})
	if !r.IsError || !strings.Contains(r.Output, "not found") {
		t.Fatalf("miss: %s", r.Output)
	}
	// anchors from before an insertion are followed
	anchor := hashline.Anchor(3, "const b2 = 3;")
	run(t, Edit{}, env, map[string]any{"path": "m.js", "ops": []map[string]any{{"op": "insert_after", "start": "0", "content": "'use strict';"}}})
	r = run(t, Edit{}, env, map[string]any{"path": "m.js", "ops": []map[string]any{{"op": "replace", "start": anchor, "content": "const c = 5;"}}})
	if b, _ := os.ReadFile(path); r.IsError || !strings.HasSuffix(string(b), "const c = 5;\n") || !strings.Contains(r.Output, "3→4") {
		t.Fatalf("moved: %s / %q", r.Output, b)
	}
}

func TestEditOldStringCRLF(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	path := filepath.Join(env.Workspace, "w.txt")
	os.WriteFile(path, []byte("one\r\ntwo\r\nthree\r\n"), 0o644)
	r := run(t, Edit{}, env, map[string]any{"path": "w.txt", "old_string": "one\ntwo", "new_string": "1\n2"})
	if b, _ := os.ReadFile(path); r.IsError || string(b) != "1\r\n2\r\nthree\r\n" {
		t.Fatalf("%s / %q", r.Output, b)
	}
}

func TestPlaceholderContentRefused(t *testing.T) {
	env := testEnv(t, config.Permissions{})
	stub := "[placeholder: 60 lines (2.0 KiB) pruned from history to save context; the file has them. Never send a placeholder as content]"
	r := run(t, Write{}, env, map[string]any{"path": "p.js", "content": stub})
	if !r.IsError || !strings.Contains(r.Output, "placeholder") {
		t.Fatalf("%s", r.Output)
	}
	if _, err := os.Stat(filepath.Join(env.Workspace, "p.js")); err == nil {
		t.Fatal("placeholder written to disk")
	}
	os.WriteFile(filepath.Join(env.Workspace, "q.js"), []byte("a\n"), 0o644)
	if r := run(t, Edit{}, env, map[string]any{"path": "q.js", "old_string": "a", "new_string": stub}); !r.IsError {
		t.Fatalf("edit took a placeholder: %s", r.Output)
	}
	cmd := "cat > x.sh <<'EOF'\necho hi\n[placeholder: 1.2 KiB more of this command pruned from history to save context. Never send a placeholder as a command]"
	if r := run(t, Bash{}, env, map[string]any{"command": cmd}); !r.IsError || !strings.Contains(r.Output, "placeholder") {
		t.Fatalf("bash ran a placeholder: %s", r.Output)
	}
}
