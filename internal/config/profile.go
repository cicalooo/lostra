package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Profile defines a reusable YAML preset dictating engine, model, VRAM/RAM
// resource limits, generation parameters, custom system prompts/rules, and UI settings.
type Profile struct {
	Name        string                    `yaml:"name" json:"name"`
	Description string                    `yaml:"description,omitempty" json:"description,omitempty"`
	SourcePath  string                    `yaml:"-" json:"source_path,omitempty"`
	Engine      ProfileEngineConfig       `yaml:"engine,omitempty" json:"engine,omitempty"`
	Limits      *ResourceLimitsConfig     `yaml:"limits,omitempty" json:"limits,omitempty"`
	Generation  ProfileGenerationConfig `yaml:"generation,omitempty" json:"generation,omitempty"`
	Prompts     ProfilePromptsConfig      `yaml:"prompts,omitempty" json:"prompts,omitempty"`
	UI          *UIConfig                 `yaml:"ui,omitempty" json:"ui,omitempty"`
	Vision      *VisionConfig             `yaml:"vision,omitempty" json:"vision,omitempty"`
	Web         *WebConfig                `yaml:"web,omitempty" json:"web,omitempty"`
	Permissions []PermissionRule          `yaml:"permissions,omitempty" json:"permissions,omitempty"`
}

// ProfileEngineConfig overrides local provider and UnbiasedStrata launch settings.
type ProfileEngineConfig struct {
	Provider           string       `yaml:"provider,omitempty" json:"provider,omitempty"`
	Kind               ProviderKind `yaml:"kind,omitempty" json:"kind,omitempty"`
	BaseURL            string       `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	TimeoutMs          int          `yaml:"timeout_ms,omitempty" json:"timeout_ms,omitempty"`
	ContextWindow      int          `yaml:"context_window,omitempty" json:"context_window,omitempty"`
	Model              string       `yaml:"model,omitempty" json:"model,omitempty"`
	ModelStoreDir      string       `yaml:"model_store_dir,omitempty" json:"model_store_dir,omitempty"`
	ConfigFile         string       `yaml:"config_file,omitempty" json:"config_file,omitempty"`
	FrontendBin        string       `yaml:"frontend_bin,omitempty" json:"frontend_bin,omitempty"`
	EngineBin          string       `yaml:"engine_bin,omitempty" json:"engine_bin,omitempty"`
	LibDir             string       `yaml:"lib_dir,omitempty" json:"lib_dir,omitempty"`
	ExpertProfile      string       `yaml:"expert_profile,omitempty" json:"expert_profile,omitempty"`
	Host               string       `yaml:"host,omitempty" json:"host,omitempty"`
	Port               int          `yaml:"port,omitempty" json:"port,omitempty"`
	Vision             *bool        `yaml:"vision,omitempty" json:"vision,omitempty"`
	ControlVectorScale *float64     `yaml:"control_vector_scale,omitempty" json:"control_vector_scale,omitempty"`
	ControlLayerStart  *int         `yaml:"control_layer_start,omitempty" json:"control_layer_start,omitempty"`
	ControlLayerEnd    *int         `yaml:"control_layer_end,omitempty" json:"control_layer_end,omitempty"`
	ExtraServerArgs    []string          `yaml:"extra_server_args,omitempty" json:"extra_server_args,omitempty"`
	ExtraEngineArgs    []string          `yaml:"extra_engine_args,omitempty" json:"extra_engine_args,omitempty"`
	ExtraEnv           map[string]string `yaml:"extra_env,omitempty" json:"extra_env,omitempty"`
}

// ProfileGenerationConfig configures default mode, thinking effort, and sampling.
type ProfileGenerationConfig struct {
	DefaultMode  RoleName                        `yaml:"default_mode,omitempty" json:"default_mode,omitempty"`
	Effort       EffortLevel                     `yaml:"effort,omitempty" json:"effort,omitempty"`
	MaxTokens    int                             `yaml:"max_tokens,omitempty" json:"max_tokens,omitempty"`
	MaxToolSteps *int                            `yaml:"max_tool_steps,omitempty" json:"max_tool_steps,omitempty"`
	Temperature  *float64                        `yaml:"temperature,omitempty" json:"temperature,omitempty"`
	AllowedTools []string                        `yaml:"allowed_tools,omitempty" json:"allowed_tools,omitempty"`
	Roles        map[RoleName]ProfileRoleOverride `yaml:"roles,omitempty" json:"roles,omitempty"`
}

// ProfileRoleOverride selectively overrides a single role's binding.
type ProfileRoleOverride struct {
	Provider     string      `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model        string      `yaml:"model,omitempty" json:"model,omitempty"`
	Effort       EffortLevel `yaml:"effort,omitempty" json:"effort,omitempty"`
	MaxTokens    int         `yaml:"max_tokens,omitempty" json:"max_tokens,omitempty"`
	MaxToolSteps *int        `yaml:"max_tool_steps,omitempty" json:"max_tool_steps,omitempty"`
	Temperature  *float64    `yaml:"temperature,omitempty" json:"temperature,omitempty"`
	AllowedTools []string    `yaml:"allowed_tools,omitempty" json:"allowed_tools,omitempty"`
}

