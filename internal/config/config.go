// Package config defines configuration loading, validation, local engine
// resource headroom limits, and scoped permission rule evaluation for lostra.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultProviderName is the default local provider key in DefaultConfig.
	DefaultProviderName = "local"
	// DefaultModelName is the placeholder model identifier used before a user
	// configures a local model or YAML profile.
	DefaultModelName = "local-model"
)

func defaultPoolWorkers() int {
	n := runtime.NumCPU()
	if n <= 2 {
		return 1
	}
	if n <= 4 {
		return n - 1
	}
	return (n * 3) / 4
}

// ProviderKind identifies a strictly local inference engine protocol.
type ProviderKind string

const (
	ProviderUnbiasedStrata ProviderKind = "unbiased_strata"
	ProviderLlamaCpp       ProviderKind = "llama_cpp"
	ProviderNInfer         ProviderKind = "ninfer"
	ProviderLocalOpenAI    ProviderKind = "local_openai"
)

// RoleName identifies a first-class agent role.
type RoleName string

const (
	RolePlan    RoleName = "plan"
	RoleBuild   RoleName = "build"
	RoleYeet    RoleName = "yeet"
	RoleExplore RoleName = "explore"
)

// EffortLevel controls model reasoning/thinking budget.
type EffortLevel string

const (
	EffortOff    EffortLevel = "off"
	EffortLow    EffortLevel = "low"
	EffortMedium EffortLevel = "medium"
	EffortHigh   EffortLevel = "high"
	EffortXHigh  EffortLevel = "xhigh"
)

// PermissionAction determines how a tool invocation is gated.
type PermissionAction string

const (
	ActionAllow PermissionAction = "allow"
	ActionAsk   PermissionAction = "ask"
	ActionDeny  PermissionAction = "deny"
)

// ModelStoresConfig lists external directories scanned for drop-in local
// model artifacts (such as .ninfer files outside the repo).
type ModelStoresConfig struct {
	NInfer []string `yaml:"ninfer,omitempty" json:"ninfer,omitempty"`
}

// Config is the root lostra configuration loaded from defaults, user config,
// project config, active profile preset, and environment overrides.
type Config struct {
	ActiveProfile  string                    `yaml:"active_profile,omitempty" json:"active_profile,omitempty"`
	DefaultRole    RoleName                  `yaml:"default_role,omitempty" json:"default_role,omitempty"`
	MaxToolSteps   int                       `yaml:"max_tool_steps,omitempty" json:"max_tool_steps,omitempty"`
	ModelStores    ModelStoresConfig         `yaml:"model_stores,omitempty" json:"model_stores,omitempty"`
	ProfilePrompts ProfilePromptsConfig      `yaml:"prompts,omitempty" json:"prompts,omitempty"`
	ProfileDir     string                    `yaml:"-" json:"-"`
	Providers      map[string]ProviderConfig `yaml:"providers" json:"providers"`
	Roles          map[RoleName]RoleConfig   `yaml:"roles" json:"roles"`
	Permissions    []PermissionRule          `yaml:"permissions" json:"permissions"`
	UI             UIConfig                  `yaml:"ui" json:"ui"`
	Vision         VisionConfig              `yaml:"vision" json:"vision"`
	Web            WebConfig                 `yaml:"web" json:"web"`
	LSP            LSPConfig                 `yaml:"lsp" json:"lsp"`
	MCP            MCPConfig                 `yaml:"mcp" json:"mcp"`
	Sessions       SessionsConfig            `yaml:"sessions" json:"sessions"`
}

// SessionsConfig configures persistent session log storage and encryption.
type SessionsConfig struct {
	Encryption SessionEncryptionConfig `yaml:"encryption" json:"encryption"`
}

// SessionEncryptionConfig controls at-rest AES-256-GCM encryption for session
// logs, index cache, and saved clipboard images.
type SessionEncryptionConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	KeyFile string `yaml:"key_file,omitempty" json:"key_file,omitempty"`
}

// VisionConfig configures image vision and clipboard image pasting.
type VisionConfig struct {
	Enabled          bool `yaml:"enabled" json:"enabled"`
	ClipboardEnabled bool `yaml:"clipboard_enabled" json:"clipboard_enabled"`
}

// WebConfig configures free-only web access/scrapers and optional Firecrawl Local.
type WebConfig struct {
	Enabled        bool   `yaml:"enabled" json:"enabled"`
	FreeOnly       bool   `yaml:"free_only" json:"free_only"`
	FirecrawlURL   string `yaml:"firecrawl_url" json:"firecrawl_url"`
	FirecrawlToken string `yaml:"firecrawl_token,omitempty" json:"firecrawl_token,omitempty"`
	TimeoutMs      int    `yaml:"timeout_ms" json:"timeout_ms"`
}

