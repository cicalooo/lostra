package tui

import (
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/sessions"
	"lostra/internal/state"
)

func TestCtrlRSessionsFuzzySwitcherAndPreview(t *testing.T) {
	sessionsRoot := t.TempDir()
	sDir := filepath.Join(sessionsRoot, "ses_hist")
	store, err := event.OpenStore(filepath.Join(sDir, "events.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	e1, _ := event.NewEnvelope("ses_hist", "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: "/repo", Role: "plan", Provider: "local-llama", Model: "qwen3", Effort: "high",
	})
	_, _ = store.Append(e1)
	e2, _ := event.NewEnvelope("ses_hist", "trn_1", event.TypeUserMsg, event.UserMsgPayload{
		Text: "Audit checkpoint restore", Role: "plan",
	})
	_, _ = store.Append(e2)
	e3, _ := event.NewEnvelope("ses_hist", "trn_1", event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: "txt_1", Delta: "Checkpoints look solid.",
	})
	_, _ = store.Append(e3)
	_ = store.Close()

	sIdx := sessions.NewIndexer(sessionsRoot)
	m := NewModel(config.DefaultConfig(), state.NewSessionState(), nil, nil, nil)
	m.SetSessionIndexer(sIdx)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 28})
	m = updated.(Model)

	// Ctrl+R opens session switcher with live transcript preview.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	m = updated.(Model)
	if !m.switcher.Open || len(m.switcher.Matches) != 1 {
		t.Fatalf("expected switcher open with 1 session, open=%v matches=%d", m.switcher.Open, len(m.switcher.Matches))
	}

	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Audit checkpoint restore") || !strings.Contains(view, "Checkpoints look solid") {
		t.Fatalf("expected live transcript preview in switcher View, got:\n%s", view)
	}

	// Verify PgDn preview scrolling doesn't panic and maintains clean view.
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	m = updated.(Model)

	// Enter switches active state to selected session.
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.switcher.Open || m.state.SessionID != "ses_hist" {
		t.Fatalf("expected switched session ses_hist, open=%v sid=%s", m.switcher.Open, m.state.SessionID)
	}

	// Verify Ctrl+E toggles hidden empty sessions and Ctrl+D requires double confirmation.
	emptyDir := filepath.Join(sessionsRoot, "ses_empty")
	emptyStore, err := event.OpenStore(filepath.Join(emptyDir, "events.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	es, _ := event.NewEnvelope("ses_empty", "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: "/repo", Role: "build", Provider: "local-llama", Model: "qwen3", Effort: "medium",
	})
	_, _ = emptyStore.Append(es)
	_ = emptyStore.Close()

	// Extra session we can delete via Ctrl+D x2.
	delDir := filepath.Join(sessionsRoot, "ses_del")
	delStore, err := event.OpenStore(filepath.Join(delDir, "events.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	ds1, _ := event.NewEnvelope("ses_del", "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: "/repo", Role: "build", Provider: "local-llama", Model: "qwen3", Effort: "medium",
	})
	_, _ = delStore.Append(ds1)
	ds2, _ := event.NewEnvelope("ses_del", "trn_1", event.TypeUserMsg, event.UserMsgPayload{
		Text: "Disposable task", Role: "build",
	})
	_, _ = delStore.Append(ds2)
	_ = delStore.Close()

	// Re-open switcher with ses_hist active: ses_empty should be hidden (+1 empty).
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	m = updated.(Model)
	if m.switcher.HiddenEmpty != 1 || len(m.switcher.Matches) != 2 {
		t.Fatalf("expected 2 non-empty sessions and HiddenEmpty=1, got matches=%d hidden=%d", len(m.switcher.Matches), m.switcher.HiddenEmpty)
	}

	// Ctrl+E reveals empty session.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl})
	m = updated.(Model)
	if !m.switcher.ShowEmpty || len(m.switcher.Matches) != 3 {
		t.Fatalf("expected ShowEmpty=true and 3 matches, got show=%v matches=%d", m.switcher.ShowEmpty, len(m.switcher.Matches))
	}

	// Highlight ses_del and press Ctrl+D twice to delete it.
	for i, match := range m.switcher.Matches {
		if match.SessionID == "ses_del" {
			m.switcher.SelectedIdx = i
			m.switcher.loadPreview()
			break
		}
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	m = updated.(Model)
	if m.switcher.ConfirmDeleteID != "ses_del" {
		t.Fatalf("expected ConfirmDeleteID=ses_del after first Ctrl+D, got %q", m.switcher.ConfirmDeleteID)
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	m = updated.(Model)
	for _, match := range m.switcher.Matches {
		if match.SessionID == "ses_del" {
			t.Fatalf("expected ses_del to be deleted after second Ctrl+D")
		}
	}
}
