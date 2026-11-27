package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeProfileFixture(t *testing.T, dir, filename, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, filename)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestProfilesLoadFractionalLimitsAndSave(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	dir := t.TempDir()
	fullPath := writeProfileFixture(t, dir, "strata-full.yaml", `name: strata-full
description: "UnbiasedStrata full hardware fixture"
engine:
  provider: local-strata
  kind: unbiased_strata
  base_url: http://127.0.0.1:18090/v1
  model: local-strata-model
  model_store_dir: model_store/local-strata
limits:
  vram_reserve_mib: 832
  vram_min_free_floor_mib: 512
  vram_max_budget_gb: 0
  auto_negotiate_headroom: true
  ram_reserve_mib: 4096
  systemd_memory_max_gib: 0
  max_context: 131072
  kv_resident: 32768
  kv_type: int8
  spec_window: 6
  pool_workers: 16
  prompt_cache_slots: 12
`)
	cappedPath := writeProfileFixture(t, dir, "strata-capped.yaml", `name: strata-capped
description: "UnbiasedStrata capped headroom fixture"
engine:
  provider: local-strata
  kind: unbiased_strata
  base_url: http://127.0.0.1:18090/v1
  model: local-strata-model
  model_store_dir: model_store/local-strata
limits:
  vram_reserve_mib: 1126
  vram_min_free_floor_mib: 768
  vram_max_budget_gb: 22.9
  auto_negotiate_headroom: true
  ram_reserve_mib: 14126
  systemd_memory_max_gib: 48.9
  max_context: 131072
  kv_resident: 32768
  kv_type: int8
  spec_window: 4
  pool_workers: 15
  prompt_cache_slots: 12
`)

	pFull, err := LoadProfileFile(fullPath)
	if err != nil {
		t.Fatalf("load strata-full profile: %v", err)
	}
	if pFull.Limits == nil || pFull.Limits.VRAMReserveMiB != 832 || pFull.Limits.SystemdMemoryMaxArg() != "" {
		t.Fatalf("unexpected full-hardware limits: %+v", pFull.Limits)
	}

	pCapped, err := LoadProfileFile(cappedPath)
	if err != nil {
		t.Fatalf("load strata-capped profile: %v", err)
	}
	if pCapped.Limits == nil {
		t.Fatal("expected limits in capped profile")
	}
	if got := pCapped.Limits.EffectiveVRAMMaxBudgetMiB(); got != 23450 {
		t.Fatalf("EffectiveVRAMMaxBudgetMiB() = %d, want 23450", got)
	}
	if got := pCapped.Limits.SystemdMemoryMaxArg(); got != "50074M" {
		t.Fatalf("SystemdMemoryMaxArg() = %q, want 50074M", got)
	}

	cfg := DefaultConfig()
	if err := ApplyProfile(&cfg, pCapped); err != nil {
		t.Fatalf("ApplyProfile: %v", err)
	}
	if cfg.ActiveProfile != "strata-capped" {
		t.Fatalf("ActiveProfile = %q", cfg.ActiveProfile)
	}
	sc := cfg.Providers["local-strata"].Strata
	if sc == nil || sc.Limits.VRAMMaxBudgetMiB != 23450 || sc.Limits.SystemdMemoryMaxGiB != 48.9 {
		t.Fatalf("ApplyProfile did not propagate limits: %+v", sc)
	}

	// SaveProfile round-trip + DiscoverProfiles override precedence.
	ws := t.TempDir()
	wsProfiles := filepath.Join(ws, ".lostra", "profiles")
	custom := SnapshotProfile(cfg, "custom-preset", "Test preset", RolePlan)
	custom.Prompts = ProfilePromptsConfig{
		Mode:         "replace",
		SystemPrompt: "Be concise.",
		Rules:        []string{"Verify with go test."},
	}
	savedPath, err := SaveProfile(wsProfiles, custom)
	if err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}
	if _, err := os.Stat(savedPath); err != nil {
		t.Fatalf("expected saved profile at %s: %v", savedPath, err)
	}

	found, err := FindProfile(ws, "custom-preset")
	if err != nil {
		t.Fatalf("FindProfile: %v", err)
	}
	if found.Prompts.SystemPrompt != "Be concise." || len(found.Prompts.Rules) != 1 {
		t.Fatalf("unexpected round-tripped prompts: %+v", found.Prompts)
	}

	// Empty dir defaults to user config profiles directory (~/.config/lostra/profiles).
	userSaved, err := SaveProfile("", SnapshotProfile(cfg, "user-preset", "User preset", RoleBuild))
	if err != nil {
		t.Fatalf("SaveProfile default user dir: %v", err)
	}
	wantUserPath := filepath.Join(xdg, "lostra", "profiles", "user-preset.yaml")
	if userSaved != wantUserPath {
		t.Fatalf("SaveProfile(\"\") = %q, want %q", userSaved, wantUserPath)
	}
	if _, err := os.Stat(wantUserPath); err != nil {
		t.Fatalf("expected user-saved profile at %s: %v", wantUserPath, err)
	}
}

