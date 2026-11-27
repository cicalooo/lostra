package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"lostra/internal/config"
	"lostra/internal/engine"
	"lostra/internal/state"
)

func TestVRAMModalAndSlashPalette(t *testing.T) {
	var modal VRAMModalState
	gpu := engine.GPUInfo{Available: true, Name: "RTX 3090", TotalMiB: 24576, UsedMiB: 1500, FreeMiB: 23076}
	ram := engine.RAMInfo{TotalMiB: 65536, AvailableMiB: 48000}
	modal.OpenWith(gpu, ram, config.DefaultResourceLimits(), "")

	startReserve := modal.Limits.VRAMReserveMiB
	modal.Adjust(1)
	if modal.Limits.VRAMReserveMiB == startReserve {
		t.Fatalf("expected Adjust(1) on row 0 to step VRAMReserveMiB")
	}
	rendered := modal.Render(100, DefaultDarkTheme())
	if !strings.Contains(rendered, "RTX 3090") || !strings.Contains(rendered, "VRAM Reserve") {
		t.Fatalf("unexpected VRAM modal render:\n%s", rendered)
	}

	matches := MatchSlashCommands("/vr")
	if len(matches) == 0 || matches[0].Name != "/vram" {
		t.Fatalf("expected /vram match for '/vr', got %+v", matches)
	}

	st := state.NewSessionState()
	st.Items = append(st.Items, state.TranscriptItem{
		Kind: state.ItemAssistant,
		Text: "Try this:\n```go\nfmt.Println(\"hi\")\n```",
	})
	if got := ExtractLastCopyableText(st); got != "fmt.Println(\"hi\")" {
		t.Fatalf("expected fenced code extraction, got %q", got)
	}

	cfg := config.DefaultConfig()
	m := NewModel(cfg, st, nil, nil, nil)
	next, _ := m.Update(tea.KeyPressMsg{Code: 'v', Mod: tea.ModCtrl})
	nm := next.(Model)
	if !nm.vramModal.Open {
		t.Fatalf("expected Ctrl+V to open VRAM modal")
	}
}
