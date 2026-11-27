package event

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"lostra/internal/sessioncrypto"
)

func TestEnvelopePayloadRoundTrip(t *testing.T) {
	cases := []struct {
		typ     Type
		payload any
	}{
		{TypeUserMsg, UserMsgPayload{Text: "hello", Role: "build", PinnedFiles: []string{"main.go"}}},
		{TypeThoughtDelta, ThoughtDeltaPayload{BlockID: "thk_1", Delta: "thinking..."}},
		{TypeToolCall, ToolCallPayload{CallID: "call_1", Name: "read", Args: map[string]any{"path": "SPEC.md"}, ReadOnly: true}},
		{TypeToolResult, ToolResultPayload{CallID: "call_1", Name: "read", OK: true, Summary: "Read SPEC.md", Output: "1:abc| # Spec", DurationMs: 5}},
		{TypeFileDiff, FileDiffPayload{DiffID: "dif_1", Path: "a.go", Unified: "@@ -1 +1 @@\n-a\n+b", Hunks: 1, Additions: 1, Deletions: 1, Status: "pending"}},
		{TypeCheckpoint, CheckpointPayload{CheckpointID: "chk_1", EventSeq: 7, BatchLabel: "edit a.go", Files: []string{"a.go"}}},
		{TypeRoleSwitch, RoleSwitchPayload{FromRole: "plan", ToRole: "build", Provider: "local-llama", Model: "default", Effort: "medium", ReadOnly: false}},
		{TypeCompaction, CompactionPayload{CompactionID: "cmp_1", Summary: "<session_handoff>ok</session_handoff>", DroppedBeforeSeq: 10, KeptTurns: 2, TokensBefore: 5000, TokensAfter: 1200}},
	}

	for _, tc := range cases {
		env, err := NewEnvelope("ses_test", "trn_1", tc.typ, tc.payload)
		if err != nil {
			t.Fatalf("NewEnvelope(%s): %v", tc.typ, err)
		}
		env.Seq = 1
		if err := env.Validate(); err != nil {
			t.Fatalf("Validate(%s): %v", tc.typ, err)
		}

		raw, err := json.Marshal(env)
		if err != nil {
			t.Fatalf("Marshal(%s): %v", tc.typ, err)
		}
		var decoded Envelope
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("Unmarshal(%s): %v", tc.typ, err)
		}
		if decoded.Type != tc.typ || decoded.SessionID != "ses_test" || decoded.Version != SchemaVersion {
			t.Fatalf("round-trip mismatch for %s: %+v", tc.typ, decoded)
		}
	}
}

func TestStoreAppendReopenAndLargeReplay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.ndjson")

	store, err := OpenStore(path, WithSyncEveryWrite(true))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	// Concurrent appends must preserve strictly monotonic sequences 1..20.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			env, err := NewEnvelope("ses_conc", "trn_1", TypeTextDelta, TextDeltaPayload{
				BlockID: "blk_1",
				Delta:   "chunk",
			})
			if err != nil {
				t.Errorf("NewEnvelope: %v", err)
				return
			}
			if _, err := store.Append(env); err != nil {
				t.Errorf("Append %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and append a >128KB payload to verify bufio.Reader handles >64KB lines.
	store2, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen OpenStore: %v", err)
	}
	hugeOutput := strings.Repeat("x", 150*1024)
	bigEnv, err := NewEnvelope("ses_conc", "trn_2", TypeToolResult, ToolResultPayload{
		CallID: "call_big",
		Name:   "read",
		OK:     true,
		Output: hugeOutput,
	})
	if err != nil {
		t.Fatalf("NewEnvelope huge: %v", err)
	}
	committed, err := store2.Append(bigEnv)
	if err != nil {
		t.Fatalf("Append huge: %v", err)
	}
	if committed.Seq != 21 {
		t.Fatalf("expected resumed seq 21, got %d", committed.Seq)
	}
	_ = store2.Close()

	all, err := ReadAll(path)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(all) != 21 {
		t.Fatalf("expected 21 events, got %d", len(all))
	}
	for i, env := range all {
		wantSeq := uint64(i + 1)
		if env.Seq != wantSeq {
			t.Fatalf("event %d seq = %d, want %d", i, env.Seq, wantSeq)
		}
	}
	res, err := DecodePayload[ToolResultPayload](all[20])
	if err != nil {
		t.Fatalf("DecodePayload huge: %v", err)
	}
	if len(res.Output) != len(hugeOutput) {
		t.Fatalf("huge output length = %d, want %d", len(res.Output), len(hugeOutput))
	}

	// Verify Replay error on malformed JSON.
	if err := Replay(bytes.NewBufferString("{bad json\n"), func(Envelope) error { return nil }); err == nil {
		t.Fatal("expected error for malformed NDJSON line")
	}
}

