package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"lostra/internal/gate"
	"lostra/internal/history"
)

// Bash runs a shell command in the workspace.
type Bash struct{}

func (Bash) Name() string   { return "bash" }
func (Bash) ReadOnly() bool { return false }
func (Bash) Description() string {
	return "Run a bash command in the workspace root (non-interactive; stdin is closed). Output is combined " +
		"stdout+stderr, truncated when long. timeout_s defaults to the configured limit (max 1800)."
}
func (Bash) Schema() json.RawMessage {
	return schema(`"command":{"type":"string"},"timeout_s":{"type":"integer"},`+
		`"description":{"type":"string","description":"what the command does, in a few words"}`, "command")
}

// lockedBuffer collects output while streaming it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	cb  func(string)
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.buf.Write(p)
	b.mu.Unlock()
	if b.cb != nil {
		b.cb(string(p))
	}
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (Bash) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Command     string `json:"command"`
		TimeoutS    int    `json:"timeout_s"`
		Description string `json:"description"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if strings.TrimSpace(a.Command) == "" {
		return Errorf("command is required"), nil
	}
	if history.IsPlaceholder(a.Command) {
		return placeholderError(), nil
	}
	if res, ok := interceptRead(ctx, env, a.Command); ok {
		return res, nil
	}
	summary := a.Command
	if a.Description != "" {
		summary = a.Description + ": " + a.Command
	}
	ans, err := env.Gate.Check(ctx, gate.Request{Tool: "bash", Target: a.Command, Summary: summary})
	if err != nil {
		return Result{}, err
	}
	if !ans.Allow {
		return Result{Output: deniedText(ans), IsError: true}, nil
	}
	timeout := env.BashTimeout
	if a.TimeoutS > 0 {
		timeout = time.Duration(min(a.TimeoutS, 1800)) * time.Second
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command("bash", "-c", a.Command)
	cmd.Dir = env.Workspace
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "LOSTRA=1", "TERM=dumb", "NO_COLOR=1", "GIT_PAGER=cat", "PAGER=cat")
	for k, v := range env.ExtraEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out := &lockedBuffer{cb: env.Output}
	cmd.Stdout, cmd.Stderr = out, out
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Errorf("%v", err), nil
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var werr error
	select {
	case werr = <-done:
	case <-rctx.Done():
		// kill the whole group: background children too
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case werr = <-done:
		case <-time.After(3 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			werr = <-done
		}
	}
	text := env.Limit(out.String())
	code := 0
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		code = ee.ExitCode()
	} else if werr != nil {
		code = -1
	}
	meta := map[string]any{"exit": code, "ms": time.Since(start).Milliseconds()}
	switch {
	case errors.Is(rctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
		return Result{Output: fmt.Sprintf("%s\n[timed out after %s; process group killed]", text, timeout), IsError: true, Meta: meta}, nil
	case ctx.Err() != nil:
		return Result{Output: text + "\n[cancelled]", IsError: true, Meta: meta}, nil
	case code != 0:
		return Result{Output: fmt.Sprintf("%s\n[exit %d]", text, code), IsError: true, Meta: meta}, nil
	}
	if text == "" {
		text = "(no output)"
	}
	if !env.NoSyntaxCheck {
		if chk := checkTouched(ctx, env, a.Command, start.Add(-time.Second)); chk != "" {
			text += "\n" + chk
		}
	}
	return Result{Output: text, Meta: meta}, nil
}