// ProfilePromptsConfig injects custom system prompts, rules, and persistent skills.
type ProfilePromptsConfig struct {
	Mode             string   `yaml:"mode,omitempty" json:"mode,omitempty"` // append (default) | replace
	SystemPrompt     string   `yaml:"system_prompt,omitempty" json:"system_prompt,omitempty"`
	SystemPromptFile string   `yaml:"system_prompt_file,omitempty" json:"system_prompt_file,omitempty"`
	Rules            []string `yaml:"rules,omitempty" json:"rules,omitempty"`
	RuleFiles        []string `yaml:"rule_files,omitempty" json:"rule_files,omitempty"`
	AutoSkills       []string `yaml:"auto_skills,omitempty" json:"auto_skills,omitempty"`
}

// DefaultUserProfilesDir returns the user-global profiles directory
// (~/.config/lostra/profiles).
func DefaultUserProfilesDir() string {
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		return filepath.Join(cfgDir, "lostra", "profiles")
	}
	return RepoProfilesDir()
}

// RepoProfilesDir returns the primary profiles/ directory inside the lostra repo.
func RepoProfilesDir() string {
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
			exe = resolved
		}
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "profiles"),
			filepath.Join(exeDir, "..", "profiles"),
			filepath.Join(exeDir, "..", "..", "profiles"),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "profiles"))
	}
	candidates = append(candidates, "/usr/local/share/lostra/profiles")

	for _, c := range candidates {
		clean := filepath.Clean(c)
		if info, err := os.Stat(clean); err == nil && info.IsDir() {
			return clean
		}
	}
	return "/usr/local/share/lostra/profiles"
}

// ProfileSearchDirs returns all profile directories in precedence order (lowest to highest).
func ProfileSearchDirs(cwd string) []string {
	var dirs []string
	add := func(d string) {
		if strings.TrimSpace(d) == "" {
			return
		}
		clean := filepath.Clean(d)
		for _, existing := range dirs {
			if existing == clean {
				return
			}
		}
		dirs = append(dirs, clean)
	}
	add(RepoProfilesDir())
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		add(filepath.Join(cfgDir, "lostra", "profiles"))
	}
	if strings.TrimSpace(cwd) != "" {
		add(filepath.Join(cwd, ".lostra", "profiles"))
	}
	return dirs
}

// DiscoverProfiles scans all profile search directories and default external
// model stores, returning sorted profiles (higher-precedence YAML presets win).
func DiscoverProfiles(cwd string) ([]Profile, error) {
	return DiscoverProfilesWithStores(cwd, DefaultModelStoresConfig())
}

