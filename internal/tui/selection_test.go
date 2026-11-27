package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/config"
	"lostra/internal/state"
)

func newSelectionTestModel(items ...state.TranscriptItem) (Model, *[]string) {
	cfg := config.DefaultConfig()
	st := state.NewSessionState()
	st.Items = items
	m := NewModel(cfg, st, nil, nil, nil)
	var copied []string
	m.copyClipboard = func(s string) error {
		copied = append(copied, s)
		return nil
	}
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 96, Height: 24})
	m = updated.(Model)
	m.copyClipboard = func(s string) error {
		copied = append(copied, s)
		return nil
	}
	return m, &copied
}

func TestMouseDragHighlightAndCtrlShiftCCopy(t *testing.T) {
	m, copied := newSelectionTestModel(
		state.TranscriptItem{
			ID:   "usr_1",
			Kind: state.ItemUser,
			Text: "hello world from lostra",
			Done: true,
		},
		state.TranscriptItem{
			ID:   "ast_1",
			Kind: state.ItemAssistant,
			Text: "alpha beta gamma\nsecond line value",
			Done: true,
		},
	)

	vis := viewportVisualLines(m.viewport.GetContent(), m.viewport.Width(), m.viewport.SoftWrap)
	targetY := -1
	targetX := -1
	for i, line := range vis {
		plain := ansi.Strip(line)
		if idx := strings.Index(plain, "beta gamma"); idx >= 0 {
			targetY = i - m.viewport.YOffset()
			targetX = idx
			break
		}
	}
	if targetY < 0 || targetX < 0 {
		t.Fatalf("failed to locate target phrase in viewport lines: %q", m.viewport.GetContent())
	}

	// Click, drag across "beta gamma", release.
	updated, _ := m.Update(tea.MouseClickMsg{X: targetX, Y: targetY, Button: tea.MouseLeft})
	m = updated.(Model)
	updated, _ = m.Update(tea.MouseMotionMsg{X: targetX + len("beta gamma") - 1, Y: targetY, Button: tea.MouseLeft})
	m = updated.(Model)

	if !m.selection.HasSelection() {
		t.Fatal("expected active selection during drag")
	}
	if !strings.Contains(m.View().Content, "\x1b[") {
		t.Fatal("expected ANSI highlight sequence in rendered view")
	}

	updated, cmd := m.Update(tea.MouseReleaseMsg{X: targetX + len("beta gamma") - 1, Y: targetY, Button: tea.MouseLeft})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected copy command on mouse release")
	}
	if len(*copied) == 0 || (*copied)[0] != "beta gamma" {
		// Execute batch/sync cmds from cmd if needed.
		_ = cmd()
	}

	// Explicitly invoke Ctrl+Shift+C while selection remains highlighted.
	*copied = nil
	updated, cmd = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl | tea.ModShift})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected copy cmd on Ctrl+Shift+C")
	}
	if got := m.selectedText(); got != "beta gamma" {
		t.Fatalf("selectedText = %q, want %q", got, "beta gamma")
	}
	// Run the returned tea.BatchMsg to trigger the writer callback.
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, sub := range batch {
			if sub != nil {
				sub()
			}
		}
	}
	if len(*copied) != 1 || (*copied)[0] != "beta gamma" {
		t.Fatalf("Ctrl+Shift+C copied = %v, want [beta gamma]", *copied)
	}
}

func TestReverseDragAndCardBorderStripping(t *testing.T) {
	m, _ := newSelectionTestModel(
		state.TranscriptItem{
			ID:   "usr_1",
			Kind: state.ItemUser,
			Text: "first user line\nsecond user line",
			Done: true,
		},
	)

	vis := viewportVisualLines(m.viewport.GetContent(), m.viewport.Width(), m.viewport.SoftWrap)
	firstLine, secondLine := -1, -1
	for i, line := range vis {
		plain := ansi.Strip(line)
		if strings.Contains(plain, "first user line") {
			firstLine = i
		}
		if strings.Contains(plain, "second user line") {
			secondLine = i
		}
	}
	if firstLine < 0 || secondLine < 0 {
		t.Fatalf("could not locate user card lines in %v", vis)
	}

	// Drag backwards from end of second line up to start of first line (including ┃ border).
	m.selection = TextSelection{
		Pane:       selectionPaneMain,
		Active:     true,
		AnchorLine: secondLine,
		AnchorCol:  25,
		EndLine:    firstLine,
		EndCol:     0,
	}
	got := m.selectedText()
	want := "first user line\nsecond user line"
	if got != want {
		t.Fatalf("reverse drag extracted %q, want %q", got, want)
	}
}

