package engine

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"lostra/internal/config"
)

const (
	// Minimum free VRAM after load before strata verify windows hit #2065 paging.
	criticalPagingVRAMMiB = 512
	// Minimum free VRAM needed to launch a managed GPU model safely.
	minLaunchVRAMMiB = 4096
	// Minimum free VRAM required before starting any new generation turn.
	minTurnVRAMMiB = 384
)

// GPUProcess describes an active process holding GPU memory.
type GPUProcess struct {
	PID     int    `json:"pid"`
	Name    string `json:"name"`
	UsedMiB int    `json:"used_mib"`
}

// GPUInfo summarizes detected NVIDIA GPU VRAM availability.
type GPUInfo struct {
	Available bool         `json:"available"`
	Index     int          `json:"index"`
	Name      string       `json:"name"`
	TotalMiB  int          `json:"total_mib"`
	UsedMiB   int          `json:"used_mib"`
	FreeMiB   int          `json:"free_mib"`
	Processes []GPUProcess `json:"processes,omitempty"`
}

// RAMInfo summarizes Linux host memory from /proc/meminfo.
type RAMInfo struct {
	TotalMiB     int `json:"total_mib"`
	AvailableMiB int `json:"available_mib"`
	SwapFreeMiB  int `json:"swap_free_mib"`
}

// HardwareProber abstracts nvidia-smi and /proc/meminfo queries for testing.
type HardwareProber interface {
	ProbeGPU(ctx context.Context) (GPUInfo, error)
	ProbeRAM(ctx context.Context) (RAMInfo, error)
}

// DefaultProber queries real nvidia-smi and /proc/meminfo on Linux.
type DefaultProber struct{}

// ProbeGPU runs nvidia-smi to read GPU VRAM totals and competing compute apps.
func (DefaultProber) ProbeGPU(ctx context.Context) (GPUInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	qCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(qCtx, "nvidia-smi",
		"--query-gpu=index,name,memory.total,memory.used,memory.free",
		"--format=csv,noheader,nounits")
	out, err := cmd.Output()
	if err != nil {
		return GPUInfo{Available: false}, fmt.Errorf("engine: nvidia-smi probe: %w", err)
	}

	var info GPUInfo
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Split(line, ",")
		if len(fields) < 5 {
			continue
		}
		idx, _ := strconv.Atoi(strings.TrimSpace(fields[0]))
		tot, _ := strconv.Atoi(strings.TrimSpace(fields[2]))
		used, _ := strconv.Atoi(strings.TrimSpace(fields[3]))
		free, _ := strconv.Atoi(strings.TrimSpace(fields[4]))
		info = GPUInfo{
			Available: true,
			Index:     idx,
			Name:      strings.TrimSpace(fields[1]),
			TotalMiB:  tot,
			UsedMiB:   used,
			FreeMiB:   free,
		}
		break
	}

	appCmd := exec.CommandContext(qCtx, "nvidia-smi",
		"--query-compute-apps=pid,process_name,used_memory",
		"--format=csv,noheader,nounits")
	if appOut, aErr := appCmd.Output(); aErr == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(appOut)), "\n") {
			fields := strings.Split(line, ",")
			if len(fields) < 3 {
				continue
			}
			pid, _ := strconv.Atoi(strings.TrimSpace(fields[0]))
			used, _ := strconv.Atoi(strings.TrimSpace(fields[2]))
			if pid > 0 {
				info.Processes = append(info.Processes, GPUProcess{
					PID:     pid,
					Name:    strings.TrimSpace(fields[1]),
					UsedMiB: used,
				})
			}
		}
	}
	return info, nil
}

// ProbeRAM parses /proc/meminfo for host memory headroom.
func (DefaultProber) ProbeRAM(_ context.Context) (RAMInfo, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return RAMInfo{}, fmt.Errorf("engine: read /proc/meminfo: %w", err)
	}
	defer f.Close()

	var ram RAMInfo
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, _ := strconv.Atoi(fields[1])
		mib := kb / 1024
		switch fields[0] {
		case "MemTotal:":
			ram.TotalMiB = mib
		case "MemAvailable:":
			ram.AvailableMiB = mib
		case "SwapFree:":
			ram.SwapFreeMiB = mib
		}
	}
	return ram, sc.Err()
}