func TestStrataIK2ProfilesLoadAndApply(t *testing.T) {
	dir := t.TempDir()
	fullPath := writeProfileFixture(t, dir, "ik2-full.yaml", `name: ik2-full
engine:
  provider: ik2-provider
  kind: unbiased_strata
  base_url: http://127.0.0.1:18090/v1
  model: ik2-model
  engine_bin: strata-ik2
  model_store_dir: model_store/ik2-model
  extra_env:
    IK2_KV: fp8
limits:
  vram_reserve_mib: 512
  vram_min_free_floor_mib: 384
  ram_reserve_mib: 4096
  max_context: 196608
  kv_resident: 32768
  kv_type: fp8
  spec_window: 5
  pool_workers: 16
  prompt_cache_slots: 12
`)
	headPath := writeProfileFixture(t, dir, "ik2-headroom.yaml", `name: ik2-headroom
engine:
  provider: ik2-provider
  kind: unbiased_strata
  base_url: http://127.0.0.1:18090/v1
  model: ik2-model
  engine_bin: strata-ik2
  model_store_dir: model_store/ik2-model
limits:
  vram_reserve_mib: 1536
  vram_min_free_floor_mib: 1536
  vram_max_budget_gb: 22.0
  ram_reserve_mib: 16384
  systemd_memory_max_gib: 48
  max_context: 131072
  kv_resident: 131072
  kv_type: fp8
  spec_window: 0
  pool_workers: 12
  prompt_cache_slots: 12
`)

	pFull, err := LoadProfileFile(fullPath)
	if err != nil {
		t.Fatalf("load ik2-full: %v", err)
	}
	cfgFull := DefaultConfig()
	if err := ApplyProfile(&cfgFull, pFull); err != nil {
		t.Fatalf("ApplyProfile full-hardware: %v", err)
	}
	provFull := cfgFull.Providers["ik2-provider"]
	if provFull.Strata == nil || provFull.Strata.Limits.KVType != "fp8" || provFull.Strata.ExtraEnv["IK2_KV"] != "fp8" {
		t.Fatalf("unexpected strata-ik2 full-hardware config: %+v", provFull.Strata)
	}

	pHeadroom, err := LoadProfileFile(headPath)
	if err != nil {
		t.Fatalf("load ik2-headroom: %v", err)
	}
	cfgHeadroom := DefaultConfig()
	if err := ApplyProfile(&cfgHeadroom, pHeadroom); err != nil {
		t.Fatalf("ApplyProfile headroom: %v", err)
	}
	provHead := cfgHeadroom.Providers["ik2-provider"]
	if provHead.Strata == nil || provHead.Strata.Limits.VRAMReserveMiB != 1536 || provHead.Strata.Limits.MaxContext != 131072 || provHead.Strata.Limits.KVResident != 131072 || provHead.Strata.Limits.SpecWindow != 0 || provHead.Strata.Limits.SystemdMemoryMaxGiB != 48 {
		t.Fatalf("unexpected strata-ik2 headroom config: %+v", provHead.Strata)
	}
}