// ResourceLimitsConfig stores user-inducted VRAM/RAM headroom and engine limits
// enforced during the two-phase VRAM/RAM handshake.
type ResourceLimitsConfig struct {
	VRAMReserveMiB        int     `yaml:"vram_reserve_mib" json:"vram_reserve_mib"`
	VRAMMinFreeFloorMiB   int     `yaml:"vram_min_free_floor_mib" json:"vram_min_free_floor_mib"`
	VRAMMaxBudgetMiB      int     `yaml:"vram_max_budget_mib" json:"vram_max_budget_mib"`
	VRAMMaxBudgetGB       float64 `yaml:"vram_max_budget_gb,omitempty" json:"vram_max_budget_gb,omitempty"`
	AutoNegotiateHeadroom bool    `yaml:"auto_negotiate_headroom" json:"auto_negotiate_headroom"`
	RAMReserveMiB         int     `yaml:"ram_reserve_mib" json:"ram_reserve_mib"`
	SystemdMemoryMaxGiB   float64 `yaml:"systemd_memory_max_gib" json:"systemd_memory_max_gib"`
	MaxContext            int     `yaml:"max_context" json:"max_context"`
	KVResident            int     `yaml:"kv_resident" json:"kv_resident"`
	KVType                string  `yaml:"kv_type" json:"kv_type"`
	SpecWindow            int     `yaml:"spec_window" json:"spec_window"`
	PoolWorkers           int     `yaml:"pool_workers" json:"pool_workers"`
	PromptCacheSlots      int     `yaml:"prompt_cache_slots" json:"prompt_cache_slots"`
	VisionOnGPU           bool    `yaml:"vision_on_gpu" json:"vision_on_gpu"`
}

// EffectiveVRAMMaxBudgetMiB returns the VRAM budget cap in MiB, translating
// fractional vram_max_budget_gb (e.g. 22.9 GB -> 23450 MiB) when MiB is unset.
func (l ResourceLimitsConfig) EffectiveVRAMMaxBudgetMiB() int {
	if l.VRAMMaxBudgetMiB > 0 {
		return l.VRAMMaxBudgetMiB
	}
	if l.VRAMMaxBudgetGB > 0 {
		return int(math.Round(l.VRAMMaxBudgetGB * 1024.0))
	}
	return 0
}

// SystemdMemoryMaxArg formats SystemdMemoryMaxGiB for systemd-run -p MemoryMax=,
// supporting both whole GiB (e.g. 52 -> "52G") and fractional GiB (e.g. 48.9 -> "50074M").
func (l ResourceLimitsConfig) SystemdMemoryMaxArg() string {
	if l.SystemdMemoryMaxGiB <= 0 {
		return ""
	}
	if l.SystemdMemoryMaxGiB == math.Trunc(l.SystemdMemoryMaxGiB) {
		return fmt.Sprintf("%dG", int(l.SystemdMemoryMaxGiB))
	}
	mib := int(math.Round(l.SystemdMemoryMaxGiB * 1024.0))
	return fmt.Sprintf("%dM", mib)
}

// StrataLaunchConfig configures local inference engine launch & connection
// settings across UnbiasedStrata, llama.cpp, NInfer, and external OpenAI servers.
type StrataLaunchConfig struct {
	Kind               ProviderKind         `yaml:"kind,omitempty" json:"kind,omitempty"`
	AutoStart          bool                 `yaml:"auto_start" json:"auto_start"`
	KeepAliveOnExit    bool                 `yaml:"keep_alive_on_exit" json:"keep_alive_on_exit"`
	FrontendBin        string               `yaml:"frontend_bin" json:"frontend_bin"`
	EngineBin          string               `yaml:"engine_bin" json:"engine_bin"`
	LibDir             string               `yaml:"lib_dir" json:"lib_dir"`
	ModelStoreDir      string               `yaml:"model_store_dir" json:"model_store_dir"`
	ConfigFile         string               `yaml:"config_file,omitempty" json:"config_file,omitempty"`
	ExpertProfile      string               `yaml:"expert_profile" json:"expert_profile"`
	Host               string               `yaml:"host" json:"host"`
	Port               int                  `yaml:"port" json:"port"`
	Alias              string               `yaml:"alias" json:"alias"`
	Vision             bool                 `yaml:"vision" json:"vision"`
	ControlVectorScale float64              `yaml:"control_vector_scale" json:"control_vector_scale"`
	ControlLayerStart  int                  `yaml:"control_layer_start" json:"control_layer_start"`
	ControlLayerEnd    int                  `yaml:"control_layer_end" json:"control_layer_end"`
	Limits             ResourceLimitsConfig `yaml:"limits" json:"limits"`
	ExtraServerArgs    []string             `yaml:"extra_server_args,omitempty" json:"extra_server_args,omitempty"`
	ExtraEngineArgs    []string             `yaml:"extra_engine_args,omitempty" json:"extra_engine_args,omitempty"`
	ExtraEnv           map[string]string    `yaml:"extra_env,omitempty" json:"extra_env,omitempty"`
}

// ProviderConfig defines a strictly local upstream model endpoint.
type ProviderConfig struct {
	Kind                 ProviderKind        `yaml:"kind" json:"kind"`
	BaseURL              string              `yaml:"base_url" json:"base_url"`
	Headers              map[string]string   `yaml:"headers,omitempty" json:"headers,omitempty"`
	TimeoutMs            int                 `yaml:"timeout_ms" json:"timeout_ms"`
	ContextWindow        int                 `yaml:"context_window" json:"context_window"`
	SupportsReasoning    bool                `yaml:"supports_reasoning" json:"supports_reasoning"`
	ReasoningEffortParam string              `yaml:"reasoning_effort_param,omitempty" json:"reasoning_effort_param,omitempty"`
	SingleSlot           bool                `yaml:"single_slot,omitempty" json:"single_slot,omitempty"`
	Strata               *StrataLaunchConfig `yaml:"strata,omitempty" json:"strata,omitempty"`
}