// DiscoverProfilesWithStores scans all profile search directories plus any
// configured external model store directories (e.g. model_stores.ninfer) for
// drop-in artifacts not already covered by explicit YAML presets.
func DiscoverProfilesWithStores(cwd string, stores ModelStoresConfig) ([]Profile, error) {
	byName := make(map[string]Profile)
	coveredArtifacts := make(map[string]struct{})
	for _, dir := range ProfileSearchDirs(cwd) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			p, lErr := LoadProfileFile(filepath.Join(dir, e.Name()))
			if lErr != nil {
				continue
			}
			byName[strings.ToLower(p.Name)] = p
			if storePath := strings.TrimSpace(p.Engine.ModelStoreDir); storePath != "" {
				coveredArtifacts[filepath.Clean(storePath)] = struct{}{}
			}
		}
	}

	for _, autoProf := range discoverNInferStoreProfiles(stores.NInfer, coveredArtifacts) {
		key := strings.ToLower(autoProf.Name)
		if _, exists := byName[key]; !exists {
			byName[key] = autoProf
		}
	}

	out := make([]Profile, 0, len(byName))
	for _, p := range byName {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

func discoverNInferStoreProfiles(dirs []string, covered map[string]struct{}) []Profile {
	var out []Profile
	seenFiles := make(map[string]struct{})
	seenDirs := make(map[string]struct{})

	for _, rawDir := range dirs {
		d := strings.TrimSpace(rawDir)
		if d == "" {
			continue
		}
		cleanDir := filepath.Clean(d)
		if _, dup := seenDirs[cleanDir]; dup {
			continue
		}
		seenDirs[cleanDir] = struct{}{}

		entries, err := os.ReadDir(cleanDir)
		if err != nil {
			continue
		}
		var candidates []string
		for _, e := range entries {
			full := filepath.Join(cleanDir, e.Name())
			if !e.IsDir() {
				if strings.HasSuffix(strings.ToLower(e.Name()), ".ninfer") {
					candidates = append(candidates, full)
				}
				continue
			}
			subEntries, sErr := os.ReadDir(full)
			if sErr != nil {
				continue
			}
			for _, se := range subEntries {
				if !se.IsDir() && strings.HasSuffix(strings.ToLower(se.Name()), ".ninfer") {
					candidates = append(candidates, filepath.Join(full, se.Name()))
				}
			}
		}
		sort.Strings(candidates)
		for _, path := range candidates {
			cleanPath := filepath.Clean(path)
			if _, ok := covered[cleanPath]; ok {
				continue
			}
			if _, ok := covered[filepath.Dir(cleanPath)]; ok {
				continue
			}
			if _, ok := seenFiles[cleanPath]; ok {
				continue
			}
			seenFiles[cleanPath] = struct{}{}

			slug := slugifyArtifactName(strings.TrimSuffix(filepath.Base(cleanPath), filepath.Ext(cleanPath)))
			def := DefaultLaunchConfigForKind(ProviderNInfer)
			lim := def.Limits
			vis := true
			temp := 0.6
			out = append(out, Profile{
				Name:        "ninfer-" + slug,
				Description: fmt.Sprintf("Auto-discovered NInfer artifact (%s)", filepath.Base(cleanPath)),
				SourcePath:  cleanPath,
				Engine: ProfileEngineConfig{
					Provider:      "ninfer-" + slug,
					Kind:          ProviderNInfer,
					BaseURL:       "http://127.0.0.1:18090/v1",
					Model:         slug,
					ModelStoreDir: cleanPath,
					EngineBin:     "ninfer-serve",
					Host:          "127.0.0.1",
					Port:          18090,
					Vision:        &vis,
				},
				Limits: &lim,
				Generation: ProfileGenerationConfig{
					DefaultMode: RoleBuild,
					Effort:      EffortMedium,
					MaxTokens:   16384,
					Temperature: &temp,
				},
				UI: &UIConfig{Theme: "high-contrast"},
			})
		}
	}
	return out
}

func slugifyArtifactName(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.' {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-.")
}

// LoadProfileFile parses and normalizes a YAML profile file.
func LoadProfileFile(path string) (Profile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Profile{}, fmt.Errorf("profile: read %s: %w", path, err)
	}
	var p Profile
	if err := yaml.Unmarshal(data, &p); err != nil {
		return Profile{}, fmt.Errorf("profile: parse %s: %w", path, err)
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		base := filepath.Base(path)
		p.Name = strings.TrimSuffix(base, filepath.Ext(base))
	}
	p.SourcePath = path
	if p.Limits != nil && p.Limits.VRAMMaxBudgetMiB == 0 && p.Limits.VRAMMaxBudgetGB > 0 {
		p.Limits.VRAMMaxBudgetMiB = p.Limits.EffectiveVRAMMaxBudgetMiB()
	}
	return p, nil
}

