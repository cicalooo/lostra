package tui

import (
	"context"
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"lostra/internal/config"
	"lostra/internal/engine"
)

var (
	vramReservePresets   = []int{832, 1024, 1536, 2048, 3072, 4096, 6144}
	vramMaxBudgetPresets = []int{0, 16384, 18432, 20480, 22528, 23450}
	ramReservePresets    = []int{4096, 8192, 12288, 14126, 16384, 20480}
	systemdMemPresets    = []float64{0, 40, 45, 48.9, 50, 52, 56}
	maxContextPresets    = []int{32768, 65536, 98304, 131072}
	kvResidentPresets    = []int{8192, 16384, 32768}
	specWindowPresets    = []int{0, 2, 4, 6}
	poolWorkerPresets    = []int{8, 12, 15, 20}
)

// VRAMModalState drives the Ctrl+V / /vram interactive VRAM & RAM headroom
// controller and live handshake preview.
type VRAMModalState struct {
	Open        bool
	ActiveRow   int // 0..7
	Limits      config.ResourceLimitsConfig
	GPU         engine.GPUInfo
	RAM         engine.RAMInfo
	Preview     engine.HandshakePlan
	ModelDir    string
}

// OpenWith initializes the modal with current hardware stats and limits.
func (v *VRAMModalState) OpenWith(gpu engine.GPUInfo, ram engine.RAMInfo, limits config.ResourceLimitsConfig, modelDir string) {
	v.Open = true
	v.ActiveRow = 0
	v.GPU = gpu
	v.RAM = ram
	v.Limits = limits
	v.ModelDir = modelDir
	v.RecomputePreview()
}

// RecomputePreview evaluates PreSpawnHandshake against the modal's live GPU/RAM
// snapshot and edited Limits.
func (v *VRAMModalState) RecomputePreview() {
	prober := staticProber{gpu: v.GPU, ram: v.RAM}
	plan, _ := engine.PreSpawnHandshake(context.Background(), prober, v.Limits, engine.ModelBundle{RootDir: v.ModelDir})
	v.Preview = plan
}

// MoveRow moves focus up/down across the 8 user-inducted limit fields.
func (v *VRAMModalState) MoveRow(delta int) {
	v.ActiveRow = (v.ActiveRow + delta + 8) % 8
}

// Adjust cycles the active parameter left (-1) or right (+1) through presets.
func (v *VRAMModalState) Adjust(delta int) {
	switch v.ActiveRow {
	case 0:
		v.Limits.VRAMReserveMiB = cyclePreset(v.Limits.VRAMReserveMiB, vramReservePresets, delta)
	case 1:
		v.Limits.VRAMMaxBudgetMiB = cyclePreset(v.Limits.EffectiveVRAMMaxBudgetMiB(), vramMaxBudgetPresets, delta)
		v.Limits.VRAMMaxBudgetGB = 0
	case 2:
		v.Limits.RAMReserveMiB = cyclePreset(v.Limits.RAMReserveMiB, ramReservePresets, delta)
	case 3:
		v.Limits.SystemdMemoryMaxGiB = cycleFloatPreset(v.Limits.SystemdMemoryMaxGiB, systemdMemPresets, delta)
	case 4:
		v.Limits.MaxContext = cyclePreset(v.Limits.MaxContext, maxContextPresets, delta)
	case 5:
		v.Limits.KVResident = cyclePreset(v.Limits.KVResident, kvResidentPresets, delta)
	case 6:
		v.Limits.SpecWindow = cyclePreset(v.Limits.SpecWindow, specWindowPresets, delta)
	case 7:
		v.Limits.PoolWorkers = cyclePreset(v.Limits.PoolWorkers, poolWorkerPresets, delta)
	}
	v.RecomputePreview()
}