// HandshakePlan records the pre-spawn VRAM/RAM negotiation outcome and any
// automatic headroom adjustments applied to prevent OOM.
type HandshakePlan struct {
	GPU             GPUInfo                     `json:"gpu"`
	RAM             RAMInfo                     `json:"ram"`
	EffectiveLimits config.ResourceLimitsConfig `json:"effective_limits"`
	Adjustments     []string                    `json:"adjustments,omitempty"`
	Warnings        []string                    `json:"warnings,omitempty"`
	Safe            bool                        `json:"safe"`
	BlockReason     string                      `json:"block_reason,omitempty"`
}

// InsufficientHeadroomError is returned when launching would violate the hard
// VRAM or Host RAM OOM safety floor.
type InsufficientHeadroomError struct {
	Plan HandshakePlan
}

func (e *InsufficientHeadroomError) Error() string {
	return fmt.Sprintf("engine VRAM/RAM handshake blocked launch: %s", e.Plan.BlockReason)
}

// PreSpawnHandshake inspects live GPU VRAM and host RAM against the user's
// inducted ResourceLimitsConfig and negotiates safe launch flags to avoid OOM.
func PreSpawnHandshake(ctx context.Context, prober HardwareProber, limits config.ResourceLimitsConfig, bundle ModelBundle) (HandshakePlan, error) {
	if prober == nil {
		prober = DefaultProber{}
	}
	if err := config.ValidateResourceLimits(limits); err != nil {
		return HandshakePlan{}, err
	}

	gpu, gpuErr := prober.ProbeGPU(ctx)
	ram, ramErr := prober.ProbeRAM(ctx)

	plan := HandshakePlan{
		GPU:             gpu,
		RAM:             ram,
		EffectiveLimits: limits,
		Safe:            true,
	}

	if gpuErr != nil || !gpu.Available {
		plan.Warnings = append(plan.Warnings, "nvidia-smi unavailable; skipping GPU VRAM probe")
	} else {
		// Enforce user-inducted VRAMMaxBudgetMiB / VRAMMaxBudgetGB by translating it into an
		// equivalent --vram-reserve-mib floor so strata never exceeds the cap.
		maxBudgetMiB := limits.EffectiveVRAMMaxBudgetMiB()
		if maxBudgetMiB > 0 && gpu.TotalMiB > 0 {
			budgetReserve := gpu.TotalMiB - maxBudgetMiB + gpu.UsedMiB
			if budgetReserve > plan.EffectiveLimits.VRAMReserveMiB {
				plan.Adjustments = append(plan.Adjustments, fmt.Sprintf(
					"vram_reserve_mib raised %d -> %d MiB to honor vram_max_budget=%d MiB",
					plan.EffectiveLimits.VRAMReserveMiB, budgetReserve, maxBudgetMiB,
				))
				plan.EffectiveLimits.VRAMReserveMiB = budgetReserve
			}
		}

		// Ensure reserve is above the 512 MiB paging danger zone.
		if plan.EffectiveLimits.VRAMReserveMiB < 832 {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf(
				"vram_reserve_mib=%d MiB is below 832 MiB; driver paging may occur during verify windows",
				plan.EffectiveLimits.VRAMReserveMiB,
			))
		}

		// Hard VRAM OOM check.
		if gpu.FreeMiB < minLaunchVRAMMiB {
			plan.Safe = false
			plan.BlockReason = fmt.Sprintf(
				"only %d MiB VRAM free (need >= %d MiB); active GPU processes: %s",
				gpu.FreeMiB, minLaunchVRAMMiB, formatGPUProcs(gpu.Processes),
			)
			return plan, &InsufficientHeadroomError{Plan: plan}
		}

		// Auto-negotiate if competing GPU processes leave tighter VRAM headroom (<18 GiB free).
		if limits.AutoNegotiateHeadroom && gpu.FreeMiB < 18000 {
			if plan.EffectiveLimits.VisionOnGPU {
				plan.EffectiveLimits.VisionOnGPU = false
				plan.Adjustments = append(plan.Adjustments, "moved mmproj vision encoder to CPU to preserve ~1 GiB VRAM")
			}
			if gpu.FreeMiB < 14000 && plan.EffectiveLimits.KVResident > 16384 {
				plan.EffectiveLimits.KVResident = 16384
				plan.Adjustments = append(plan.Adjustments, "stepped down kv_resident 32768 -> 16384 due to competing VRAM usage")
			}
			if gpu.FreeMiB < 10000 && plan.EffectiveLimits.KVResident > 8192 {
				plan.EffectiveLimits.KVResident = 8192
				plan.Adjustments = append(plan.Adjustments, "stepped down kv_resident -> 8192 due to low free VRAM")
			}
			if gpu.FreeMiB < 12000 && plan.EffectiveLimits.SpecWindow > 2 {
				plan.EffectiveLimits.SpecWindow = 2
				plan.Adjustments = append(plan.Adjustments, "reduced speculative window -> 2 to save verify buffer VRAM")
			}
		}
	}

	if ramErr == nil && ram.TotalMiB > 0 {
		// Estimate host RAM required by spilled MoE experts (~26-38 GiB for 47 GiB Shard 1).
		estimatedHostExpertMiB := 0
		if bundle.Shard1Bytes > 20*1024*1024*1024 {
			estimatedHostExpertMiB = 26000
		}
		if ram.AvailableMiB < limits.RAMReserveMiB {
			plan.Safe = false
			plan.BlockReason = fmt.Sprintf(
				"host RAM available %d MiB is below user ram_reserve_mib=%d MiB",
				ram.AvailableMiB, limits.RAMReserveMiB,
			)
			return plan, &InsufficientHeadroomError{Plan: plan}
		}
		if estimatedHostExpertMiB > 0 && ram.AvailableMiB < estimatedHostExpertMiB+4096 {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf(
				"host RAM available (%d MiB) is tight for spilled host experts + ram_reserve_mib=%d MiB",
				ram.AvailableMiB, limits.RAMReserveMiB,
			))
		}
	}

	return plan, nil
}

