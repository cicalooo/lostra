package tools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	defaultBashTimeout = 30 * time.Second
	maxBashOutputBytes = 64 * 1024
)

// BashTool executes shell commands gated by the scoped permission engine and
// streams incremental stdout/stderr deltas onto the event bus.
type BashTool struct{}

func (t *BashTool) Name() string   { return "bash" }
func (t *BashTool) ReadOnly() bool { return false }
func (t *BashTool) Description() string {
	return "Execute a shell command in the workspace root subject to scoped permission rules."
}
func (t *BashTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":    map[string]any{"type": "string", "description": "Shell command to execute"},
			"timeout_ms": map[string]any{"type": "integer", "description": "Timeout in milliseconds (default 30000)"},
		},
		"required": []string{"command"},
	}
}

func (t *BashTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	command := strings.TrimSpace(argString(args, "command"))
	if command == "" {
		return Result{OK: false, Summary: "bash: missing command", Output: "command argument is required"}, nil
	}

	inWS := commandStaysInWorkspace(command)
	if ok, reason, pErr := checkPermission(ctx, ec, t.Name(), command, inWS); pErr != nil {
		return Result{OK: false, Summary: "bash cancelled: " + command, Output: reason}, pErr
	} else if !ok {
		return Result{OK: false, Summary: "bash denied: " + command, Output: reason}, nil
	}

	timeout := defaultBashTimeout
	if ms := argInt(args, "timeout_ms", 0); ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, "bash", "-lc", command)
	if ec.WorkspaceRoot != "" {
		cmd.Dir = ec.WorkspaceRoot
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return Result{OK: false, Summary: "bash pipe error", Output: err.Error()}, nil
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return Result{OK: false, Summary: "bash pipe error", Output: err.Error()}, nil
	}

	if err := cmd.Start(); err != nil {
		return Result{OK: false, Summary: "bash start failed", Output: err.Error()}, nil
	}

	var (
		outMu     sync.Mutex
		outBuf    bytes.Buffer
		truncated bool
	)
	appendChunk := func(streamName, chunk string) {
		outMu.Lock()
		if outBuf.Len() < maxBashOutputBytes {
			rem := maxBashOutputBytes - outBuf.Len()
			if len(chunk) > rem {
				outBuf.WriteString(chunk[:rem])
				truncated = true
			} else {
				outBuf.WriteString(chunk)
			}
		} else {
			truncated = true
		}
		outMu.Unlock()
		emitToolOutput(cmdCtx, ec, streamName, chunk)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go readPipeChunks(stdoutPipe, "stdout", appendChunk, &wg)
	go readPipeChunks(stderrPipe, "stderr", appendChunk, &wg)

	wg.Wait()
	waitErr := cmd.Wait()

	outMu.Lock()
	output := outBuf.String()
	isTrunc := truncated
	outMu.Unlock()

	if waitErr != nil {
		if ctx.Err() != nil {
			return Result{OK: false, Summary: "bash cancelled: " + command, Output: output, Truncated: isTrunc}, ctx.Err()
		}
		return Result{
			OK:        false,
			Summary:   fmt.Sprintf("bash failed (%v): %s", waitErr, command),
			Output:    strings.TrimSpace(output + "\n" + waitErr.Error()),
			Truncated: isTrunc,
		}, nil
	}

	return Result{
		OK:        true,
		Summary:   fmt.Sprintf("bash ok: %s", command),
		Output:    output,
		Truncated: isTrunc,
	}, nil
}

func readPipeChunks(r io.Reader, streamName string, onChunk func(string, string), wg *sync.WaitGroup) {
	defer wg.Done()
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			onChunk(streamName, string(buf[:n]))
		}
		if err != nil {
			return
		}
	}
}

func commandStaysInWorkspace(cmd string) bool {
	lower := strings.ToLower(cmd)
	if strings.Contains(lower, " /") || strings.Contains(lower, "../") || strings.Contains(lower, "~/") {
		return false
	}
	return true
}
