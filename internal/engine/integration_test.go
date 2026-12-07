//go:build basalt

// Integration tests against the real Basalt Python server running its
// --mock-engine (no GPU). Run with:
//
//	BASALT_ROOT=/path/to/basalt go test -tags basalt ./internal/engine/
package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/config"
)

func basaltRoot(t *testing.T) string {
	root := os.Getenv("BASALT_ROOT")
	if root == "" {
		t.Skip("set BASALT_ROOT to a Basalt install (with .venv) to run integration tests")
	}
	if _, err := os.Stat(filepath.Join(root, ".venv", "bin", "python")); err != nil {
		t.Skipf("no basalt venv under %s", root)
	}
	return root
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// fakeInstall builds an install root whose bin/basalt runs the real server
// with --mock-engine, replying with script.
func fakeInstall(t *testing.T, script string) config.EngineProfile {
	real := basaltRoot(t)
	dir := t.TempDir()
	port := freePort(t)
	os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	launcher := fmt.Sprintf(`#!/bin/sh
cd %q && exec .venv/bin/python -m serve.server --mock-engine --alias mock --port %d --script %s
`, real, port, "'"+strings.ReplaceAll(script, "'", `'\''`)+"'")
	os.WriteFile(filepath.Join(dir, "bin", "basalt"), []byte(launcher), 0o755)
	writePack(t, filepath.Join(dir, "mock.basalt"), "dense", "dense.index", "experts", "experts.layout", "gguf", "meta", "hc8")
	cfg := filepath.Join(dir, "serve.json")
	os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":2,"models":[{"model":"mock.basalt","alias":"mock"}],"server":{"host":"127.0.0.1","port":%d}}`, port)), 0o644)
	p, err := (config.EngineProfile{Name: "it", Root: dir, Config: cfg, StopOnExit: true,
		StartupTimeout: config.Duration(60 * time.Second)}).Normalized()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLaunchStreamStop(t *testing.T) {
	p := fakeInstall(t, "<tool_call>\n<function=read>\n<parameter=path>\nmain.go\n</parameter>\n</function>\n</tool_call>")
	s, err := New(p, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lines []string
	s.OnStatus = func(st Status) {
		if st.LogLine != "" {
			mu.Lock()
			lines = append(lines, st.LogLine)
			mu.Unlock()
		}
	}
	ctx := context.Background()
	m, err := s.Ensure(ctx)
	if err != nil {
		t.Fatalf("ensure: %v\n%s", err, s.LogTail(30))
	}
	defer s.Stop(ctx)
	if !s.Owned() || m.ID != "mock" {
		t.Fatalf("owned=%v model=%+v", s.Owned(), m)
	}

	tools := []basalt.Tool{{Type: "function", Function: basalt.FunctionDef{Name: "read", Description: "read a file",
		Parameters: []byte(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)}}}
	res, err := s.Client.Stream(ctx, basalt.ChatRequest{Model: "mock", Effort: basalt.EffortNone, SessionID: "it",
		Messages: []basalt.Message{{Role: "user", Text: "read main.go"}}, Tools: tools}, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(res.Message.ToolCalls) != 1 || res.Message.ToolCalls[0].Function.Name != "read" ||
		!strings.Contains(res.Message.ToolCalls[0].Function.Arguments, "main.go") {
		t.Fatalf("tool calls: %+v finish=%s text=%q", res.Message.ToolCalls, res.Finish, res.Message.Text)
	}

	// attach from a second supervisor: not owned
	s2, _ := New(p, t.TempDir())
	if _, err := s2.Ensure(ctx); err != nil || s2.Owned() {
		t.Fatalf("attach: owned=%v err=%v", s2.Owned(), err)
	}

	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Client.Health(ctx); err == nil {
		t.Fatal("server still answering after stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) == 0 {
		t.Fatal("no [server] log lines seen")
	}
}

func TestOverflowIsTyped(t *testing.T) {
	p := fakeInstall(t, "ok")
	s, _ := New(p, t.TempDir())
	ctx := context.Background()
	if _, err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx)
	_, err := s.Client.Stream(ctx, basalt.ChatRequest{Model: "mock", MaxTokens: 1 << 20,
		Messages: []basalt.Message{{Role: "user", Text: "x"}}}, nil)
	if !errors.Is(err, basalt.ErrContextOverflow) {
		t.Fatalf("want overflow, got %v", err)
	}
}

func TestCrashRestartAndSleep(t *testing.T) {
	p := fakeInstall(t, "hello")
	p.RestartOnCrash = true
	s, err := New(p, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.Ensure(ctx); err != nil {
		t.Fatalf("ensure: %v\n%s", err, s.LogTail(30))
	}
	defer s.Stop(ctx)

	// park and wake against the real server
	switch err := s.Park(ctx); {
	case errors.Is(err, ErrSleepUnsupported):
		t.Log("mock engine cannot sleep; park/wake covered by unit tests")
	case err != nil:
		t.Fatalf("park: %v", err)
	default:
		if st, err := s.Client.Status(ctx); err != nil || !st.Asleep {
			t.Fatalf("status after park: %+v %v", st, err)
		}
		if err := s.EnsureAwake(ctx); err != nil {
			t.Fatalf("wake: %v", err)
		}
	}

	recovered := make(chan struct{}, 1)
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go s.WatchHealth(wctx, 200*time.Millisecond, func() { recovered <- struct{}{} })
	s.mu.Lock()
	pid := s.cmd.Process.Pid
	s.mu.Unlock()
	syscall.Kill(-pid, syscall.SIGKILL) // crash
	select {
	case <-recovered:
	case <-time.After(90 * time.Second):
		t.Fatalf("not restarted\n%s", s.LogTail(30))
	}
	if _, err := s.Client.Health(ctx); err != nil || !s.Owned() {
		t.Fatalf("after restart: owned=%v err=%v", s.Owned(), err)
	}
}