func TestDoubleAndTripleClickAndCtrlCFallback(t *testing.T) {
	m, copied := newSelectionTestModel(
		state.TranscriptItem{
			ID:   "ast_1",
			Kind: state.ItemAssistant,
			Text: "inspect internal/tui/app.go carefully",
			Done: true,
		},
	)

	vis := viewportVisualLines(m.viewport.GetContent(), m.viewport.Width(), m.viewport.SoftWrap)
	targetY, targetX := -1, -1
	for i, line := range vis {
		plain := ansi.Strip(line)
		if idx := strings.Index(plain, "internal/tui/app.go"); idx >= 0 {
			targetY = i - m.viewport.YOffset()
			targetX = idx + 3
			break
		}
	}
	if targetY < 0 {
		t.Fatal("target line not found")
	}

	// 1st click, release, 2nd click -> word selection.
	updated, _ := m.Update(tea.MouseClickMsg{X: targetX, Y: targetY, Button: tea.MouseLeft})
	m = updated.(Model)
	updated, _ = m.Update(tea.MouseReleaseMsg{X: targetX, Y: targetY, Button: tea.MouseLeft})
	m = updated.(Model)
	updated, _ = m.Update(tea.MouseClickMsg{X: targetX, Y: targetY, Button: tea.MouseLeft})
	m = updated.(Model)
	if got := m.selectedText(); got != "internal/tui/app.go" {
		t.Fatalf("double-click selected %q, want internal/tui/app.go", got)
	}

	// 3rd click -> full trimmed line.
	updated, _ = m.Update(tea.MouseClickMsg{X: targetX, Y: targetY, Button: tea.MouseLeft})
	m = updated.(Model)
	if got := m.selectedText(); got != "inspect internal/tui/app.go carefully" {
		t.Fatalf("triple-click selected %q", got)
	}

	// Ctrl+C while selection active copies and clears selection instead of quitting.
	*copied = nil
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	m = updated.(Model)
	if m.selection.HasSelection() {
		t.Fatal("expected Ctrl+C with active selection to clear selection")
	}
	if cmd == nil {
		t.Fatal("expected copy cmd on Ctrl+C with selection")
	}
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, sub := range batch {
			if sub != nil {
				if _, isQuit := sub().(tea.QuitMsg); isQuit {
					t.Fatal("Ctrl+C with active selection must not quit")
				}
			}
		}
	}

	// Ctrl+C with no selection quits.
	_, cmd = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("expected quit cmd when no selection active")
	}
	if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
		t.Fatalf("expected tea.QuitMsg when no selection active")
	}
}

func TestCtrlShiftCFallsBackToLastReplyAndEscClearsSelection(t *testing.T) {
	m, copied := newSelectionTestModel(
		state.TranscriptItem{
			ID:   "ast_1",
			Kind: state.ItemAssistant,
			Text: "Here is code:\n```go\nfmt.Println(\"ok\")\n```",
			Done: true,
		},
	)

	// No selection: Ctrl+Shift+C copies last code block.
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl | tea.ModShift})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected fallback copy cmd on Ctrl+Shift+C")
	}
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, sub := range batch {
			if sub != nil {
				sub()
			}
		}
	}
	if len(*copied) != 1 || (*copied)[0] != `fmt.Println("ok")` {
		t.Fatalf("fallback copy = %v, want [fmt.Println(\"ok\")]", *copied)
	}

	// Esc clears active selection.
	m.selection = TextSelection{Pane: selectionPaneMain, Active: true, AnchorLine: 0, AnchorCol: 0, EndLine: 0, EndCol: 3}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = updated.(Model)
	if m.selection.HasSelection() {
		t.Fatal("expected Esc to clear active selection")
	}
}

func TestDrawerSelectionAndMouseToggle(t *testing.T) {
	m, _ := newSelectionTestModel(
		state.TranscriptItem{
			ID:   "ast_1",
			Kind: state.ItemAssistant,
			Text: "main body",
			Done: true,
		},
	)
	m.drawerOpen = true
	m.layout()
	m.syncViewport()

	drawerX := m.mainColumnWidth() + 2
	updated, _ := m.Update(tea.MouseClickMsg{X: drawerX, Y: 2, Button: tea.MouseLeft})
	m = updated.(Model)
	updated, _ = m.Update(tea.MouseMotionMsg{X: drawerX + 6, Y: 2, Button: tea.MouseLeft})
	m = updated.(Model)
	if m.selection.Pane != selectionPaneDrawer || !m.selection.HasSelection() {
		t.Fatalf("expected drawer selection, got %+v", m.selection)
	}
	if txt := m.selectedText(); txt == "" {
		t.Fatal("expected non-empty drawer selectedText")
	}

	// F2 toggles MouseMode off and back on.
	if m.View().MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("expected MouseModeCellMotion initially")
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyF2})
	m = updated.(Model)
	if m.View().MouseMode != tea.MouseModeNone || m.selection.HasSelection() {
		t.Fatalf("expected MouseModeNone and cleared selection after F2")
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "select-mode") {
		t.Fatal("expected select-mode indicator in status strip")
	}

	// /mouse command toggles mouse capture back on.
	m.setInputText("/mouse")
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.View().MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("expected MouseModeCellMotion after /mouse")
	}
}