// RoleConfig binds an agent role to a local provider, model, effort budget, and toolset.
type RoleConfig struct {
	Provider     string      `yaml:"provider" json:"provider"`
	Model        string      `yaml:"model" json:"model"`
	Effort       EffortLevel `yaml:"effort" json:"effort"`
	MaxTokens    int         `yaml:"max_tokens" json:"max_tokens"`
	MaxToolSteps int         `yaml:"max_tool_steps,omitempty" json:"max_tool_steps,omitempty"`
	Temperature  float64     `yaml:"temperature" json:"temperature"`
	ReadOnly     bool        `yaml:"read_only" json:"read_only"`
	AllowedTools []string    `yaml:"allowed_tools" json:"allowed_tools"`
}

// PermissionRule defines an ordered capability rule for tool execution.
type PermissionRule struct {
	Tool          string           `yaml:"tool" json:"tool"`
	Pattern       string           `yaml:"pattern" json:"pattern"`
	Action        PermissionAction `yaml:"action" json:"action"`
	WorkspaceOnly bool             `yaml:"workspace_only,omitempty" json:"workspace_only,omitempty"`
	Reason        string           `yaml:"reason,omitempty" json:"reason,omitempty"`
}

// UIConfig configures TUI rendering, theming, and pane layout.
type UIConfig struct {
	FPS              int    `yaml:"fps" json:"fps"`
	Theme            string `yaml:"theme" json:"theme"`
	DiffMode         string `yaml:"diff_mode" json:"diff_mode"` // unified | split
	AutoExpandDrawer bool   `yaml:"auto_expand_drawer" json:"auto_expand_drawer"`
	Mouse            bool   `yaml:"mouse" json:"mouse"`
}

// LSPConfig configures post-edit language server diagnostic feedback.
type LSPConfig struct {
	Enabled          bool                      `yaml:"enabled" json:"enabled"`
	DiagnosticWaitMs int                       `yaml:"diagnostic_wait_ms" json:"diagnostic_wait_ms"`
	Servers          map[string]LSPServerEntry `yaml:"servers,omitempty" json:"servers,omitempty"`
}

// LSPServerEntry defines a single language server command.
type LSPServerEntry struct {
	Command    string   `yaml:"command" json:"command"`
	Args       []string `yaml:"args,omitempty" json:"args,omitempty"`
	Extensions []string `yaml:"extensions,omitempty" json:"extensions,omitempty"`
}

// MCPConfig configures external Model Context Protocol servers.
type MCPConfig struct {
	Servers map[string]MCPServerConfig `yaml:"servers,omitempty" json:"servers,omitempty"`
}

// MCPServerConfig defines a stdio or HTTP/SSE MCP server connection.
type MCPServerConfig struct {
	Transport string            `yaml:"transport" json:"transport"` // stdio | http
	Command   string            `yaml:"command,omitempty" json:"command,omitempty"`
	Args      []string          `yaml:"args,omitempty" json:"args,omitempty"`
	URL       string            `yaml:"url,omitempty" json:"url,omitempty"`
	Headers   map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Enabled   bool              `yaml:"enabled" json:"enabled"`
}

// DefaultResourceLimits returns portable VRAM/RAM headroom defaults suitable
// for local inference before applying a hardware-specific profile.
func DefaultResourceLimits() ResourceLimitsConfig {
	return ResourceLimitsConfig{
		VRAMReserveMiB:        1024,
		VRAMMinFreeFloorMiB:   512,
		VRAMMaxBudgetMiB:      0,
		AutoNegotiateHeadroom: true,
		RAMReserveMiB:         4096,
		SystemdMemoryMaxGiB:   0,
		MaxContext:            65536,
		KVResident:            32768,
		KVType:                "int8",
		SpecWindow:            0,
		PoolWorkers:           defaultPoolWorkers(),
		PromptCacheSlots:      4,
		VisionOnGPU:           false,
	}
}

// DefaultStrataLaunchConfig returns the default launch profile pointing to
// the system-installed UnbiasedStrata engine and user model directory.
func DefaultStrataLaunchConfig() StrataLaunchConfig {
	modelDir := filepath.Join("model_store", "default")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		modelDir = filepath.Join(home, ".local", "share", "models", "default")
	}
	return StrataLaunchConfig{
		Kind:               ProviderUnbiasedStrata,
		AutoStart:          false,
		KeepAliveOnExit:    true,
		FrontendBin:        "/usr/local/bin/unbiased-strata",
		EngineBin:          "/usr/local/bin/strata",
		LibDir:             "/usr/local/lib/unbiased-strata",
		ModelStoreDir:      modelDir,
		ExpertProfile:      "/usr/local/share/unbiased-strata/expert-profile.bin",
		Host:               "127.0.0.1",
		Port:               18090,
		Alias:              DefaultModelName,
		Vision:             true,
		ControlVectorScale: 0,
		ControlLayerStart:  4,
		ControlLayerEnd:    44,
		Limits:             DefaultResourceLimits(),
	}
}

