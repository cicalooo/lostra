package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lostra/internal/event"
	"lostra/internal/sessioncrypto"
)

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := fn()
	_ = w.Close()
	os.Stdout = orig
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), runErr
}

func TestReplayDeterminismAndHeadlessCLI(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.ndjson")

	store, err := event.OpenStore(logPath)
	if err != nil {
		t.Fatal(err)
	}
	e1, _ := event.NewEnvelope("ses_det", "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: dir, Role: "build", Provider: "local-llama", Model: "qwen3", Effort: "medium",
	})
	_, _ = store.Append(e1)
	e2, _ := event.NewEnvelope("ses_det", "trn_1", event.TypeUserMsg, event.UserMsgPayload{
		Text: "hello determinism", Role: "build",
	})
	_, _ = store.Append(e2)
	e3, _ := event.NewEnvelope("ses_det", "trn_1", event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: "txt_1", Delta: "deterministic reply",
	})
	_, _ = store.Append(e3)
	_ = store.Close()

	out1, err := captureStdout(t, func() error {
		return run([]string{"--replay", logPath, "--replay-json"})
	})
	if err != nil {
		t.Fatalf("replay 1: %v", err)
	}
	out2, err := captureStdout(t, func() error {
		return run([]string{"--replay", logPath, "--replay-json"})
	})
	if err != nil {
		t.Fatalf("replay 2: %v", err)
	}
	if out1 != out2 {
		t.Fatalf("non-deterministic --replay-json output:\n1:\n%s\n2:\n%s", out1, out2)
	}
	if !strings.Contains(out1, `"deterministic reply"`) {
		t.Fatalf("expected replayed assistant text in JSON, got:\n%s", out1)
	}

	headlessOut, err := captureStdout(t, func() error {
		return run([]string{"--headless"})
	})
	if err != nil {
		t.Fatalf("--headless failed: %v", err)
	}
	if !strings.Contains(headlessOut, "lostra headless ready") {
		t.Fatalf("unexpected headless output: %q", headlessOut)
	}
}

func TestEncryptSessionsCLIAndReplay(t *testing.T) {
	lostraDir := filepath.Join(t.TempDir(), ".lostra")
	sesDir := filepath.Join(lostraDir, "sessions", "ses_cli")
	logPath := filepath.Join(sesDir, "events.ndjson")
	clipDir := filepath.Join(lostraDir, "clipboard")
	if err := os.MkdirAll(clipDir, 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := event.OpenStore(logPath)
	if err != nil {
		t.Fatal(err)
	}
	e1, _ := event.NewEnvelope("ses_cli", "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: lostraDir, Role: "build", Provider: "local-llama", Model: "qwen3", Effort: "medium",
	})
	_, _ = store.Append(e1)
	e2, _ := event.NewEnvelope("ses_cli", "trn_1", event.TypeUserMsg, event.UserMsgPayload{
		Text: "cli secret prompt", Role: "build",
	})
	_, _ = store.Append(e2)
	_ = store.Close()

	if err := os.WriteFile(filepath.Join(clipDir, "clip-1.png"), []byte("PNG-PLAIN-DATA"), 0o644); err != nil {
		t.Fatal(err)
	}

	keyPath := filepath.Join(t.TempDir(), "session.key")
	t.Setenv("LOSTRA_SESSION_KEY_FILE", keyPath)
	t.Setenv("LOSTRA_SESSION_KEY", "")

	encOut, err := captureStdout(t, func() error {
		return run([]string{"--encrypt-sessions", "--encrypt-dir", lostraDir})
	})
	if err != nil {
		t.Fatalf("--encrypt-sessions failed: %v", err)
	}
	if !strings.Contains(encOut, "sessions_converted=1") || !strings.Contains(encOut, "clipboard_converted=1") {
		t.Fatalf("unexpected --encrypt-sessions output: %q", encOut)
	}
	if strings.Contains(encOut, "cli secret prompt") {
		t.Fatalf("--encrypt-sessions output must never leak prompt text")
	}

	rawEv, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(rawEv), sessioncrypto.LinePrefix) || strings.Contains(string(rawEv), "cli secret prompt") {
		t.Fatalf("events.ndjson not encrypted on disk")
	}

	replayOut, err := captureStdout(t, func() error {
		return run([]string{"--replay", logPath, "--replay-json"})
	})
	if err != nil {
		t.Fatalf("--replay after encryption failed: %v", err)
	}
	if !strings.Contains(replayOut, `"cli secret prompt"`) {
		t.Fatalf("expected decrypted prompt in --replay-json output, got:\n%s", replayOut)
	}
}
