package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultConfigValid(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	if _, ok := cfg.Providers[DefaultProviderName]; !ok {
		t.Fatalf("expected default %q local provider", DefaultProviderName)
	}
	if cfg.Roles[RoleBuild].Provider != DefaultProviderName {
		t.Fatalf("expected build role on %q, got %s", DefaultProviderName, cfg.Roles[RoleBuild].Provider)
	}
	if cfg.Providers[DefaultProviderName].Strata.AutoStart {
		t.Fatal("expected AutoStart=false so bare lostra command never auto-loads engine")
	}
	if cfg.Web.FirecrawlURL != "" {
		t.Fatalf("expected empty default FirecrawlURL, got %q", cfg.Web.FirecrawlURL)
	}
	if _, ok := cfg.Roles[RoleYeet]; !ok {
		t.Fatal("expected RoleYeet configured by default")
	}
	if !cfg.Vision.Enabled || !cfg.Vision.ClipboardEnabled || !cfg.Web.Enabled || !cfg.Web.FreeOnly {
		t.Fatalf("expected vision + free-only web defaults enabled: vision=%+v web=%+v", cfg.Vision, cfg.Web)
	}
}

func TestLoadMergeOverrideAndValidationErrors(t *testing.T) {
	dir := t.TempDir()
	userCfg := filepath.Join(dir, "user.yaml")
	projCfg := filepath.Join(dir, "project.yaml")

	if err := os.WriteFile(userCfg, []byte(`
providers:
  local-llama:
    kind: llama_cpp
    base_url: http://127.0.0.1:8080/v1
    timeout_ms: 60000
    context_window: 65536
    supports_reasoning: true
ui:
  fps: 45
  theme: opencode-dark
  diff_mode: split
`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(projCfg, []byte(`
roles:
  build:
    provider: local-llama
    model: qwen3
    effort: high
    max_tokens: 4096
    temperature: 0.1
    read_only: false
    allowed_tools: [read, edit, write, bash]
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(userCfg, projCfg)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.UI.FPS != 45 || cfg.UI.DiffMode != "split" {
		t.Fatalf("unexpected UI override: %+v", cfg.UI)
	}
	if cfg.Roles[RoleBuild].Provider != "local-llama" || cfg.Roles[RoleBuild].Effort != EffortHigh {
		t.Fatalf("unexpected role override: %+v", cfg.Roles[RoleBuild])
	}

	// Cloud/paid provider kinds must be rejected in local-only mode.
	badCloud := DefaultConfig()
	badCloud.Providers["cloud"] = ProviderConfig{
		Kind:          ProviderKind("openai"),
		BaseURL:       "https://api.openai.com/v1",
		ContextWindow: 128000,
	}
	if err := badCloud.Validate(); err == nil {
		t.Fatal("expected error for non-local provider kind 'openai'")
	}

	// Invalid resource limits must fail validation.
	badRes := DefaultConfig()
	badRes.Providers[DefaultProviderName].Strata.Limits.VRAMReserveMiB = 64
	if err := badRes.Validate(); err == nil {
		t.Fatal("expected error for vram_reserve_mib < 256")
	}

	// Non-readonly plan role must fail validation.
	badPlan := DefaultConfig()
	pr := badPlan.Roles[RolePlan]
	pr.ReadOnly = false
	badPlan.Roles[RolePlan] = pr
	if err := badPlan.Validate(); err == nil {
		t.Fatal("expected error for plan role with read_only=false")
	}

	// Out-of-bounds FPS must fail validation.
	badFPS := DefaultConfig()
	badFPS.UI.FPS = 120
	if err := badFPS.Validate(); err == nil {
		t.Fatal("expected error for fps=120")
	}
}

func TestEvaluatePermission(t *testing.T) {
	cfg := DefaultConfig()

	if got := cfg.EvaluatePermission("read", "internal/bus/bus.go", true); got != ActionAllow {
		t.Fatalf("read in workspace = %s, want allow", got)
	}
	if got := cfg.EvaluatePermission("read", "/etc/passwd", false); got != ActionAsk {
		t.Fatalf("read outside workspace = %s, want ask", got)
	}
	if got := cfg.EvaluatePermission("bash", "go test ./...", true); got != ActionAllow {
		t.Fatalf("bash go test in workspace = %s, want allow", got)
	}
	if got := cfg.EvaluatePermission("bash", "rm -rf /tmp", true); got != ActionDeny {
		t.Fatalf("bash rm -rf / = %s, want deny", got)
	}
	if got := cfg.EvaluatePermission("bash", "git push origin main", true); got != ActionAsk {
		t.Fatalf("bash git push = %s, want ask", got)
	}
	if got := cfg.EvaluatePermission("bash", "python3 script.py", true); got != ActionAsk {
		t.Fatalf("bash arbitrary = %s, want ask", got)
	}
}