// Render formats the VRAM Handshake & Headroom Limits overlay.
func (v VRAMModalState) Render(width int, theme Theme) string {
	boxWidth := max(42, width)
	title := lipgloss.NewStyle().Bold(true).Foreground(theme.AccentPrimary).
		Render("VRAM & RAM Handshake Limits [Ctrl+V]  (↑/↓ field  ←/→ adjust  Enter apply+restart  s save  Esc close)")

	gpuLine := "GPU: nvidia-smi unavailable"
	if v.GPU.Available {
		gpuLine = fmt.Sprintf("GPU: %s  │  Total %d MiB  │  Used %d MiB  │  Free %d MiB",
			v.GPU.Name, v.GPU.TotalMiB, v.GPU.UsedMiB, v.GPU.FreeMiB)
	}
	ramLine := fmt.Sprintf("Host RAM: Total %.1f GiB  │  Available %.1f GiB",
		float64(v.RAM.TotalMiB)/1024.0, float64(v.RAM.AvailableMiB)/1024.0)

	budgetStr := "auto"
	if effBudget := v.Limits.EffectiveVRAMMaxBudgetMiB(); effBudget > 0 {
		if v.Limits.VRAMMaxBudgetGB > 0 {
			budgetStr = fmt.Sprintf("%.1f GB (%d MiB)", v.Limits.VRAMMaxBudgetGB, effBudget)
		} else {
			budgetStr = fmt.Sprintf("%d MiB (%.1f GB)", effBudget, float64(effBudget)/1024.0)
		}
	}
	sdStr := "off"
	if v.Limits.SystemdMemoryMaxGiB > 0 {
		sdStr = fmt.Sprintf("%g GiB", v.Limits.SystemdMemoryMaxGiB)
	}

	rows := []struct {
		label string
		val   string
	}{
		{"VRAM Reserve (--vram-reserve-mib)", fmt.Sprintf("%d MiB", v.Limits.VRAMReserveMiB)},
		{"VRAM Max Budget", budgetStr},
		{"Host RAM Reserve", fmt.Sprintf("%d MiB", v.Limits.RAMReserveMiB)},
		{"Systemd MemoryMax", sdStr},
		{"Max Context (--max-context)", fmt.Sprintf("%d", v.Limits.MaxContext)},
		{"KV Resident (--kv-resident)", fmt.Sprintf("%d", v.Limits.KVResident)},
		{"Speculative Window (--spec)", fmt.Sprintf("%d", v.Limits.SpecWindow)},
		{"CPU Pool Workers", fmt.Sprintf("%d", v.Limits.PoolWorkers)},
	}

	var renderedRows []string
	for i, r := range rows {
		prefix := "  "
		st := lipgloss.NewStyle().Foreground(theme.TextMuted)
		if i == v.ActiveRow {
			prefix = "▸ "
			st = lipgloss.NewStyle().Foreground(theme.AccentExplore).Bold(true)
		}
		renderedRows = append(renderedRows, st.Render(fmt.Sprintf("%s%-34s %s", prefix, r.label+":", r.val)))
	}

	previewLine := lipgloss.NewStyle().Foreground(theme.StatusOK).
		Render(fmt.Sprintf("Handshake: ✓ Safe (effective reserve %d MiB, kv_resident %d, spec %d)",
			v.Preview.EffectiveLimits.VRAMReserveMiB, v.Preview.EffectiveLimits.KVResident, v.Preview.EffectiveLimits.SpecWindow))
	if !v.Preview.Safe {
		previewLine = lipgloss.NewStyle().Foreground(theme.StatusErr).Bold(true).
			Render("Handshake: ✗ Blocked — " + v.Preview.BlockReason)
	} else if len(v.Preview.Adjustments) > 0 {
		previewLine = lipgloss.NewStyle().Foreground(theme.StatusWarn).
			Render("Handshake: ▲ " + strings.Join(v.Preview.Adjustments, "; "))
	}

	lines := []string{
		title,
		lipgloss.NewStyle().Foreground(theme.TextPrimary).Render(gpuLine),
		lipgloss.NewStyle().Foreground(theme.TextMuted).Render(ramLine),
	}
	lines = append(lines, renderedRows...)
	lines = append(lines, previewLine)

	return theme.RenderCard(theme.AccentExplore, boxWidth, strings.Join(lines, "\n"))
}

type staticProber struct {
	gpu engine.GPUInfo
	ram engine.RAMInfo
}

func (s staticProber) ProbeGPU(context.Context) (engine.GPUInfo, error) {
	if !s.gpu.Available {
		return s.gpu, fmt.Errorf("unavailable")
	}
	return s.gpu, nil
}

func (s staticProber) ProbeRAM(context.Context) (engine.RAMInfo, error) {
	return s.ram, nil
}

func cyclePreset(cur int, presets []int, delta int) int {
	if len(presets) == 0 {
		return cur
	}
	idx := 0
	bestDist := 1 << 30
	for i, p := range presets {
		d := cur - p
		if d < 0 {
			d = -d
		}
		if d < bestDist {
			bestDist = d
			idx = i
		}
	}
	next := (idx + delta + len(presets)) % len(presets)
	return presets[next]
}

func cycleFloatPreset(cur float64, presets []float64, delta int) float64 {
	if len(presets) == 0 {
		return cur
	}
	idx := 0
	bestDist := 1e18
	for i, p := range presets {
		d := cur - p
		if d < 0 {
			d = -d
		}
		if d < bestDist {
			bestDist = d
			idx = i
		}
	}
	next := (idx + delta + len(presets)) % len(presets)
	return presets[next]
}