func TestMultiBackendProfilesLoadAndApply(t *testing.T) {
	dir := t.TempDir()
	fullPath := writeProfileFixture(t, dir, "llamacpp-full.yaml", `name: llamacpp-full
engine:
  provider: local-llamacpp
  kind: llama_cpp
  base_url: http://127.0.0.1:18090/v1
  model: local-gguf-model
  engine_bin: llama-server
  model_store_dir: model_store/local-gguf
limits:
  vram_reserve_mib: 832
  vram_min_free_floor_mib: 384
  ram_reserve_mib: 4096
  max_context: 131072
  kv_resident: 131072
  kv_type: q4_0
  spec_window: 3
  pool_workers: 16
  prompt_cache_slots: 4
`)
	headPath := writeProfileFixture(t, dir, "llamacpp-headroom.yaml", `name: llamacpp-headroom
engine:
  provider: local-llamacpp
  kind: llama_cpp
  base_url: http://127.0.0.1:18090/v1
  model: local-gguf-model
  engine_bin: llama-server
  model_store_dir: model_store/local-gguf
limits:
  vram_reserve_mib: 2048
  vram_min_free_floor_mib: 1536
  vram_max_budget_gb: 21.5
  ram_reserve_mib: 16384
  systemd_memory_max_gib: 48
  max_context: 65536
  kv_resident: 65536
  kv_type: q8_0
  spec_window: 0
  pool_workers: 12
  prompt_cache_slots: 4
`)

	pFull, err := LoadProfileFile(fullPath)
	if err != nil {
		t.Fatalf("load llamacpp-full: %v", err)
	}
	cfg := DefaultConfig()
	if err := ApplyProfile(&cfg, pFull); err != nil {
		t.Fatalf("ApplyProfile llama.cpp full: %v", err)
	}
	prov := cfg.Providers["local-llamacpp"]
	if prov.Kind != ProviderLlamaCpp || prov.Strata == nil || prov.Strata.Kind != ProviderLlamaCpp {
		t.Fatalf("unexpected llama.cpp provider: %+v", prov)
	}
	if prov.Strata.Limits.MaxContext != 131072 || prov.Strata.Limits.KVType != "q4_0" || prov.Strata.Limits.SpecWindow != 3 {
		t.Fatalf("unexpected llama.cpp limits: %+v", prov.Strata.Limits)
	}

	pHead, err := LoadProfileFile(headPath)
	if err != nil {
		t.Fatalf("load llamacpp-headroom: %v", err)
	}
	cfgHead := DefaultConfig()
	if err := ApplyProfile(&cfgHead, pHead); err != nil {
		t.Fatalf("ApplyProfile llama.cpp headroom: %v", err)
	}
	provHead := cfgHead.Providers["local-llamacpp"]
	if provHead.Strata == nil || provHead.Strata.Limits.SystemdMemoryMaxGiB != 48 || provHead.Strata.Limits.PoolWorkers != 12 {
		t.Fatalf("unexpected llama.cpp headroom limits: %+v", provHead.Strata)
	}

	// Verify external local_openai and ninfer kinds validate cleanly via ApplyProfile.
	for _, kind := range []ProviderKind{ProviderLocalOpenAI, ProviderNInfer} {
		c := DefaultConfig()
		if err := ApplyProfile(&c, Profile{
			Name: "test-" + string(kind),
			Engine: ProfileEngineConfig{
				Provider: "ext-" + string(kind),
				Kind:     kind,
				BaseURL:  "http://127.0.0.1:5000/v1",
				Model:    "local-model",
			},
			Limits: &ResourceLimitsConfig{
				VRAMReserveMiB:      512,
				VRAMMinFreeFloorMiB: 384,
				RAMReserveMiB:       4096,
				MaxContext:          65536,
				KVResident:          65536,
				KVType:              "rk8v4",
				SpecWindow:          0,
				PoolWorkers:         8,
				PromptCacheSlots:    1,
			},
		}); err != nil {
			t.Fatalf("ApplyProfile(%s): %v", kind, err)
		}
	}
}