func TestEncryptedStoreAppendReopenAndReplay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ses_enc", "events.ndjson")

	key := bytes.Repeat([]byte{0x11}, sessioncrypto.KeySize)
	codec, err := sessioncrypto.NewCodec(key)
	if err != nil {
		t.Fatal(err)
	}
	wrongKey := bytes.Repeat([]byte{0x22}, sessioncrypto.KeySize)
	wrongCodec, _ := sessioncrypto.NewCodec(wrongKey)

	store, err := OpenStore(path, WithCodec(codec))
	if err != nil {
		t.Fatalf("OpenStore encrypted: %v", err)
	}
	e1, _ := NewEnvelope("ses_enc", "trn_1", TypeUserMsg, UserMsgPayload{
		Text: "super confidential prompt text", Role: "build",
	})
	c1, err := store.Append(e1)
	if err != nil || c1.Seq != 1 {
		t.Fatalf("Append 1: env=%+v err=%v", c1, err)
	}
	_ = store.Close()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("encrypted events.ndjson mode = %#o, want 0600", info.Mode().Perm())
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), sessioncrypto.LinePrefix) {
		t.Fatalf("expected encrypted line prefix, got %q", string(raw))
	}
	if bytes.Contains(raw, []byte("super confidential")) {
		t.Fatalf("encrypted events.ndjson leaked plaintext")
	}

	// Reopen encrypted store and verify monotonic sequence continues at 2.
	store2, err := OpenStore(path, WithCodec(codec))
	if err != nil {
		t.Fatalf("reopen encrypted store: %v", err)
	}
	e2, _ := NewEnvelope("ses_enc", "trn_1", TypeTextDelta, TextDeltaPayload{
		BlockID: "blk_1", Delta: "confidential assistant reply",
	})
	c2, err := store2.Append(e2)
	if err != nil || c2.Seq != 2 {
		t.Fatalf("Append 2: seq=%d err=%v", c2.Seq, err)
	}
	_ = store2.Close()

	if _, err := ReadAll(path); err == nil {
		t.Fatal("expected error reading encrypted store without codec")
	}
	if _, err := ReadAllWithCodec(path, wrongCodec); err == nil {
		t.Fatal("expected error reading encrypted store with wrong key")
	}

	envs, err := ReadAllWithCodec(path, codec)
	if err != nil {
		t.Fatalf("ReadAllWithCodec: %v", err)
	}
	if len(envs) != 2 || envs[0].Seq != 1 || envs[1].Seq != 2 {
		t.Fatalf("unexpected replayed envelopes: %+v", envs)
	}

	// Verify mixed plaintext + encrypted replay works cleanly.
	mixedPath := filepath.Join(dir, "mixed.ndjson")
	plainStore, err := OpenStore(mixedPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = plainStore.Append(e1)
	_ = plainStore.Close()

	encStore, err := OpenStore(mixedPath, WithCodec(codec))
	if err != nil {
		t.Fatal(err)
	}
	cMixed, err := encStore.Append(e2)
	if err != nil || cMixed.Seq != 2 {
		t.Fatalf("Append mixed: seq=%d err=%v", cMixed.Seq, err)
	}
	_ = encStore.Close()

	mixedAll, err := ReadAllWithCodec(mixedPath, codec)
	if err != nil || len(mixedAll) != 2 {
		t.Fatalf("ReadAllWithCodec mixed: len=%d err=%v", len(mixedAll), err)
	}
}
