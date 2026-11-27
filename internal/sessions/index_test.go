package sessions

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"lostra/internal/event"
	"lostra/internal/sessioncrypto"
)

func TestSessionIndexerCacheSearchAndReplayDeterminism(t *testing.T) {
	sessionsRoot := t.TempDir()

	writeSession := func(sid, prompt, reply string) string {
		dir := filepath.Join(sessionsRoot, sid)
		path := filepath.Join(dir, "events.ndjson")
		store, err := event.OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		e1, _ := event.NewEnvelope(sid, "", event.TypeSessionStarted, event.SessionStartedPayload{
			CWD: "/repo", Role: "build", Provider: "local-llama", Model: "qwen3", Effort: "medium",
		})
		_, _ = store.Append(e1)
		e2, _ := event.NewEnvelope(sid, "trn_1", event.TypeUserMsg, event.UserMsgPayload{
			Text: prompt, Role: "build",
		})
		_, _ = store.Append(e2)
		e3, _ := event.NewEnvelope(sid, "trn_1", event.TypeTextDelta, event.TextDeltaPayload{
			BlockID: "txt_1", Delta: reply,
		})
		_, _ = store.Append(e3)
		_ = store.Close()
		return path
	}

	p1 := writeSession("ses_alpha", "Refactor bus locking", "Done refactoring bus")
	_ = writeSession("ses_beta", "Fix markdown code fence", "Updated highlighter")

	idx := NewIndexer(sessionsRoot)
	list, err := idx.Refresh()
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 indexed sessions, got %d", len(list))
	}
	if _, err := os.Stat(filepath.Join(sessionsRoot, "index.json")); err != nil {
		t.Fatalf("expected persistent index.json: %v", err)
	}

	hits := idx.Search("bus locking", 5)
	if len(hits) == 0 || hits[0].SessionID != "ses_alpha" {
		t.Fatalf("expected ses_alpha first for query, got %+v", hits)
	}
	if hits[0].Title == "" || hits[0].Slug == "" {
		t.Fatalf("expected auto-generated Title and Slug on legacy session summary, got %+v", hits[0])
	}
	titleHits := idx.Search(hits[0].Slug, 5)
	if len(titleHits) == 0 || titleHits[0].SessionID != "ses_alpha" {
		t.Fatalf("expected Search by slug %q to find ses_alpha, got %+v", hits[0].Slug, titleHits)
	}

	st1, _, err := LoadTranscript(p1)
	if err != nil {
		t.Fatal(err)
	}
	st2, _, err := LoadTranscript(p1)
	if err != nil {
		t.Fatal(err)
	}
	if st1.LastSeq != st2.LastSeq || len(st1.Items) != len(st2.Items) || st1.TurnCount != 1 {
		t.Fatalf("non-deterministic LoadTranscript: %+v vs %+v", st1, st2)
	}
}

func TestEncryptedIndexerAndMigrateLostraDir(t *testing.T) {
	lostraDir := t.TempDir()
	sessionsRoot := filepath.Join(lostraDir, "sessions")
	clipDir := filepath.Join(lostraDir, "clipboard")
	if err := os.MkdirAll(clipDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create legacy plaintext session and plaintext index.json.
	sesDir := filepath.Join(sessionsRoot, "ses_legacy")
	evPath := filepath.Join(sesDir, "events.ndjson")
	plainStore, err := event.OpenStore(evPath)
	if err != nil {
		t.Fatal(err)
	}
	e1, _ := event.NewEnvelope("ses_legacy", "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: "/repo", Role: "build", Provider: "local-llama", Model: "qwen3", Effort: "medium",
	})
	_, _ = plainStore.Append(e1)
	e2, _ := event.NewEnvelope("ses_legacy", "trn_1", event.TypeUserMsg, event.UserMsgPayload{
		Text: "my secret legacy prompt", Role: "build",
	})
	_, _ = plainStore.Append(e2)
	e3, _ := event.NewEnvelope("ses_legacy", "trn_1", event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: "txt_1", Delta: "legacy secret reply",
	})
	_, _ = plainStore.Append(e3)
	_ = plainStore.Close()

	plainIdx := NewIndexer(sessionsRoot)
	if _, err := plainIdx.Refresh(); err != nil {
		t.Fatalf("plain Refresh: %v", err)
	}

	// Create legacy plaintext clipboard image.
	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), []byte("legacy-clipboard-pixels")...)
	clipPath := filepath.Join(clipDir, "clip-123.png")
	if err := os.WriteFile(clipPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Migrate in place using a generated key.
	t.Setenv("LOSTRA_SESSION_KEY_FILE", filepath.Join(t.TempDir(), "session.key"))
	t.Setenv("LOSTRA_SESSION_KEY", "")
	codec, _, err := sessioncrypto.LoadOrCreateCodec("")
	if err != nil {
		t.Fatal(err)
	}

	rep1, err := MigrateLostraDir(lostraDir, codec)
	if err != nil {
		t.Fatalf("MigrateLostraDir 1: %v", err)
	}
	if rep1.SessionsEncrypted != 1 || rep1.ClipboardEncrypted != 1 || !rep1.IndexEncrypted {
		t.Fatalf("unexpected migration report 1: %+v", rep1)
	}

	// Verify zero plaintext remains on disk in events.ndjson, index.json, or clipboard.
	rawEv, _ := os.ReadFile(evPath)
	if bytes.Contains(rawEv, []byte("my secret legacy prompt")) || bytes.Contains(rawEv, []byte("legacy secret reply")) {
		t.Fatalf("events.ndjson still contains plaintext after migration")
	}
	rawIdx, _ := os.ReadFile(filepath.Join(sessionsRoot, "index.json"))
	if !sessioncrypto.IsEncryptedBlob(rawIdx) || bytes.Contains(rawIdx, []byte("my secret legacy prompt")) {
		t.Fatalf("index.json is not properly encrypted after migration")
	}
	rawClip, _ := os.ReadFile(clipPath)
	if !sessioncrypto.IsEncryptedBlob(rawClip) || bytes.Contains(rawClip, []byte("legacy-clipboard-pixels")) {
		t.Fatalf("clipboard image still contains plaintext after migration")
	}

	// Idempotent second run must report already encrypted.
	rep2, err := MigrateLostraDir(lostraDir, codec)
	if err != nil {
		t.Fatalf("MigrateLostraDir 2: %v", err)
	}
	if rep2.SessionsEncrypted != 0 || rep2.SessionsAlreadyEncrypted != 1 ||
		rep2.ClipboardEncrypted != 0 || rep2.ClipboardAlreadyEncrypted != 1 || !rep2.IndexEncrypted {
		t.Fatalf("unexpected migration report 2: %+v", rep2)
	}

	// Verify encrypted Indexer search and LoadTranscriptWithCodec work.
	encIdx := NewIndexerWithCodec(sessionsRoot, codec)
	list, err := encIdx.Refresh()
	if err != nil || len(list) != 1 {
		t.Fatalf("encIdx Refresh: len=%d err=%v", len(list), err)
	}
	hits := encIdx.Search("legacy prompt", 5)
	if len(hits) != 1 || hits[0].SessionID != "ses_legacy" {
		t.Fatalf("encIdx Search failed: %+v", hits)
	}

	st, _, err := LoadTranscriptWithCodec(evPath, codec)
	if err != nil {
		t.Fatalf("LoadTranscriptWithCodec: %v", err)
	}
	if st.TurnCount != 1 || len(st.Items) < 2 {
		t.Fatalf("unexpected decrypted transcript state: %+v", st)
	}
}