// DefaultLaunchConfigForKind returns sensible launch/connection defaults for a
// given local inference engine kind.
func DefaultLaunchConfigForKind(kind ProviderKind) StrataLaunchConfig {
	switch kind {
	case ProviderLlamaCpp:
		lim := DefaultResourceLimits()
		lim.VRAMReserveMiB = 1024
		lim.VRAMMinFreeFloorMiB = 512
		lim.RAMReserveMiB = 4096
		lim.SystemdMemoryMaxGiB = 0
		lim.MaxContext = 65536
		lim.KVResident = 65536
		lim.KVType = "q8_0"
		lim.SpecWindow = 0
		lim.PoolWorkers = defaultPoolWorkers()
		lim.PromptCacheSlots = 4
		lim.VisionOnGPU = false
		return StrataLaunchConfig{
			Kind:            ProviderLlamaCpp,
			AutoStart:       false,
			KeepAliveOnExit: true,
			EngineBin:       "llama-server",
			Host:            "127.0.0.1",
			Port:            8080,
			Alias:           DefaultModelName,
			Vision:          true,
			Limits:          lim,
		}
	case ProviderNInfer:
		lim := DefaultResourceLimits()
		lim.VRAMReserveMiB = 1024
		lim.VRAMMinFreeFloorMiB = 512
		lim.RAMReserveMiB = 4096
		lim.SystemdMemoryMaxGiB = 0
		lim.MaxContext = 65536
		lim.KVResident = 65536
		lim.KVType = "auto"
		lim.SpecWindow = 0
		lim.PoolWorkers = defaultPoolWorkers()
		lim.PromptCacheSlots = 4
		lim.VisionOnGPU = false
		return StrataLaunchConfig{
			Kind:            ProviderNInfer,
			AutoStart:       false,
			KeepAliveOnExit: true,
			EngineBin:       "ninfer-serve",
			Host:            "127.0.0.1",
			Port:            18090,
			Alias:           DefaultModelName,
			Vision:          true,
			Limits:          lim,
		}
	case ProviderLocalOpenAI:
		return StrataLaunchConfig{
			Kind:            ProviderLocalOpenAI,
			AutoStart:       false,
			KeepAliveOnExit: true,
			Host:            "127.0.0.1",
			Port:            8080,
			Alias:           DefaultModelName,
			Limits:          DefaultResourceLimits(),
		}
	default:
		return DefaultStrataLaunchConfig()
	}
}

// DefaultModelStoresConfig returns default external model store scan paths
// (overridden by LOSTRA_NINFER_MODELS_DIR when set). Missing directories are
// ignored gracefully during discovery.
func DefaultModelStoresConfig() ModelStoresConfig {
	if env := strings.TrimSpace(os.Getenv("LOSTRA_NINFER_MODELS_DIR")); env != "" {
		return ModelStoresConfig{NInfer: splitPathListClean(env)}
	}
	var ninferDirs []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		ninferDirs = append(ninferDirs, filepath.Join(home, ".local", "share", "models", "ninfer"))
	}
	return ModelStoresConfig{NInfer: ninferDirs}
}

func splitPathListClean(raw string) []string {
	var out []string
	for _, part := range filepath.SplitList(raw) {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, filepath.Clean(p))
		}
	}
	return out
}

