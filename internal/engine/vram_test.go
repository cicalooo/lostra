package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"lostra/internal/config"
)

type fakeProber struct {
	gpu    GPUInfo
	gpuErr error
	ram    RAMInfo
	ramErr error
}

func (f fakeProber) ProbeGPU(context.Context) (GPUInfo, error) { return f.gpu, f.gpuErr }
func (f fakeProber) ProbeRAM(context.Context) (RAMInfo, error) { return f.ram, f.ramErr }

func TestPreSpawnHandshakeBlocksGPUOOM(t *testing.T) {
	limits := config.DefaultResourceLimits()
	prober := fakeProber{
		gpu: GPUInfo{
			Available: true,
			Name:      "NVIDIA GeForce RTX 3090",
			TotalMiB:  24576,
			UsedMiB:   22000,
			FreeMiB:   2576,
			Processes: []GPUProcess{{PID: 999, Name: "other-model", UsedMiB: 21500}},
		},
		ram: RAMInfo{TotalMiB: 65536, AvailableMiB: 48000},
	}

	plan, err := PreSpawnHandshake(context.Background(), prober, limits, ModelBundle{})
	if err == nil {
		t.Fatalf("expected InsufficientHeadroomError when only 2576 MiB free, got nil")
	}
	var ihErr *InsufficientHeadroomError
	if !errors.As(err, &ihErr) {
		t.Fatalf("expected InsufficientHeadroomError, got %T: %v", err, err)
	}
	if plan.Safe {
		t.Fatalf("expected Safe=false")
	}
	if !strings.Contains(plan.BlockReason, "other-model") {
		t.Fatalf("expected competing GPU process in BlockReason, got %q", plan.BlockReason)
	}
}

func TestPreSpawnHandshakeAutoNegotiatesAndRespectsMaxBudget(t *testing.T) {
	limits := config.DefaultResourceLimits()
	limits.VRAMMaxBudgetMiB = 18432
	limits.VisionOnGPU = true
	limits.SpecWindow = 4

	prober := fakeProber{
		gpu: GPUInfo{
			Available: true,
			Name:      "NVIDIA GeForce RTX 3090",
			TotalMiB:  24576,
			UsedMiB:   13000,
			FreeMiB:   11576,
		},
		ram: RAMInfo{TotalMiB: 65536, AvailableMiB: 48000},
	}

	plan, err := PreSpawnHandshake(context.Background(), prober, limits, ModelBundle{})
	if err != nil {
		t.Fatalf("PreSpawnHandshake: %v", err)
	}
	if !plan.Safe {
		t.Fatalf("expected Safe=true")
	}
	if plan.EffectiveLimits.VRAMReserveMiB < 19144 {
		t.Fatalf("expected VRAMReserveMiB raised for budget cap, got %d", plan.EffectiveLimits.VRAMReserveMiB)
	}
	if plan.EffectiveLimits.VisionOnGPU {
		t.Fatalf("expected VisionOnGPU stepped down to false when free VRAM < 18000 MiB")
	}
	if plan.EffectiveLimits.KVResident != 16384 {
		t.Fatalf("expected KVResident stepped down to 16384, got %d", plan.EffectiveLimits.KVResident)
	}
	if plan.EffectiveLimits.SpecWindow != 2 {
		t.Fatalf("expected SpecWindow stepped down to 2, got %d", plan.EffectiveLimits.SpecWindow)
	}

	// Fractional GB budget (22.9 GB -> 23450 MiB) on 24 GiB RTX 3090.
	limGB := config.DefaultResourceLimits()
	limGB.VRAMMaxBudgetMiB = 0
	limGB.VRAMMaxBudgetGB = 22.9
	prober2 := fakeProber{
		gpu: GPUInfo{Available: true, Name: "RTX 3090", TotalMiB: 24576, UsedMiB: 500, FreeMiB: 24076},
		ram: RAMInfo{TotalMiB: 65536, AvailableMiB: 50000},
	}
	plan2, err := PreSpawnHandshake(context.Background(), prober2, limGB, ModelBundle{})
	if err != nil {
		t.Fatalf("PreSpawnHandshake 22.9GB: %v", err)
	}
	if plan2.EffectiveLimits.VRAMReserveMiB < 1626 {
		t.Fatalf("expected reserve >= 1626 MiB for 22.9 GB cap + 500 MiB used, got %d", plan2.EffectiveLimits.VRAMReserveMiB)
	}
}

func TestPreSpawnHandshakeBlocksLowHostRAM(t *testing.T) {
	limits := config.DefaultResourceLimits()
	limits.RAMReserveMiB = 8192
	prober := fakeProber{
		gpu: GPUInfo{Available: true, TotalMiB: 24576, FreeMiB: 22000},
		ram: RAMInfo{TotalMiB: 32768, AvailableMiB: 4096},
	}
	_, err := PreSpawnHandshake(context.Background(), prober, limits, ModelBundle{})
	if err == nil {
		t.Fatalf("expected RAM headroom block when AvailableMiB < RAMReserveMiB")
	}
}

func TestPostLoadHandshakeAndPreTurnHandshake(t *testing.T) {
	limits := config.DefaultResourceLimits()
	prober := fakeProber{
		gpu: GPUInfo{Available: true, TotalMiB: 24576, FreeMiB: 435},
		ram: RAMInfo{TotalMiB: 65536, AvailableMiB: 40000},
	}

	freeMiB, warns := PostLoadHandshake(context.Background(), prober, limits, 435)
	if freeMiB != 435 {
		t.Fatalf("expected freeMiB=435, got %d", freeMiB)
	}
	if len(warns) == 0 || !strings.Contains(warns[0], "CRITICAL VRAM headroom") {
		t.Fatalf("expected CRITICAL VRAM warning for 435 MiB, got %v", warns)
	}

	proberLowTurn := fakeProber{
		gpu: GPUInfo{Available: true, TotalMiB: 24576, FreeMiB: 200},
	}
	if _, err := PreTurnHandshake(context.Background(), proberLowTurn, limits); err == nil {
		t.Fatalf("expected PreTurnHandshake failure at 200 MiB free")
	}
}
