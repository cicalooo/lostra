package tui

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/files"
	"lostra/internal/llm"
	"lostra/internal/runtime"
	"lostra/internal/state"
)

func TestRenderMarkdownAndUnclosedCodeFence(t *testing.T) {
	src := "# Heading\n\nHere is `inline` and **bold**:\n\n```go\nfunc main() {\n\tprintln(\"streaming\")\n"
	out := ansi.Strip(RenderMarkdown(src, 72, DefaultDarkTheme()))
	if !strings.Contains(out, "Heading") || !strings.Contains(out, "inline") || !strings.Contains(out, "func main()") {
		t.Fatalf("unexpected rendered markdown:\n%s", out)
	}
}

func TestThinkingCardRollingViewportCollapseAndToggle(t *testing.T) {
	cfg := config.DefaultConfig()
	b := bus.New()
	defer b.Close()
	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	m := NewModel(cfg, state.NewSessionState(), sub, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	m = updated.(Model)

	ctx := context.Background()
	var lines20 []string
	for i := 1; i <= 20; i++ {
		lines20 = append(lines20, fmt.Sprintf("line%d", i))
	}
	e1, _ := event.NewEnvelope("ses_1", "trn_1", event.TypeThoughtDelta, event.ThoughtDeltaPayload{
		BlockID: "thk_1",
		Delta:   strings.Join(lines20, "\n"),
	})
	c1, _ := b.Publish(ctx, e1)
	updated, _ = m.Update(eventMsg{env: c1})
	m = updated.(Model)
	updated, _ = m.Update(frameTickMsg{})
	m = updated.(Model)

	streamingView := m.viewport.View()
	if strings.Contains(streamingView, "line1\n") || !strings.Contains(streamingView, "line10") || !strings.Contains(streamingView, "line20") {
		t.Fatalf("expected taller %d-line rolling thinking viewport showing tail lines, got:\n%s", streamingThinkingMaxLines, streamingView)
	}

	e2, _ := event.NewEnvelope("ses_1", "trn_1", event.TypeThoughtDone, event.ThoughtDonePayload{
		BlockID:    "thk_1",
		DurationMs: 1200,
		TokenCount: 42,
	})
	c2, _ := b.Publish(ctx, e2)
	updated, _ = m.Update(eventMsg{env: c2})
	m = updated.(Model)
	updated, _ = m.Update(frameTickMsg{})
	m = updated.(Model)

	collapsedView := m.viewport.View()
	if !strings.Contains(collapsedView, "Thought for 1.2s (42 tok)") || strings.Contains(collapsedView, "line20") {
		t.Fatalf("expected collapsed 1-line thinking summary, got:\n%s", collapsedView)
	}

	updated, _ = m.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	m = updated.(Model)
	expandedView := m.viewport.View()
	if !strings.Contains(expandedView, "line1") || !strings.Contains(expandedView, "line20") {
		t.Fatalf("expected Ctrl+T to expand thinking card, got:\n%s", expandedView)
	}
}

func TestCollapsibleToolCardAndPermissionPrompt(t *testing.T) {
	cfg := config.DefaultConfig()
	b := bus.New()
	defer b.Close()
	sub, _ := b.Subscribe()
	defer sub.Close()

	m := NewModel(cfg, state.NewSessionState(), sub, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	m = updated.(Model)

	ctx := context.Background()
	c1, _ := b.Publish(ctx, mustEnv(t, "ses_1", "trn_1", event.TypeToolCall, event.ToolCallPayload{
		CallID: "call_1", Name: "bash",
	}))
	c2, _ := b.Publish(ctx, mustEnv(t, "ses_1", "trn_1", event.TypeToolOutputDelta, event.ToolOutputDeltaPayload{
		CallID: "call_1", Stream: "stdout", Delta: "out1\nout2\nout3\nout4",
	}))
	for _, c := range []event.Envelope{c1, c2} {
		updated, _ = m.Update(eventMsg{env: c})
		m = updated.(Model)
	}
	updated, _ = m.Update(frameTickMsg{})
	m = updated.(Model)

	if strings.Contains(m.viewport.View(), "out1") || !strings.Contains(m.viewport.View(), "out4") {
		t.Fatalf("expected 3-line rolling tool viewport, got:\n%s", m.viewport.View())
	}

	c3, _ := b.Publish(ctx, mustEnv(t, "ses_1", "trn_1", event.TypeToolResult, event.ToolResultPayload{
		CallID: "call_1", Name: "bash", OK: true, Summary: "bash ok: go test", Output: "out1\nout2\nout3\nout4",
	}))
	updated, _ = m.Update(eventMsg{env: c3})
	m = updated.(Model)
	updated, _ = m.Update(frameTickMsg{})
	m = updated.(Model)

	if !strings.Contains(m.viewport.View(), "bash ok: go test") || strings.Contains(m.viewport.View(), "out4") {
		t.Fatalf("expected collapsed 1-line tool summary, got:\n%s", m.viewport.View())
	}

	// Ctrl+O expands tool card.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	m = updated.(Model)
	if !strings.Contains(m.viewport.View(), "out1") || !strings.Contains(m.viewport.View(), "out4") {
		t.Fatalf("expected Ctrl+O to expand tool card, got:\n%s", m.viewport.View())
	}

	// Permission prompt renders and clears on 1-key 'y'.
	permEnv, _ := b.Publish(ctx, mustEnv(t, "ses_1", "trn_1", event.TypePermissionRequest, event.PermissionRequestPayload{
		RequestID: "prm_1", CallID: "call_2", Tool: "bash", Command: "git push",
	}))
	updated, _ = m.Update(eventMsg{env: permEnv})
	m = updated.(Model)
	if !strings.Contains(ansi.Strip(m.View().Content), "Permission Required (bash): git push") {
		t.Fatalf("expected inline permission prompt in View")
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m = updated.(Model)
	if m.state.PendingPermission != nil {
		t.Fatal("expected PendingPermission cleared after pressing 'y'")
	}
}

func TestInlineDiffReviewHunkStepping(t *testing.T) {
	unified := "--- a/f.go\n+++ b/f.go\n@@ -1,3 +1,3 @@\n line1\n-old1\n+new1\n@@ -10,3 +10,3 @@\n line10\n-old2\n+new2"
	dr := NewDiffReviewState(event.FileDiffPayload{
		DiffID:    "dif_1",
		Path:      "f.go",
		Unified:   unified,
		Hunks:     2,
		Additions: 2,
		Deletions: 2,
		Status:    "pending",
	})

	m := NewModel(config.DefaultConfig(), state.NewSessionState(), nil, nil, nil)
	m.diffReview = dr
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	m = updated.(Model)

	if !strings.Contains(ansi.Strip(m.View().Content), "Diff Review: f.go") {
		t.Fatalf("expected diff review header in View")
	}

	// Press 'h' to step hunks, 'y' on hunk 0, 'n' on hunk 1 -> completes partial review.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
	m = updated.(Model)
	if m.diffReview == nil || !m.diffReview.HunkMode {
		t.Fatal("expected HunkMode=true after pressing 'h'")
	}

	updated, _ = m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m = updated.(Model)
	if m.diffReview == nil || m.diffReview.CurrentHunk != 1 {
		t.Fatalf("expected advance to hunk 1, got %+v", m.diffReview)
	}

	updated, _ = m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	m = updated.(Model)
	if m.diffReview != nil {
		t.Fatal("expected diffReview cleared after deciding all hunks")
	}
}

func TestScrollbackAutoFollowPauseAndResume(t *testing.T) {
	cfg := config.DefaultConfig()
	st := state.NewSessionState()
	var lines []string
	for i := 0; i < 60; i++ {
		lines = append(lines, "line item")
	}
	st.Items = append(st.Items, state.TranscriptItem{
		ID:   "txt_long",
		Kind: state.ItemAssistant,
		Text: strings.Join(lines, "\n\n"),
		Done: true,
	})

	m := NewModel(cfg, st, nil, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 18})
	m = updated.(Model)

	if !m.autoFollow {
		t.Fatal("expected autoFollow=true initially")
	}

	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	m = updated.(Model)
	if m.autoFollow {
		t.Fatal("expected autoFollow=false after PgUp")
	}
	if !strings.Contains(m.View().Content, "paused") {
		t.Fatalf("expected paused indicator in status strip")
	}

	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	m = updated.(Model)
	if !m.autoFollow {
		t.Fatal("expected autoFollow=true after End")
	}
}

func TestAtFileFuzzyPickerCompletion(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "internal", "bus"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "internal", "bus", "bus.go"), []byte("package bus"), 0o644)

	idx, err := files.NewIndexer(dir)
	if err != nil {
		t.Fatal(err)
	}

	m := NewModel(config.DefaultConfig(), state.NewSessionState(), nil, nil, idx)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 24})
	m = updated.(Model)

	for _, r := range "@bus" {
		updated, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = updated.(Model)
	}

	if !m.pickerOpen || len(m.pickerMatches) == 0 || m.pickerMatches[0].Path != "internal/bus/bus.go" {
		t.Fatalf("expected @file picker open with bus.go match, open=%v matches=%+v", m.pickerOpen, m.pickerMatches)
	}

	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	m = updated.(Model)
	if m.pickerOpen {
		t.Fatal("expected picker to close after Tab selection")
	}
	if !strings.Contains(m.input.Value(), "@internal/bus/bus.go ") {
		t.Fatalf("expected @internal/bus/bus.go in input, got %q", m.input.Value())
	}
}