// DefaultConfig returns a complete, setup-agnostic local-only configuration
// with portable engine defaults, Plan/Build/Yeet/Explore bindings, and safe
// workspace permissions.
func DefaultConfig() Config {
	llamaCfg := DefaultLaunchConfigForKind(ProviderLlamaCpp)
	strataCfg := DefaultStrataLaunchConfig()
	return Config{
		ModelStores: DefaultModelStoresConfig(),
		Providers: map[string]ProviderConfig{
			DefaultProviderName: {
				Kind:                 ProviderLlamaCpp,
				BaseURL:              "http://127.0.0.1:8080/v1",
				TimeoutMs:            120000,
				ContextWindow:        65536,
				SupportsReasoning:    true,
				ReasoningEffortParam: "reasoning_effort",
				SingleSlot:           true,
				Strata:               &llamaCfg,
			},
			"local-strata": {
				Kind:                 ProviderUnbiasedStrata,
				BaseURL:              "http://127.0.0.1:18090/v1",
				TimeoutMs:            180000,
				ContextWindow:        65536,
				SupportsReasoning:    true,
				ReasoningEffortParam: "reasoning_effort",
				SingleSlot:           true,
				Strata:               &strataCfg,
			},
		},
		Roles: map[RoleName]RoleConfig{
			RolePlan: {
				Provider:     DefaultProviderName,
				Model:        DefaultModelName,
				Effort:       EffortHigh,
				MaxTokens:    16384,
				Temperature:  0.2,
				ReadOnly:     true,
				AllowedTools: []string{"read", "glob", "rg", "ast_search", "explore", "view_image", "web_fetch", "web_search"},
			},
			RoleBuild: {
				Provider:     DefaultProviderName,
				Model:        DefaultModelName,
				Effort:       EffortMedium,
				MaxTokens:    32768,
				Temperature:  0.1,
				ReadOnly:     false,
				AllowedTools: []string{"read", "glob", "rg", "ast_search", "edit", "write", "bash", "explore", "view_image", "web_fetch", "web_search"},
			},
			RoleYeet: {
				Provider:     DefaultProviderName,
				Model:        DefaultModelName,
				Effort:       EffortHigh,
				MaxTokens:    32768,
				Temperature:  0.1,
				ReadOnly:     false,
				AllowedTools: []string{"read", "glob", "rg", "ast_search", "edit", "write", "bash", "explore", "view_image", "web_fetch", "web_search"},
			},
			RoleExplore: {
				Provider:     DefaultProviderName,
				Model:        DefaultModelName,
				Effort:       EffortLow,
				MaxTokens:    4096,
				Temperature:  0.0,
				ReadOnly:     true,
				AllowedTools: []string{"read", "glob", "rg", "ast_search", "view_image", "web_fetch", "web_search"},
			},
		},
		Permissions: []PermissionRule{
			{Tool: "read", Pattern: "*", Action: ActionAllow, WorkspaceOnly: true},
			{Tool: "glob", Pattern: "*", Action: ActionAllow, WorkspaceOnly: true},
			{Tool: "rg", Pattern: "*", Action: ActionAllow, WorkspaceOnly: true},
			{Tool: "ast_search", Pattern: "*", Action: ActionAllow, WorkspaceOnly: true},
			{Tool: "view_image", Pattern: "*", Action: ActionAllow},
			{Tool: "web_fetch", Pattern: "*", Action: ActionAllow},
			{Tool: "web_search", Pattern: "*", Action: ActionAllow},
			{Tool: "bash", Pattern: "go test*", Action: ActionAllow, WorkspaceOnly: true},
			{Tool: "bash", Pattern: "git status*", Action: ActionAllow, WorkspaceOnly: true},
			{Tool: "bash", Pattern: "rm -rf /*", Action: ActionDeny, Reason: "Blocked destructive root deletion"},
			{Tool: "bash", Pattern: "git push*", Action: ActionAsk, Reason: "Confirm remote git push"},
			{Tool: "bash", Pattern: "*", Action: ActionAsk, WorkspaceOnly: true},
		},
		UI: UIConfig{
			FPS:              60,
			Theme:            "high-contrast",
			DiffMode:         "unified",
			AutoExpandDrawer: true,
			Mouse:            true,
		},
		Vision: VisionConfig{
			Enabled:          true,
			ClipboardEnabled: true,
		},
		Web: WebConfig{
			Enabled:      true,
			FreeOnly:     true,
			FirecrawlURL: "",
			TimeoutMs:    20000,
		},
		LSP: LSPConfig{
			Enabled:          true,
			DiagnosticWaitMs: 400,
			Servers:          map[string]LSPServerEntry{},
		},
		MCP: MCPConfig{
			Servers: map[string]MCPServerConfig{},
		},
		Sessions: SessionsConfig{
			Encryption: SessionEncryptionConfig{
				Enabled: true,
			},
		},
	}
}

// DefaultSearchPaths returns the standard user and project config file paths
// in precedence order (lowest to highest).
func DefaultSearchPaths(cwd string) []string {
	var paths []string
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		paths = append(paths, filepath.Join(cfgDir, "lostra", "config.yaml"))
	}
	if cwd != "" {
		paths = append(paths, filepath.Join(cwd, ".lostra", "config.yaml"))
	}
	return paths
}

// Load merges YAML config files on top of DefaultConfig() in order.
func Load(paths ...string) (Config, error) {
	cfg := DefaultConfig()
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return Config{}, fmt.Errorf("config: read %s: %w", p, err)
		}
		if err := mergeYAML(&cfg, data); err != nil {
			return Config{}, fmt.Errorf("config: parse %s: %w", p, err)
		}
	}
	if envFPS := strings.TrimSpace(os.Getenv("LOSTRA_FPS")); envFPS != "" {
		fps, err := strconv.Atoi(envFPS)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid LOSTRA_FPS %q: %w", envFPS, err)
		}
		cfg.UI.FPS = fps
	}
	if envSteps := strings.TrimSpace(os.Getenv("LOSTRA_MAX_TOOL_STEPS")); envSteps != "" {
		steps, err := strconv.Atoi(envSteps)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid LOSTRA_MAX_TOOL_STEPS %q: %w", envSteps, err)
		}
		cfg.MaxToolSteps = steps
	}
	if envProfile := strings.TrimSpace(os.Getenv("LOSTRA_PROFILE")); envProfile != "" {
		cfg.ActiveProfile = envProfile
	}
	if envNInfer := strings.TrimSpace(os.Getenv("LOSTRA_NINFER_MODELS_DIR")); envNInfer != "" {
		cfg.ModelStores.NInfer = splitPathListClean(envNInfer)
	}
	if strings.TrimSpace(cfg.ActiveProfile) != "" {
		if prof, err := FindProfileWithStores("", cfg.ModelStores, cfg.ActiveProfile); err == nil {
			_ = ApplyProfile(&cfg, prof)
		}
	}
	applyWebEnvOverrides(&cfg)
	applySessionEncryptionEnvOverrides(&cfg)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applySessionEncryptionEnvOverrides(cfg *Config) {
	if cfg == nil {
		return
	}
	if v := strings.TrimSpace(os.Getenv("LOSTRA_SESSION_ENCRYPTION")); v != "" {
		switch strings.ToLower(v) {
		case "0", "false", "off", "no":
			cfg.Sessions.Encryption.Enabled = false
		case "1", "true", "on", "yes":
			cfg.Sessions.Encryption.Enabled = true
		}
	}
	if kf := strings.TrimSpace(os.Getenv("LOSTRA_SESSION_KEY_FILE")); kf != "" {
		cfg.Sessions.Encryption.KeyFile = kf
	}
}