func TestNInferProfilesAndStoreAutoDiscovery(t *testing.T) {
	dir := t.TempDir()
	pAutoPath := writeProfileFixture(t, dir, "ninfer-auto.yaml", `name: ninfer-auto
engine:
  provider: ninfer-primary
  kind: ninfer
  base_url: http://127.0.0.1:18090/v1
  model: ninfer-primary-model
  engine_bin: ninfer-serve
  model_store_dir: model_store/ninfer/primary.ninfer
limits:
  vram_reserve_mib: 1024
  vram_min_free_floor_mib: 512
  ram_reserve_mib: 12288
  systemd_memory_max_gib: 48
  max_context: 131072
  kv_resident: 131072
  kv_type: auto
  spec_window: 3
  pool_workers: 12
  prompt_cache_slots: 4
`)
	pSpecPath := writeProfileFixture(t, dir, "ninfer-spec.yaml", `name: ninfer-spec
engine:
  provider: ninfer-spec
  kind: ninfer
  base_url: http://127.0.0.1:18090/v1
  model: ninfer-spec-model
  engine_bin: ninfer-serve
  model_store_dir: model_store/ninfer/spec.ninfer
  extra_engine_args:
    - --spec
    - dflash2
    - --gdn-state-fp16
limits:
  vram_reserve_mib: 1024
  vram_min_free_floor_mib: 512
  ram_reserve_mib: 12288
  systemd_memory_max_gib: 48
  max_context: 131072
  kv_resident: 131072
  kv_type: rk8v4
  spec_window: 4
  pool_workers: 12
  prompt_cache_slots: 4
`)

	pAuto, err := LoadProfileFile(pAutoPath)
	if err != nil {
		t.Fatalf("load ninfer-auto: %v", err)
	}
	cfgAuto := DefaultConfig()
	if err := ApplyProfile(&cfgAuto, pAuto); err != nil {
		t.Fatalf("ApplyProfile ninfer-auto: %v", err)
	}
	if p := cfgAuto.Providers["ninfer-primary"]; p.Kind != ProviderNInfer || p.Strata == nil || p.Strata.Limits.KVType != "auto" || p.Strata.Limits.SpecWindow != 3 {
		t.Fatalf("unexpected ninfer auto config: %+v", p)
	}

	pSpec, err := LoadProfileFile(pSpecPath)
	if err != nil {
		t.Fatalf("load ninfer-spec: %v", err)
	}
	cfgSpec := DefaultConfig()
	if err := ApplyProfile(&cfgSpec, pSpec); err != nil {
		t.Fatalf("ApplyProfile ninfer-spec: %v", err)
	}
	if p := cfgSpec.Providers["ninfer-spec"]; p.Kind != ProviderNInfer || p.Strata == nil || p.Strata.Limits.KVType != "rk8v4" || len(p.Strata.ExtraEngineArgs) == 0 {
		t.Fatalf("unexpected ninfer spec config: %+v", p)
	}

	// Verify DiscoverProfilesWithStores auto-discovers uncovered .ninfer files
	// while skipping artifacts already explicitly referenced by YAML profiles.
	ws := t.TempDir()
	storeDir := t.TempDir()
	coveredArt := filepath.Join(storeDir, "Covered-Model.ninfer")
	uncoveredArt := filepath.Join(storeDir, "Gemma4-Test-IQ3_S.ninfer")
	_ = os.WriteFile(coveredArt, []byte("NINF"), 0o644)
	_ = os.WriteFile(uncoveredArt, []byte("NINF"), 0o644)

	wsProfiles := filepath.Join(ws, ".lostra", "profiles")
	_, err = SaveProfile(wsProfiles, Profile{
		Name: "custom-covered",
		Engine: ProfileEngineConfig{
			Provider:      "custom-covered",
			Kind:          ProviderNInfer,
			BaseURL:       "http://127.0.0.1:18090/v1",
			Model:         "custom-covered",
			ModelStoreDir: coveredArt,
		},
	})
	if err != nil {
		t.Fatalf("SaveProfile: %v", err)
	}

	stores := ModelStoresConfig{NInfer: []string{storeDir}}
	discovered, err := DiscoverProfilesWithStores(ws, stores)
	if err != nil {
		t.Fatalf("DiscoverProfilesWithStores: %v", err)
	}
	var sawCoveredExplicit, sawCoveredAuto, sawUncoveredAuto bool
	for _, p := range discovered {
		switch p.Name {
		case "custom-covered":
			sawCoveredExplicit = true
		case "ninfer-covered-model":
			sawCoveredAuto = true
		case "ninfer-gemma4-test-iq3_s":
			sawUncoveredAuto = true
		}
	}
	if !sawCoveredExplicit || sawCoveredAuto || !sawUncoveredAuto {
		t.Fatalf("unexpected auto-discovery results: explicit=%v dupAuto=%v uncovered=%v",
			sawCoveredExplicit, sawCoveredAuto, sawUncoveredAuto)
	}
	if _, err := FindProfileWithStores(ws, stores, "ninfer-gemma4-test-iq3_s"); err != nil {
		t.Fatalf("FindProfileWithStores auto-discovered artifact: %v", err)
	}
}