// PostLoadHandshake validates actual post-load free VRAM against the user's
// VRAMMinFreeFloorMiB and the 512 MiB paging danger threshold.
func PostLoadHandshake(ctx context.Context, prober HardwareProber, limits config.ResourceLimitsConfig, engineReportedFreeMiB int) (int, []string) {
	freeMiB := engineReportedFreeMiB
	if prober != nil {
		if gpu, err := prober.ProbeGPU(ctx); err == nil && gpu.Available {
			if freeMiB <= 0 || gpu.FreeMiB < freeMiB {
				freeMiB = gpu.FreeMiB
			}
		}
	}

	var warnings []string
	if freeMiB > 0 {
		if freeMiB < criticalPagingVRAMMiB {
			warnings = append(warnings, fmt.Sprintf(
				"CRITICAL VRAM headroom: %d MiB free (<%d MiB); increase vram_reserve_mib (Ctrl+V)",
				freeMiB, criticalPagingVRAMMiB,
			))
		} else if freeMiB < limits.VRAMMinFreeFloorMiB {
			warnings = append(warnings, fmt.Sprintf(
				"VRAM headroom %d MiB is below user floor %d MiB; consider raising vram_reserve_mib (Ctrl+V)",
				freeMiB, limits.VRAMMinFreeFloorMiB,
			))
		}
	}
	return freeMiB, warnings
}

// PreTurnHandshake verifies live free VRAM before submitting an inference turn.
func PreTurnHandshake(ctx context.Context, prober HardwareProber, limits config.ResourceLimitsConfig) (GPUInfo, error) {
	if prober == nil {
		prober = DefaultProber{}
	}
	gpu, err := prober.ProbeGPU(ctx)
	if err != nil || !gpu.Available {
		return gpu, nil
	}
	if gpu.FreeMiB < minTurnVRAMMiB {
		return gpu, fmt.Errorf(
			"pre-turn VRAM handshake failed: %d MiB free (< %d MiB needed for verify buffers); GPU apps: %s",
			gpu.FreeMiB, minTurnVRAMMiB, formatGPUProcs(gpu.Processes),
		)
	}
	_ = limits
	return gpu, nil
}

func formatGPUProcs(procs []GPUProcess) string {
	if len(procs) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(procs))
	for _, p := range procs {
		parts = append(parts, fmt.Sprintf("%s(pid=%d, %dMiB)", p.Name, p.PID, p.UsedMiB))
	}
	return strings.Join(parts, ", ")
}