// FindProfile resolves a profile by exact file path or by name across ProfileSearchDirs
// and DefaultModelStoresConfig.
func FindProfile(cwd, nameOrPath string) (Profile, error) {
	return FindProfileWithStores(cwd, DefaultModelStoresConfig(), nameOrPath)
}

// FindProfileWithStores resolves a profile by exact file path, YAML preset name,
// or auto-discovered artifact profile inside stores.
func FindProfileWithStores(cwd string, stores ModelStoresConfig, nameOrPath string) (Profile, error) {
	q := strings.TrimSpace(nameOrPath)
	if q == "" {
		return Profile{}, errors.New("profile: name is required")
	}
	if info, err := os.Stat(q); err == nil && !info.IsDir() {
		return LoadProfileFile(q)
	}
	norm := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(q, ".yaml"), ".yml"))
	profiles, err := DiscoverProfilesWithStores(cwd, stores)
	if err != nil {
		return Profile{}, err
	}
	for _, p := range profiles {
		if strings.ToLower(p.Name) == norm {
			return p, nil
		}
	}
	return Profile{}, fmt.Errorf("profile %q not found", nameOrPath)
}

// ApplyProfile overlays a Profile onto cfg and validates the resulting configuration.
func ApplyProfile(cfg *Config, p Profile) error {
	if cfg == nil {
		return errors.New("profile: nil config")
	}
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]ProviderConfig)
	}
	if cfg.Roles == nil {
		cfg.Roles = make(map[RoleName]RoleConfig)
	}

	provName := strings.TrimSpace(p.Engine.Provider)
	if provName == "" {
		if rc, ok := cfg.Roles[RoleBuild]; ok && rc.Provider != "" {
			provName = rc.Provider
		} else {
			provName = DefaultProviderName
		}
	}

	prov, exists := cfg.Providers[provName]
	if !exists {
		prov = ProviderConfig{
			Kind:              ProviderUnbiasedStrata,
			BaseURL:           "http://127.0.0.1:18090/v1",
			TimeoutMs:         180000,
			ContextWindow:     131072,
			SupportsReasoning: true,
			SingleSlot:        true,
		}
		if p.Engine.Kind != "" {
			prov.Kind = p.Engine.Kind
		}
	}
	if p.Engine.Kind != "" {
		prov.Kind = p.Engine.Kind
	}
	if prov.Kind == ProviderLocalOpenAI && !exists {
		prov.SingleSlot = false
	}
	if p.Engine.TimeoutMs > 0 {
		prov.TimeoutMs = p.Engine.TimeoutMs
	}
	if p.Engine.ContextWindow > 0 {
		prov.ContextWindow = p.Engine.ContextWindow
	}
	if prov.Kind == ProviderUnbiasedStrata || prov.Kind == ProviderLlamaCpp || prov.Kind == ProviderNInfer || prov.Kind == ProviderLocalOpenAI {
		if prov.Strata == nil || prov.Strata.Kind != prov.Kind {
			def := DefaultLaunchConfigForKind(prov.Kind)
			prov.Strata = &def
		}
		sc := *prov.Strata
		sc.Kind = prov.Kind
		if p.Engine.ModelStoreDir != "" {
			sc.ModelStoreDir = p.Engine.ModelStoreDir
		}
		if p.Engine.ConfigFile != "" {
			sc.ConfigFile = p.Engine.ConfigFile
		}
		if p.Engine.FrontendBin != "" {
			sc.FrontendBin = p.Engine.FrontendBin
		}
		if p.Engine.EngineBin != "" {
			sc.EngineBin = p.Engine.EngineBin
		}
		if p.Engine.LibDir != "" {
			sc.LibDir = p.Engine.LibDir
		}
		if p.Engine.ExpertProfile != "" {
			sc.ExpertProfile = p.Engine.ExpertProfile
		}
		if p.Engine.Host != "" {
			sc.Host = p.Engine.Host
		}
		if p.Engine.Port > 0 {
			sc.Port = p.Engine.Port
		}
		if p.Engine.BaseURL != "" && p.Engine.Host == "" && p.Engine.Port == 0 {
			if u, uErr := url.Parse(strings.TrimSpace(p.Engine.BaseURL)); uErr == nil {
				if h := u.Hostname(); h != "" {
					sc.Host = h
				}
				if ps := u.Port(); ps != "" {
					if pn, pErr := strconv.Atoi(ps); pErr == nil && pn > 0 {
						sc.Port = pn
					}
				}
			}
		}
		if p.Engine.Model != "" {
			sc.Alias = p.Engine.Model
		}
		if p.Engine.Vision != nil {
			sc.Vision = *p.Engine.Vision
		}
		if p.Engine.ControlVectorScale != nil {
			sc.ControlVectorScale = *p.Engine.ControlVectorScale
		}
		if p.Engine.ControlLayerStart != nil {
			sc.ControlLayerStart = *p.Engine.ControlLayerStart
		}
		if p.Engine.ControlLayerEnd != nil {
			sc.ControlLayerEnd = *p.Engine.ControlLayerEnd
		}
		if len(p.Engine.ExtraServerArgs) > 0 {
			sc.ExtraServerArgs = append([]string(nil), p.Engine.ExtraServerArgs...)
		}
		if len(p.Engine.ExtraEngineArgs) > 0 {
			sc.ExtraEngineArgs = append([]string(nil), p.Engine.ExtraEngineArgs...)
		}
		if len(p.Engine.ExtraEnv) > 0 {
			clonedEnv := make(map[string]string, len(sc.ExtraEnv)+len(p.Engine.ExtraEnv))
			for k, v := range sc.ExtraEnv {
				clonedEnv[k] = v
			}
			for k, v := range p.Engine.ExtraEnv {
				clonedEnv[k] = v
			}
			sc.ExtraEnv = clonedEnv
		}
		if p.Limits != nil {
			lim := *p.Limits
			if lim.VRAMMaxBudgetMiB == 0 && lim.VRAMMaxBudgetGB > 0 {
				lim.VRAMMaxBudgetMiB = lim.EffectiveVRAMMaxBudgetMiB()
			}
			sc.Limits = lim
			if lim.MaxContext > 0 && p.Engine.ContextWindow == 0 {
				prov.ContextWindow = lim.MaxContext
			}
		}
		prov.Strata = &sc
	} else if p.Limits != nil && p.Limits.MaxContext > 0 && p.Engine.ContextWindow == 0 {
		prov.ContextWindow = p.Limits.MaxContext
	}

	if p.Engine.BaseURL != "" {
		prov.BaseURL = strings.TrimRight(p.Engine.BaseURL, "/")
	} else if p.Engine.Host != "" || p.Engine.Port > 0 {
		host := p.Engine.Host
		if host == "" {
			host = "127.0.0.1"
		}
		port := p.Engine.Port
		if port <= 0 && prov.Strata != nil {
			port = prov.Strata.Port
		}
		if port > 0 {
			prov.BaseURL = fmt.Sprintf("http://%s:%d/v1", host, port)
		}
	}
	cfg.Providers[provName] = prov

	// Apply engine/model & generation defaults across roles.
	for _, rn := range []RoleName{RoleBuild, RolePlan, RoleYeet, RoleExplore} {
		rc, ok := cfg.Roles[rn]
		if !ok {
			continue
		}
		if p.Engine.Provider != "" || !exists {
			rc.Provider = provName
		}
		if p.Engine.Model != "" {
			rc.Model = p.Engine.Model
		}
		if p.Generation.Effort != "" && rn != RoleExplore {
			rc.Effort = p.Generation.Effort
		}
		if p.Generation.MaxTokens > 0 && rn != RoleExplore {
			rc.MaxTokens = p.Generation.MaxTokens
		}
		if p.Generation.Temperature != nil && rn != RoleExplore {
			rc.Temperature = *p.Generation.Temperature
		}
		if len(p.Generation.AllowedTools) > 0 && (rn == RoleBuild || rn == RoleYeet) {
			rc.AllowedTools = append([]string(nil), p.Generation.AllowedTools...)
		}
		cfg.Roles[rn] = rc
	}
	for rn, ov := range p.Generation.Roles {
		rc := cfg.Roles[rn]
		if ov.Provider != "" {
			rc.Provider = ov.Provider
		}
		if ov.Model != "" {
			rc.Model = ov.Model
		}
		if ov.Effort != "" {
			rc.Effort = ov.Effort
		}
		if ov.MaxTokens > 0 {
			rc.MaxTokens = ov.MaxTokens
		}
		if ov.MaxToolSteps != nil {
			rc.MaxToolSteps = *ov.MaxToolSteps
		}
		if ov.Temperature != nil {
			rc.Temperature = *ov.Temperature
		}
		if len(ov.AllowedTools) > 0 {
			rc.AllowedTools = append([]string(nil), ov.AllowedTools...)
		}
		if rn == RolePlan || rn == RoleExplore {
			rc.ReadOnly = true
		}
		cfg.Roles[rn] = rc
	}

	if p.Generation.DefaultMode != "" {
		cfg.DefaultRole = p.Generation.DefaultMode
	}
	if p.Generation.MaxToolSteps != nil {
		cfg.MaxToolSteps = *p.Generation.MaxToolSteps
	}
	if p.UI != nil {
		if p.UI.FPS > 0 {
			cfg.UI.FPS = p.UI.FPS
		}
		if p.UI.Theme != "" {
			cfg.UI.Theme = p.UI.Theme
		}
		if p.UI.DiffMode != "" {
			cfg.UI.DiffMode = p.UI.DiffMode
		}
	}
	if p.Vision != nil {
		cfg.Vision = *p.Vision
	}
	if p.Web != nil {
		cfg.Web = *p.Web
	}
	if len(p.Permissions) > 0 {
		cfg.Permissions = append([]PermissionRule(nil), p.Permissions...)
	}

	cfg.ActiveProfile = p.Name
	cfg.ProfilePrompts = p.Prompts
	if p.SourcePath != "" {
		cfg.ProfileDir = filepath.Dir(p.SourcePath)
	}
	return cfg.Validate()
}