func applyWebEnvOverrides(cfg *Config) {
	if cfg == nil {
		return
	}
	if u := firstNonEmptyEnv("LOSTRA_FIRECRAWL_URL", "FIRECRAWL_LOCAL_URL"); u != "" {
		cfg.Web.FirecrawlURL = strings.TrimRight(u, "/")
	}
	if tok := firstNonEmptyEnv("LOSTRA_FIRECRAWL_TOKEN", "FIRECRAWL_LOCAL_TOKEN"); tok != "" {
		cfg.Web.FirecrawlToken = tok
	}
	if cfg.Web.FirecrawlToken == "" {
		if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
			if tok := readTokenFromEnvFile(filepath.Join(cfgDir, "lostra", "firecrawl.env"), "FIRECRAWL_LOCAL_TOKEN"); tok != "" {
				cfg.Web.FirecrawlToken = tok
			}
		}
	}
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func readTokenFromEnvFile(path, key string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	prefix := key + "="
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, prefix) {
			val := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			val = strings.Trim(val, `"'`)
			return val
		}
	}
	return ""
}

// LoadFile loads a single required config file merged over DefaultConfig().
func LoadFile(path string) (Config, error) {
	if strings.TrimSpace(path) == "" {
		return Config{}, errors.New("config: file path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg := DefaultConfig()
	if err := mergeYAML(&cfg, data); err != nil {
		return Config{}, fmt.Errorf("config: parse %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func mergeYAML(dst *Config, data []byte) error {
	type rawConfig struct {
		ActiveProfile string                 `yaml:"active_profile"`
		DefaultRole   RoleName               `yaml:"default_role"`
		MaxToolSteps  *int                   `yaml:"max_tool_steps"`
		ModelStores   yaml.Node              `yaml:"model_stores"`
		Prompts       yaml.Node              `yaml:"prompts"`
		Providers     map[string]yaml.Node   `yaml:"providers"`
		Roles         map[RoleName]yaml.Node `yaml:"roles"`
		Permissions   *[]PermissionRule      `yaml:"permissions"`
		UI            yaml.Node              `yaml:"ui"`
		Vision        yaml.Node              `yaml:"vision"`
		Web           yaml.Node              `yaml:"web"`
		LSP           yaml.Node              `yaml:"lsp"`
		MCP           yaml.Node              `yaml:"mcp"`
		Sessions      yaml.Node              `yaml:"sessions"`
	}
	var overlay rawConfig
	if err := yaml.Unmarshal(data, &overlay); err != nil {
		return err
	}
	if strings.TrimSpace(overlay.ActiveProfile) != "" {
		dst.ActiveProfile = strings.TrimSpace(overlay.ActiveProfile)
	}
	if overlay.DefaultRole != "" {
		dst.DefaultRole = overlay.DefaultRole
	}
	if overlay.MaxToolSteps != nil {
		dst.MaxToolSteps = *overlay.MaxToolSteps
	}
	if overlay.ModelStores.Kind != 0 {
		if err := overlay.ModelStores.Decode(&dst.ModelStores); err != nil {
			return err
		}
	}
	if overlay.Prompts.Kind != 0 {
		if err := overlay.Prompts.Decode(&dst.ProfilePrompts); err != nil {
			return err
		}
	}
	for name, node := range overlay.Providers {
		if dst.Providers == nil {
			dst.Providers = make(map[string]ProviderConfig)
		}
		prov := dst.Providers[name]
		if err := node.Decode(&prov); err != nil {
			return err
		}
		dst.Providers[name] = prov
	}
	for role, node := range overlay.Roles {
		if dst.Roles == nil {
			dst.Roles = make(map[RoleName]RoleConfig)
		}
		rc := dst.Roles[role]
		if err := node.Decode(&rc); err != nil {
			return err
		}
		dst.Roles[role] = rc
	}
	if overlay.Permissions != nil {
		dst.Permissions = *overlay.Permissions
	}
	if overlay.UI.Kind != 0 {
		if err := overlay.UI.Decode(&dst.UI); err != nil {
			return err
		}
	}
	if overlay.Vision.Kind != 0 {
		if err := overlay.Vision.Decode(&dst.Vision); err != nil {
			return err
		}
	}
	if overlay.Web.Kind != 0 {
		if err := overlay.Web.Decode(&dst.Web); err != nil {
			return err
		}
	}
	if overlay.LSP.Kind != 0 {
		if err := overlay.LSP.Decode(&dst.LSP); err != nil {
			return err
		}
	}
	if overlay.MCP.Kind != 0 {
		if err := overlay.MCP.Decode(&dst.MCP); err != nil {
			return err
		}
	}
	if overlay.Sessions.Kind != 0 {
		if err := overlay.Sessions.Decode(&dst.Sessions); err != nil {
			return err
		}
	}
	return nil
}

// DefaultUserConfigPath returns ~/.config/lostra/config.yaml.
func DefaultUserConfigPath() string {
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		return filepath.Join(cfgDir, "lostra", "config.yaml")
	}
	return filepath.Join(".lostra", "config.yaml")
}

// SaveProviderLimits persists updated user-inducted resource limits for
// providerName into path, preserving other settings already stored there.
func SaveProviderLimits(path, providerName string, limits ResourceLimitsConfig) error {
	if err := ValidateResourceLimits(limits); err != nil {
		return err
	}
	if strings.TrimSpace(path) == "" {
		path = DefaultUserConfigPath()
	}
	if strings.TrimSpace(providerName) == "" {
		providerName = DefaultProviderName
	}
	root := make(map[string]any)
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		_ = yaml.Unmarshal(data, &root)
	}
	providers, ok := root["providers"].(map[string]any)
	if !ok || providers == nil {
		providers = make(map[string]any)
		root["providers"] = providers
	}
	provMap, ok := providers[providerName].(map[string]any)
	if !ok || provMap == nil {
		provMap = make(map[string]any)
		providers[providerName] = provMap
	}
	strataMap, ok := provMap["strata"].(map[string]any)
	if !ok || strataMap == nil {
		strataMap = make(map[string]any)
		provMap["strata"] = strataMap
	}
	strataMap["limits"] = limits

	out, err := yaml.Marshal(root)
	if err != nil {
		return fmt.Errorf("config: encode limits yaml: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("config: mkdir %s: %w", filepath.Dir(path), err)
	}
	return os.WriteFile(path, out, 0o644)
}

// SaveUITheme persists the active UI theme name into path while preserving
// existing configuration keys.
func SaveUITheme(path, themeName string) error {
	if strings.TrimSpace(path) == "" {
		path = DefaultUserConfigPath()
	}
	root := make(map[string]any)
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		_ = yaml.Unmarshal(data, &root)
	}
	uiMap, ok := root["ui"].(map[string]any)
	if !ok || uiMap == nil {
		uiMap = make(map[string]any)
		root["ui"] = uiMap
	}
	uiMap["theme"] = strings.TrimSpace(themeName)

	out, err := yaml.Marshal(root)
	if err != nil {
		return fmt.Errorf("config: encode theme yaml: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("config: mkdir %s: %w", filepath.Dir(path), err)
	}
	return os.WriteFile(path, out, 0o644)
}

// SaveFirecrawlConfig persists Firecrawl Local URL and optional bearer token into
// path (with mode 0600 when a token is stored), preserving existing config keys.
func SaveFirecrawlConfig(path, url, token string) error {
	if strings.TrimSpace(path) == "" {
		path = DefaultUserConfigPath()
	}
	root := make(map[string]any)
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		_ = yaml.Unmarshal(data, &root)
	}
	webMap, ok := root["web"].(map[string]any)
	if !ok || webMap == nil {
		webMap = make(map[string]any)
		root["web"] = webMap
	}
	webMap["enabled"] = true
	webMap["free_only"] = true
	if strings.TrimSpace(url) != "" {
		webMap["firecrawl_url"] = strings.TrimRight(strings.TrimSpace(url), "/")
	}
	if strings.TrimSpace(token) != "" {
		webMap["firecrawl_token"] = strings.TrimSpace(token)
	}

	out, err := yaml.Marshal(root)
	if err != nil {
		return fmt.Errorf("config: encode firecrawl yaml: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("config: mkdir %s: %w", filepath.Dir(path), err)
	}
	mode := os.FileMode(0o644)
	if strings.TrimSpace(token) != "" {
		mode = 0o600
	}
	return os.WriteFile(path, out, mode)
}

// ValidateResourceLimits enforces bounds on user-inducted VRAM/RAM headroom settings.
func ValidateResourceLimits(l ResourceLimitsConfig) error {
	if l.VRAMReserveMiB < 256 {
		return fmt.Errorf("config: vram_reserve_mib must be >= 256 (got %d)", l.VRAMReserveMiB)
	}
	if l.VRAMMinFreeFloorMiB < 256 {
		return fmt.Errorf("config: vram_min_free_floor_mib must be >= 256 (got %d)", l.VRAMMinFreeFloorMiB)
	}
	if l.VRAMMaxBudgetMiB < 0 {
		return fmt.Errorf("config: vram_max_budget_mib must be >= 0 (got %d)", l.VRAMMaxBudgetMiB)
	}
	if l.VRAMMaxBudgetGB < 0 {
		return fmt.Errorf("config: vram_max_budget_gb must be >= 0 (got %g)", l.VRAMMaxBudgetGB)
	}
	if l.SystemdMemoryMaxGiB < 0 {
		return fmt.Errorf("config: systemd_memory_max_gib must be >= 0 (got %g)", l.SystemdMemoryMaxGiB)
	}
	if l.RAMReserveMiB < 1024 {
		return fmt.Errorf("config: ram_reserve_mib must be >= 1024 (got %d)", l.RAMReserveMiB)
	}
	if l.MaxContext < 4096 {
		return fmt.Errorf("config: max_context must be >= 4096 (got %d)", l.MaxContext)
	}
	if l.KVResident < 1024 {
		return fmt.Errorf("config: kv_resident must be >= 1024 (got %d)", l.KVResident)
	}
	switch strings.ToLower(strings.TrimSpace(l.KVType)) {
	case "auto", "int8", "f16", "fp8", "q8_0", "q4_0", "rk8v4", "rk4v4", "mxfp8", "bf16":
	default:
		return fmt.Errorf("config: kv_type must be auto, int8, f16, fp8, q8_0, q4_0, rk8v4, rk4v4, mxfp8, or bf16 (got %q)", l.KVType)
	}
	if l.SpecWindow < 0 || l.SpecWindow > 6 {
		return fmt.Errorf("config: spec_window must be 0..6 (got %d)", l.SpecWindow)
	}
	if l.PoolWorkers < 1 {
		return fmt.Errorf("config: pool_workers must be >= 1 (got %d)", l.PoolWorkers)
	}
	return nil
}

// Validate verifies structural and semantic constraints across local providers,
// roles, permissions, resource limits, and UI settings.
func (c Config) Validate() error {
	if len(c.Providers) == 0 {
		return errors.New("config: at least one local provider must be configured")
	}
	for name, p := range c.Providers {
		if strings.TrimSpace(name) == "" {
			return errors.New("config: provider name cannot be empty")
		}
		switch p.Kind {
		case ProviderUnbiasedStrata, ProviderLlamaCpp, ProviderNInfer, ProviderLocalOpenAI:
		default:
			return fmt.Errorf("config: provider %q has unsupported or non-local kind %q (local inference engines only)", name, p.Kind)
		}
		if strings.TrimSpace(p.BaseURL) == "" {
			return fmt.Errorf("config: provider %q base_url is required", name)
		}
		if p.ContextWindow <= 0 {
			return fmt.Errorf("config: provider %q context_window must be > 0", name)
		}
		if p.Strata != nil {
			if err := ValidateResourceLimits(p.Strata.Limits); err != nil {
				return fmt.Errorf("provider %q: %w", name, err)
			}
		}
	}

	if c.MaxToolSteps < 0 {
		return fmt.Errorf("config: max_tool_steps must be >= 0 (got %d)", c.MaxToolSteps)
	}
	if len(c.Roles) == 0 {
		return errors.New("config: at least one role must be configured")
	}
	for role, rc := range c.Roles {
		if rc.MaxToolSteps < 0 {
			return fmt.Errorf("config: role %q max_tool_steps must be >= 0 (got %d)", role, rc.MaxToolSteps)
		}
		switch role {
		case RolePlan, RoleBuild, RoleYeet, RoleExplore:
		default:
			return fmt.Errorf("config: unknown role %q", role)
		}
		if _, ok := c.Providers[rc.Provider]; !ok {
			return fmt.Errorf("config: role %q references unknown provider %q", role, rc.Provider)
		}
		if strings.TrimSpace(rc.Model) == "" {
			return fmt.Errorf("config: role %q model is required", role)
		}
		switch rc.Effort {
		case EffortOff, EffortLow, EffortMedium, EffortHigh, EffortXHigh:
		default:
			return fmt.Errorf("config: role %q has invalid effort %q", role, rc.Effort)
		}
		if (role == RolePlan || role == RoleExplore) && !rc.ReadOnly {
			return fmt.Errorf("config: role %q must be read_only=true", role)
		}
	}

	for i, r := range c.Permissions {
		if strings.TrimSpace(r.Tool) == "" {
			return fmt.Errorf("config: permission rule %d tool is required", i)
		}
		switch r.Action {
		case ActionAllow, ActionAsk, ActionDeny:
		default:
			return fmt.Errorf("config: permission rule %d has invalid action %q", i, r.Action)
		}
	}

	if c.UI.FPS < 30 || c.UI.FPS > 60 {
		return fmt.Errorf("config: ui.fps must be between 30 and 60 (got %d)", c.UI.FPS)
	}
	switch c.UI.DiffMode {
	case "unified", "split":
	default:
		return fmt.Errorf("config: ui.diff_mode must be unified or split (got %q)", c.UI.DiffMode)
	}
	return nil
}

// EvaluatePermission determines whether a tool invocation on target is allowed,
// requires confirmation, or is denied according to ordered permission rules.
func (c Config) EvaluatePermission(tool, target string, inWorkspace bool) PermissionAction {
	for _, rule := range c.Permissions {
		if rule.Tool != "*" && rule.Tool != tool {
			continue
		}
		if !matchPattern(rule.Pattern, target) {
			continue
		}
		if rule.WorkspaceOnly && !inWorkspace {
			if rule.Action == ActionDeny {
				return ActionDeny
			}
			continue
		}
		return rule.Action
	}
	return ActionAsk
}

func matchPattern(pattern, target string) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "*") && !strings.ContainsAny(strings.TrimSuffix(pattern, "*"), "*?[") {
		return strings.HasPrefix(target, strings.TrimSuffix(pattern, "*"))
	}
	if ok, err := filepath.Match(pattern, target); err == nil && ok {
		return true
	}
	return pattern == target
}
