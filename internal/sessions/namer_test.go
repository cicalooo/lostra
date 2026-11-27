package sessions

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"lostra/internal/sessioncrypto"
	"lostra/internal/state"
)

func TestGenerateTitleSingleAndMultiMessageRefinement(t *testing.T) {
	cases := []struct {
		name     string
		inputs   []TitleInput
		wantSub  []string
		notWant  []string
	}{
		{
			name: "strips conversational filler and keeps tech casing",
			inputs: []TitleInput{
				{Role: "user", Text: "Hey can you please fix the stall on full context using flash next with UnbiasedStrata?"},
			},
			wantSub: []string{"Stall", "Full Context", "UnbiasedStrata"},
			notWant: []string{"Hey", "Please", "Can You"},
		},
		{
			name: "shortens HuggingFace URL into model name",
			inputs: []TitleInput{
				{Role: "user", Text: "Download https://huggingface.co/RadixArk/DaisyRose-27B Q4_K_XL profile"},
			},
			wantSub: []string{"DaisyRose-27B", "Q4_K_XL"},
			notWant: []string{"https://"},
		},
		{
			name: "strips pinned file XML blocks and cleans @paths",
			inputs: []TitleInput{
				{Role: "user", Text: "Refactor @internal/runtime/runtime.go compaction trigger\n\n<pinned_file path=\"a.go\">\npackage a\n</pinned_file>"},
			},
			wantSub: []string{"Refactor", "runtime.go", "Compaction"},
			notWant: []string{"pinned_file", "package a"},
		},
		{
			name: "refines vague first prompt using follow-up turn",
			inputs: []TitleInput{
				{Role: "user", Text: "check upstream"},
				{Role: "user", Text: "source uncensored Inkling Mini 2 for UnbiasedStrata"},
			},
			wantSub: []string{"Check Upstream", "Inkling"},
		},
		{
			name: "promotes turn 2 when turn 1 is pure generic filler",
			inputs: []TitleInput{
				{Role: "user", Text: "help please"},
				{Role: "user", Text: "wire NInfer model store and IQ3_S profiles"},
			},
			wantSub: []string{"NInfer", "IQ3_S"},
			notWant: []string{"Help"},
		},
		{
			name: "falls back gracefully when all inputs empty",
			inputs: []TitleInput{
				{Role: "user", Text: "   "},
			},
			wantSub: []string{"Untitled Session"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := GenerateTitle(tc.inputs)
			if utf8.RuneCountInString(got) > maxTitleRunes {
				t.Fatalf("title exceeds %d runes: %q (%d)", maxTitleRunes, got, utf8.RuneCountInString(got))
			}
			for _, w := range tc.wantSub {
				if !strings.Contains(got, w) {
					t.Fatalf("title %q missing expected %q", got, w)
				}
			}
			for _, nw := range tc.notWant {
				if strings.Contains(got, nw) {
					t.Fatalf("title %q should not contain %q", got, nw)
				}
			}
		})
	}

	if !IsWeakTitle("") || !IsWeakTitle("Untitled Session") || !IsWeakTitle("Check Upstream") {
		t.Fatal("expected IsWeakTitle=true for empty/generic/2-word titles")
	}
	if IsWeakTitle("Fix Full Context Stall on UnbiasedStrata") {
		t.Fatal("expected IsWeakTitle=false for descriptive 6-word title")
	}
	if slug := SlugifyTitle("Fix Stall — UnbiasedStrata!"); slug != "fix-stall-unbiasedstrata" {
		t.Fatalf("unexpected slug: %q", slug)
	}
}

func TestNewSessionIDMetaRoundTripAndDelete(t *testing.T) {
	ts := time.Date(2026, 11, 24, 12, 34, 56, 0, time.UTC)
	id1 := NewSessionID(ts)
	id2 := NewSessionID(ts)
	if !strings.HasPrefix(id1, "ses_20261124_123456_") || id1 == id2 {
		t.Fatalf("unexpected generated session IDs: %q vs %q", id1, id2)
	}

	t.Setenv("LOSTRA_SESSION_KEY_FILE", filepath.Join(t.TempDir(), "session.key"))
	t.Setenv("LOSTRA_SESSION_KEY", "")
	codec, _, err := sessioncrypto.LoadOrCreateCodec("")
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	sesDir := filepath.Join(root, id1)
	meta := SessionMeta{
		SessionID:   id1,
		Title:       "Refactor Session Loader",
		TitleSource: "auto",
		CWD:         "/repo",
		Role:        "build",
		Model:       "flash-next",
		CreatedAt:   ts,
		UpdatedAt:   ts.Add(2 * time.Minute),
		TurnCount:   3,
		FirstPrompt: "Improve session saving and preview",
	}
	if err := WriteMeta(sesDir, meta, codec); err != nil {
		t.Fatalf("WriteMeta encrypted: %v", err)
	}
	// Reading without codec must fail; reading with codec must round-trip cleanly.
	if _, err := ReadMeta(sesDir, nil); err == nil {
		t.Fatal("expected encrypted meta.json read without codec to fail")
	}
	got, err := ReadMeta(sesDir, codec)
	if err != nil {
		t.Fatalf("ReadMeta encrypted: %v", err)
	}
	if got.Title != meta.Title || got.Slug != "refactor-session-loader" || got.TurnCount != 3 {
		t.Fatalf("unexpected decoded meta: %+v", got)
	}

	st := state.NewSessionState()
	st.SessionID = id2
	st.Items = []state.TranscriptItem{
		{Kind: state.ItemUser, Text: "check upstream"},
		{Kind: state.ItemUser, Text: "download Inkling Mini 2"},
	}
	st.TurnCount = 2
	derived := BuildMetaFromState(st, ts, ts)
	if !strings.Contains(derived.Title, "Inkling") || derived.TitleSource != "refined" {
		t.Fatalf("expected refined derived meta title, got %+v", derived)
	}

	if err := DeleteSession(root, "../escape"); err == nil {
		t.Fatal("expected DeleteSession to reject path traversal")
	}
	if err := DeleteSession(root, id1); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
}