// SnapshotProfile builds a saveable Profile from the current live Config.
func SnapshotProfile(cfg Config, name, description string, activeRole RoleName) Profile {
	if activeRole == "" {
		activeRole = RoleBuild
	}
	rc := cfg.Roles[activeRole]
	provName := rc.Provider
	if provName == "" {
		provName = DefaultProviderName
	}
	prov := cfg.Providers[provName]

	temp := rc.Temperature
	p := Profile{
		Name:        strings.TrimSpace(name),
		Description: strings.TrimSpace(description),
		Engine: ProfileEngineConfig{
			Provider:      provName,
			Kind:          prov.Kind,
			BaseURL:       prov.BaseURL,
			TimeoutMs:     prov.TimeoutMs,
			ContextWindow: prov.ContextWindow,
			Model:         rc.Model,
		},
		Generation: ProfileGenerationConfig{
			DefaultMode: activeRole,
			Effort:      rc.Effort,
			MaxTokens:   rc.MaxTokens,
			Temperature: &temp,
		},
		Prompts: cfg.ProfilePrompts,
		UI: &UIConfig{
			FPS:              cfg.UI.FPS,
			Theme:            cfg.UI.Theme,
			DiffMode:         cfg.UI.DiffMode,
			AutoExpandDrawer: cfg.UI.AutoExpandDrawer,
			Mouse:            cfg.UI.Mouse,
		},
	}
	if prov.Strata != nil {
		sc := prov.Strata
		lim := sc.Limits
		vis := sc.Vision
		cvec := sc.ControlVectorScale
		cls := sc.ControlLayerStart
		cle := sc.ControlLayerEnd
		p.Engine.ModelStoreDir = sc.ModelStoreDir
		p.Engine.ConfigFile = sc.ConfigFile
		p.Engine.FrontendBin = sc.FrontendBin
		p.Engine.EngineBin = sc.EngineBin
		p.Engine.LibDir = sc.LibDir
		p.Engine.Host = sc.Host
		p.Engine.Port = sc.Port
		p.Engine.Vision = &vis
		p.Engine.ControlVectorScale = &cvec
		p.Engine.ControlLayerStart = &cls
		p.Engine.ControlLayerEnd = &cle
		if len(sc.ExtraServerArgs) > 0 {
			p.Engine.ExtraServerArgs = append([]string(nil), sc.ExtraServerArgs...)
		}
		if len(sc.ExtraEngineArgs) > 0 {
			p.Engine.ExtraEngineArgs = append([]string(nil), sc.ExtraEngineArgs...)
		}
		if len(sc.ExtraEnv) > 0 {
			clonedEnv := make(map[string]string, len(sc.ExtraEnv))
			for k, v := range sc.ExtraEnv {
				clonedEnv[k] = v
			}
			p.Engine.ExtraEnv = clonedEnv
		}
		p.Limits = &lim
	}
	return p
}