func TestNonBlockingRenderDuringDelayedStream(t *testing.T) {
	cfg := config.DefaultConfig()
	b := bus.New()
	defer b.Close()
	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	m := NewModel(cfg, state.NewSessionState(), sub, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = updated.(Model)

	go func() {
		time.Sleep(15 * time.Millisecond)
		env, _ := event.NewEnvelope("ses_async", "trn_1", event.TypeTextDelta, event.TextDeltaPayload{
			BlockID: "txt_1",
			Delta:   "async chunk",
		})
		_, _ = b.Publish(context.Background(), env)
	}()

	start := time.Now()
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
	m = updated.(Model)
	_ = m.View()
	if elapsed := time.Since(start); elapsed > 10*time.Millisecond {
		t.Fatalf("UI Update/View blocked for %v while stream was delayed", elapsed)
	}

	select {
	case env := <-sub.Events():
		updated, _ = m.Update(eventMsg{env: env})
		m = updated.(Model)
		updated, _ = m.Update(frameTickMsg{})
		m = updated.(Model)
		if !strings.Contains(m.viewport.View(), "async chunk") {
			t.Fatalf("expected async chunk in viewport, got:\n%s", m.viewport.View())
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for delayed stream event")
	}
}

func TestTabModesThemesAndSkillPicker(t *testing.T) {
	m := NewModel(config.DefaultConfig(), state.NewSessionState(), nil, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	m = updated.(Model)

	// Default mode has no mode name badge.
	if got := ModeDisplayName(m.activeRole()); got != "" {
		t.Fatalf("expected default mode display name empty, got %q", got)
	}
	strip0 := ansi.Strip(m.renderStatusStrip(110))
	if strings.Contains(strip0, "BUILD") || strings.Contains(strip0, "PLAN") || strings.Contains(strip0, "YEET") {
		t.Fatalf("expected unnamed default mode in status strip, got:\n%s", strip0)
	}

	// Tab 1 -> PLAN
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	m = updated.(Model)
	if m.activeRole() != config.RolePlan || !strings.Contains(ansi.Strip(m.renderStatusStrip(110)), "PLAN") {
		t.Fatalf("expected PLAN after 1st Tab, got role=%s", m.activeRole())
	}

	// Tab 2 -> YEET
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	m = updated.(Model)
	if m.activeRole() != config.RoleYeet || !strings.Contains(ansi.Strip(m.renderStatusStrip(110)), "YEET") {
		t.Fatalf("expected YEET after 2nd Tab, got role=%s", m.activeRole())
	}

	// Tab 3 -> back to unnamed default (RoleBuild)
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	m = updated.(Model)
	if m.activeRole() != config.RoleBuild {
		t.Fatalf("expected default RoleBuild after 3rd Tab, got role=%s", m.activeRole())
	}

	// Theme switching across high-contrast themes.
	if m.theme.Name != "high-contrast" {
		t.Fatalf("expected default theme high-contrast, got %s", m.theme.Name)
	}
	nextTheme := NextTheme(m.theme.Name)
	if nextTheme.Name == m.theme.Name {
		t.Fatalf("expected NextTheme to advance from %s", m.theme.Name)
	}

	// @skill picker matches embedded skill-creator.
	for _, r := range "@skill-c" {
		updated, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = updated.(Model)
	}
	if !m.pickerOpen || len(m.pickerSkills) == 0 || m.pickerSkills[0].Name != "skill-creator" {
		t.Fatalf("expected @skill-c picker to match skill-creator, open=%v skills=%+v", m.pickerOpen, m.pickerSkills)
	}
}

func TestCardsAndInputFillFullWidthWithoutBackgroundDropouts(t *testing.T) {
	const width = 92
	m := NewModel(config.DefaultConfig(), state.NewSessionState(), nil, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 28})
	m = updated.(Model)

	welcome := renderWelcomeCard(m.state, width, m.theme)
	for i, line := range strings.Split(welcome, "\n") {
		if w := ansi.StringWidth(line); w != width {
			t.Fatalf("welcome card line %d width=%d, want %d", i, w, width)
		}
	}

	userCard := renderTranscriptItem(state.TranscriptItem{
		ID:   "usr_1",
		Kind: state.ItemUser,
		Text: "short prompt",
	}, width, false, m.theme)
	for i, line := range strings.Split(userCard, "\n") {
		if w := ansi.StringWidth(line); w != width {
			t.Fatalf("user card line %d width=%d, want %d", i, w, width)
		}
	}

	inputBox := m.renderInputBox(width)
	inputBgSeq := bgSequence(m.theme.InputBg)
	for i, line := range strings.Split(inputBox, "\n") {
		if w := ansi.StringWidth(line); w != width {
			t.Fatalf("input box line %d width=%d, want %d", i, w, width)
		}
		if !strings.Contains(line, inputBgSeq) {
			t.Fatalf("input box line %d missing InputBg sequence %q: %q", i, inputBgSeq, line)
		}
		// Any full reset inside the line (before trailing reset) must immediately restore InputBg.
		if idx := strings.Index(line, "\x1b[m"); idx >= 0 && idx+3 < len(line) {
			rest := line[idx+3:]
			if !strings.HasPrefix(rest, inputBgSeq) && strings.TrimSpace(ansi.Strip(rest)) != "" {
				t.Fatalf("input box line %d reset dropped InputBg before %q", i, rest)
			}
		}
	}

	strip := m.renderStatusStrip(80)
	if lines := strings.Split(strip, "\n"); len(lines) != 1 {
		t.Fatalf("expected single-line status strip at 80 cols, got %d lines:\n%s", len(lines), strip)
	}
}

func TestSlashWrapCommandHistoryAndClipboardImagePreview(t *testing.T) {
	ws := t.TempDir()
	clipDir := filepath.Join(ws, ".lostra", "clipboard")
	if err := os.MkdirAll(clipDir, 0o755); err != nil {
		t.Fatal(err)
	}
	imgPath := filepath.Join(clipDir, "clip-test.png")
	img := image.NewRGBA(image.Rect(0, 0, 120, 60))
	for y := 0; y < 60; y++ {
		for x := 0; x < 120; x++ {
			if x < 60 && y < 30 {
				img.Set(x, y, color.RGBA{R: 255, G: 80, B: 20, A: 255})
			} else if x >= 60 && y >= 30 {
				img.Set(x, y, color.RGBA{R: 20, G: 210, B: 255, A: 255})
			} else {
				img.Set(x, y, color.RGBA{R: 30, G: 40, B: 60, A: 255})
			}
		}
	}
	f, err := os.Create(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	st := state.NewSessionState()
	st.CWD = ws
	m := NewModel(config.DefaultConfig(), st, nil, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(Model)

	// 1. Slash list wraps around and scrolls past item 6.
	updated, _ = m.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	m = updated.(Model)
	if len(m.slashMatches) < 10 {
		t.Fatalf("expected full slash command list, got %d", len(m.slashMatches))
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m = updated.(Model)
	if m.slashIdx != len(m.slashMatches)-1 {
		t.Fatalf("expected slashIdx to wrap to last (%d), got %d", len(m.slashMatches)-1, m.slashIdx)
	}
	palette := ansi.Strip(RenderSlashPalette(m.slashMatches, m.slashIdx, 100, m.theme))
	if !strings.Contains(palette, m.slashMatches[len(m.slashMatches)-1].Name) {
		t.Fatalf("expected scrolled palette to show wrapped last item %q, got:\n%s", m.slashMatches[len(m.slashMatches)-1].Name, palette)
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = updated.(Model)
	if m.slashIdx != 0 {
		t.Fatalf("expected slashIdx to wrap back to 0, got %d", m.slashIdx)
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = updated.(Model)

	// 2. Command history Up/Down navigation with draft preservation.
	m.setInputText("first command")
	m.submitInput(false)
	m.setInputText("second command")
	m.submitInput(false)
	m.setInputText("in-progress draft")

	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m = updated.(Model)
	if m.input.Value() != "second command" {
		t.Fatalf("expected Up 1 -> 'second command', got %q", m.input.Value())
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m = updated.(Model)
	if m.input.Value() != "first command" {
		t.Fatalf("expected Up 2 -> 'first command', got %q", m.input.Value())
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = updated.(Model)
	if m.input.Value() != "second command" {
		t.Fatalf("expected Down 1 -> 'second command', got %q", m.input.Value())
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = updated.(Model)
	if m.input.Value() != "in-progress draft" {
		t.Fatalf("expected Down 2 -> restored draft, got %q", m.input.Value())
	}

	// 3. Staged clipboard image shows file info and high-res sub-cell preview above chat entry.
	m.setInputText("@.lostra/clipboard/clip-test.png describe this")
	if len(m.stagedImages) != 1 {
		t.Fatalf("expected 1 staged image, got %d", len(m.stagedImages))
	}
	if m.stagedImages[0].ThumbCols < previewMinCols || m.stagedImages[0].ThumbCols > previewMaxCols {
		t.Fatalf("unexpected ThumbCols=%d", m.stagedImages[0].ThumbCols)
	}
	view := m.View().Content
	stripped := ansi.Strip(view)
	if !strings.Contains(stripped, "Clipboard Image: clip-test.png") ||
		!strings.Contains(stripped, "120×60 px") ||
		!strings.Contains(stripped, "PNG") ||
		!strings.Contains(view, "\x1b[38;2;") {
		t.Fatalf("expected staged clipboard image info and truecolor sub-cell thumbnail in View, got:\n%s", stripped)
	}
	// Check sextantrune helper covers all 64 masks without out-of-range codepoints.
	for mask := uint8(0); mask < 64; mask++ {
		if r := sextantRune(mask); r == 0 {
			t.Fatalf("invalid sextant rune for mask %d", mask)
		}
	}
}

func TestProfileModalAndContextPill(t *testing.T) {
	ws := t.TempDir()
	pDir := filepath.Join(ws, ".lostra", "profiles")
	if err := os.MkdirAll(pDir, 0o755); err != nil {
		t.Fatal(err)
	}
	err := os.WriteFile(filepath.Join(pDir, "demo.yaml"), []byte(`
name: demo
description: "Demo 22.9 GB VRAM / 48.9 GB RAM"
engine:
  provider: local
  kind: unbiased_strata
  model: local-model
limits:
  vram_reserve_mib: 1126
  vram_min_free_floor_mib: 768
  vram_max_budget_gb: 22.9
  ram_reserve_mib: 14126
  systemd_memory_max_gib: 48.9
  max_context: 131072
  kv_resident: 32768
  kv_type: int8
  spec_window: 4
  pool_workers: 15
generation:
  default_mode: plan
  effort: high
prompts:
  mode: append
  system_prompt: "Check invariants."
  rules:
    - "Run tests"
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	st := state.NewSessionState()
	st.CWD = ws
	st.ContextPills = append(st.ContextPills, event.ContextPill{
		ID: "profile:demo", Kind: "profile", Label: "demo", Tokens: 12, Pinned: true,
	})

	m := NewModel(config.DefaultConfig(), st, nil, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	m = updated.(Model)

	if !strings.Contains(ansi.Strip(m.View().Content), "⚙ demo") {
		t.Fatalf("expected ⚙ profile pill in View")
	}

	// Ctrl+L opens profile modal and selects demo.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl})
	m = updated.(Model)
	if !m.profileModal.Open {
		t.Fatal("expected Ctrl+L to open profile modal")
	}
	modalView := ansi.Strip(m.profileModal.Render(110, m.theme))
	if !strings.Contains(modalView, "YAML Profiles") || !strings.Contains(modalView, "demo") {
		t.Fatalf("unexpected profile modal render:\n%s", modalView)
	}
	// Select demo (advance to it if repo profiles also present) and press Enter.
	for i, prof := range m.profileModal.Profiles {
		if prof.Name == "demo" {
			m.profileModal.SelectedIdx = i
			break
		}
	}
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.profileModal.Open || m.cfg.ActiveProfile != "demo" || m.activeRole() != config.RolePlan {
		t.Fatalf("expected demo profile applied (role=plan), open=%v active=%q role=%s",
			m.profileModal.Open, m.cfg.ActiveProfile, m.activeRole())
	}
}

func mustEnv(t *testing.T, sid, tid string, typ event.Type, payload any) event.Envelope {
	t.Helper()
	env, err := event.NewEnvelope(sid, tid, typ, payload)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestSlashNewClearsContextAndPreservesCWD(t *testing.T) {
	matches := MatchSlashCommands("/new")
	found := false
	for _, c := range matches {
		if c.Name == "/new" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected /new in slash command matches, got %+v", matches)
	}

	cwd := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.MCP = config.MCPConfig{}
	cfg.LSP = config.LSPConfig{}

	// 1. Standalone TUI (rt == nil): /new clears items, pills, history while preserving CWD.
	st := state.NewSessionState()
	st.SessionID = "ses_old"
	st.CWD = cwd
	st.ActiveRole = string(config.RolePlan)
	st.Items = []state.TranscriptItem{
		{ID: "u1", Kind: state.ItemUser, Text: "old question", Done: true, OK: true},
		{ID: "a1", Kind: state.ItemAssistant, Text: "old answer", Done: true, OK: true},
	}
	st.ContextPills = []event.ContextPill{
		{ID: "file:foo.go", Kind: "file", Label: "foo.go", Pinned: true},
	}

	m := NewModel(cfg, st, nil, nil, nil)
	m.cwd = cwd
	m.input.SetValue("/new")
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)

	if m.state.SessionID == "" || m.state.SessionID == "ses_old" {
		t.Fatalf("expected new session ID in standalone mode, got %q", m.state.SessionID)
	}
	if m.cwd != cwd || m.state.CWD != cwd {
		t.Fatalf("expected CWD preserved %q, got m.cwd=%q state.CWD=%q", cwd, m.cwd, m.state.CWD)
	}
	if len(m.state.Items) != 0 || len(m.state.ContextPills) != 0 || len(m.cmdHistory) != 0 {
		t.Fatalf("expected cleared items/pills/history, got items=%d pills=%d hist=%d",
			len(m.state.Items), len(m.state.ContextPills), len(m.cmdHistory))
	}

	// 2. Runtime-backed TUI: /new swaps store, emits session_started, and resets UI via bus.
	oldDir := filepath.Join(cwd, ".lostra", "sessions", "ses_tui_1")
	oldStorePath := filepath.Join(oldDir, "events.ndjson")
	store, err := event.OpenStore(oldStorePath)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New(bus.WithStore(store))
	defer b.Close()
	defer func() { _ = b.CloseStore() }()

	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	startEnv := mustEnv(t, "ses_tui_1", "", event.TypeSessionStarted, event.SessionStartedPayload{
		CWD: cwd, Role: string(config.RoleBuild), Provider: config.DefaultProviderName, Model: "local-model", Effort: "medium",
	})
	committedStart, err := b.Publish(context.Background(), startEnv)
	if err != nil {
		t.Fatal(err)
	}
	rtState := state.NewSessionState()
	_ = rtState.Apply(committedStart)
	_ = rtState.Apply(mustEnv(t, "ses_tui_1", "trn_1", event.TypeUserMsg, event.UserMsgPayload{Text: "prior prompt", Role: "build"}))

	rt := runtime.New(cfg, b, nil, "ses_tui_1", cwd, runtime.WithSessionPaths(oldDir, oldStorePath))
	defer rt.Close()

	m2 := NewModel(cfg, rtState, sub, rt, nil)
	m2.cwd = cwd
	m2.input.SetValue("/new")
	updated2, cmd := m2.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m2 = updated2.(Model)
	if cmd == nil {
		t.Fatal("expected async cmd for runtime-backed /new")
	}
	resMsg := cmd()
	updated2, _ = m2.Update(resMsg)
	m2 = updated2.(Model)

	// Drain bus events delivered during NewSession.
	for {
		select {
		case env := <-sub.Events():
			m2.applyEnvelope(env)
		default:
			goto drained
		}
	}
drained:
	if m2.state.SessionID == "ses_tui_1" || m2.state.SessionID != rt.SessionID() {
		t.Fatalf("expected TUI state synced to new runtime session %q, got %q", rt.SessionID(), m2.state.SessionID)
	}
	if m2.cwd != cwd || m2.state.CWD != cwd {
		t.Fatalf("expected CWD preserved %q, got m2.cwd=%q state.CWD=%q", cwd, m2.cwd, m2.state.CWD)
	}
	if len(m2.state.Items) != 0 {
		t.Fatalf("expected cleared transcript items after /new, got %d", len(m2.state.Items))
	}
}

func TestOMPChecklistMarkdownWelcomeStatusAndDrawerScroll(t *testing.T) {
	// 1. OMP-inspired plan checklist formatting: icons, progress bar, spacing, nested indent.
	md := strings.Join([]string{
		"## Plan",
		"- [x] Inspect event store",
		"- [/] Wire session encryption across TUI and runtime",
		"  - sub-step note",
		"- [ ] Verify drawer scrolling",
		"- [-] Skip legacy option",
		"",
		"1. First ordered item that wraps cleanly",
		"2. Second ordered item",
	}, "\n")
	renderedMD := ansi.Strip(RenderMarkdown(md, 64, DefaultDarkTheme()))
	for _, want := range []string{"Plan Checklist", "1/4", "☑", "◐", "☐", "⊘", "↳ sub-step note", "1. First ordered"} {
		if !strings.Contains(renderedMD, want) {
			t.Fatalf("expected %q in rendered markdown:\n%s", want, renderedMD)
		}
	}
	// Top-level checklist items should be separated by a blank line for readability.
	mdLines := strings.Split(renderedMD, "\n")
	foundSpacer := false
	for i := 1; i < len(mdLines); i++ {
		if strings.TrimSpace(mdLines[i-1]) == "┃" && strings.Contains(mdLines[i], "◐ Wire session encryption") {
			foundSpacer = true
			break
		}
	}
	if !foundSpacer {
		t.Fatalf("expected spacing between top-level checklist items:\n%s", renderedMD)
	}

	// 2. Empty chat active status & exact full-width welcome card.
	const cardW = 86
	st := state.NewSessionState()
	st.SessionID = "ses_status"
	st.CWD = "/tmp/project"
	st.Streaming = true
	st.Telemetry.PrefillTotal = 1000
	st.Telemetry.PrefillProcessed = 450
	st.Errors = append(st.Errors, event.ErrorPayload{Code: "stream_error", Message: "test warning"})
	welcome := renderWelcomeCardWithActivity(st, cardW, DefaultDarkTheme(), ActivityStatus{
		SpinFrame:    2,
		Elapsed:      20 * time.Second,
		IdleDuration: 16 * time.Second,
	})
	strippedWelcome := ansi.Strip(welcome)
	for _, want := range []string{"Prefilling 45%", "Prefill", "450/1000", "No engine updates", "stream_error"} {
		if !strings.Contains(strippedWelcome, want) {
			t.Fatalf("expected %q in active welcome card:\n%s", want, strippedWelcome)
		}
	}
	for i, line := range strings.Split(welcome, "\n") {
		if w := ansi.StringWidth(line); w != cardW {
			t.Fatalf("active welcome card line %d width=%d, want %d", i, w, cardW)
		}
	}

	// 3. Session Drawer layout & scrolling (mouse wheel + Alt+PgDn/PgUp).
	cfg := config.DefaultConfig()
	drawerState := state.NewSessionState()
	drawerState.SessionID = "ses_drawer"
	drawerState.Engine.State = "online"
	drawerState.Engine.VRAMFreeMiB = 12000
	drawerState.Engine.VRAMTotalMiB = 24576
	for i := 0; i < 20; i++ {
		drawerState.Checkpoints = append(drawerState.Checkpoints, state.CheckpointRef{
			CheckpointID: fmt.Sprintf("chk_%d", i),
			BatchLabel:   fmt.Sprintf("edit file_%d.go", i),
		})
	}
	m := NewModel(cfg, drawerState, nil, nil, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 18})
	m = updated.(Model)
	// Open drawer with Ctrl+B.
	updated, _ = m.Update(tea.KeyPressMsg{Code: 'b', Mod: tea.ModCtrl})
	m = updated.(Model)
	if !m.drawerOpen || m.drawerVP.TotalLineCount() <= m.drawerVP.Height() {
		t.Fatalf("expected scrollable drawer open, open=%v total=%d height=%d",
			m.drawerOpen, m.drawerVP.TotalLineCount(), m.drawerVP.Height())
	}

	// Mouse wheel inside drawer column scrolls drawerVP.
	drawerX := m.mainColumnWidth() + 2
	updated, _ = m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown, X: drawerX, Y: 4})
	m = updated.(Model)
	if m.drawerVP.YOffset() == 0 {
		t.Fatalf("expected mouse wheel over drawer to scroll drawerVP, offset=%d", m.drawerVP.YOffset())
	}

	// Alt+PgUp scrolls drawer back up.
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp, Mod: tea.ModAlt})
	m = updated.(Model)
	if m.drawerVP.YOffset() != 0 {
		t.Fatalf("expected Alt+PgUp to scroll drawerVP back to 0, got %d", m.drawerVP.YOffset())
	}
}

type tuiCancelStreamer struct {
	started chan struct{}
}

func (s *tuiCancelStreamer) StreamChat(ctx context.Context, req llm.StreamRequest, b *bus.Bus) (llm.StreamResult, error) {
	if s.started != nil {
		select {
		case s.started <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	env, _ := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeTurnDone, event.TurnDonePayload{FinishReason: "cancelled"})
	_, _ = b.Publish(context.Background(), env)
	return llm.StreamResult{FinishReason: "cancelled"}, context.Canceled
}

func TestEscAndSlashStopInterruptAgent(t *testing.T) {
	cfg := config.DefaultConfig()
	b := bus.New()
	defer b.Close()
	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	cs := &tuiCancelStreamer{started: make(chan struct{}, 2)}
	rt := runtime.New(cfg, b, cs, "ses_esc", t.TempDir())
	defer rt.Close()

	st := state.NewSessionState()
	st.SessionID = "ses_esc"
	m := NewModel(cfg, st, sub, rt, nil)
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(Model)

	// 1. Start a streaming turn and press Esc while streaming.
	if err := rt.SubmitPrompt(context.Background(), "long prompt", nil); err != nil {
		t.Fatal(err)
	}
	<-cs.started
	for !m.state.Streaming {
		select {
		case env := <-sub.Events():
			m.applyEnvelope(env)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for streaming=true")
		}
	}

	// Simulate an intermediate tool_calls turn_done + pending permission prompt.
	m.applyEnvelope(mustEnv(t, "ses_esc", m.state.ActiveTurnID, event.TypeTurnDone, event.TurnDonePayload{FinishReason: "tool_calls"}))
	if !m.state.Streaming {
		t.Fatal("expected Streaming to remain true after intermediate tool_calls")
	}
	m.state.PendingPermission = &event.PermissionRequestPayload{RequestID: "prm_esc", CallID: "call_esc", Tool: "bash", Command: "sleep 10"}

	// Esc should stop the running agent even with PendingPermission open.
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = updated.(Model)
	if m.state.PendingPermission != nil {
		t.Fatal("expected Esc to clear pending permission")
	}
	if !strings.Contains(m.toast, "Stop") {
		t.Fatalf("expected stop toast after Esc, got %q", m.toast)
	}

	// Drain until cancelled turn_done updates TUI state.
	deadline := time.After(3 * time.Second)
	for m.state.Streaming {
		select {
		case env := <-sub.Events():
			m.applyEnvelope(env)
		case <-deadline:
			t.Fatal("timed out waiting for cancelled turn_done in TUI")
		}
	}
	if m.toast != "Agent stopped" {
		t.Fatalf("expected toast %q after cancel event, got %q", "Agent stopped", m.toast)
	}

	// 2. /stop when idle shows informative toast; Esc still closes help overlay first.
	m.input.SetValue("/stop")
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.toast != "No active agent run to stop" {
		t.Fatalf("unexpected /stop idle toast: %q", m.toast)
	}

	m.helpOpen = true
	m.state.Streaming = true // pretend active
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = updated.(Model)
	if m.helpOpen || !m.state.Streaming {
		t.Fatalf("expected first Esc to close help modal before stopping agent (help=%v streaming=%v)", m.helpOpen, m.state.Streaming)
	}
}