// SaveProfile writes a Profile YAML file into dir (defaults to DefaultUserProfilesDir()).
func SaveProfile(dir string, p Profile) (string, error) {
	if strings.TrimSpace(p.Name) == "" {
		return "", errors.New("profile: name is required")
	}
	if strings.TrimSpace(dir) == "" {
		dir = DefaultUserProfilesDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("profile: mkdir %s: %w", dir, err)
	}
	safeName := strings.ReplaceAll(strings.TrimSpace(p.Name), string(filepath.Separator), "-")
	outPath := filepath.Join(dir, safeName+".yaml")
	data, err := yaml.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("profile: marshal yaml: %w", err)
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		return "", fmt.Errorf("profile: write %s: %w", outPath, err)
	}
	return outPath, nil
}

// SaveActiveProfileName persists active_profile into path while preserving other config keys.
func SaveActiveProfileName(path, profileName string) error {
	if strings.TrimSpace(path) == "" {
		path = DefaultUserConfigPath()
	}
	root := make(map[string]any)
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		_ = yaml.Unmarshal(data, &root)
	}
	root["active_profile"] = strings.TrimSpace(profileName)
	out, err := yaml.Marshal(root)
	if err != nil {
		return fmt.Errorf("config: encode active_profile: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("config: mkdir %s: %w", filepath.Dir(path), err)
	}
	return os.WriteFile(path, out, 0o644)
}
