package runtime

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"lostra/internal/config"
	"lostra/internal/contextmgr"
	"lostra/internal/engine"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/skills"
)

// ActiveRole returns the current role name and its live configuration.
func (r *Runtime) ActiveRole() (config.RoleName, config.RoleConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeRole, r.roleConfigs[r.activeRole]
}

// AvailableProviders returns sorted provider names configured for hot-swapping.
func (r *Runtime) AvailableProviders() []string {
	names := make([]string, 0, len(r.cfg.Providers))
	for name := range r.cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// SetRole switches the active role (Plan <-> Build) without clearing history.
func (r *Runtime) SetRole(ctx context.Context, target config.RoleName) error {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	rc, ok := r.roleConfigs[target]
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("runtime: unknown role %q", target)
	}
	if target == config.RolePlan || target == config.RoleExplore {
		rc.ReadOnly = true
		r.roleConfigs[target] = rc
	}
	from := r.activeRole
	r.activeRole = target
	r.mu.Unlock()

	if r.bus != nil && from != target {
		env, err := event.NewEnvelope(r.sessionID, "", event.TypeRoleSwitch, event.RoleSwitchPayload{
			FromRole: string(from),
			ToRole:   string(target),
			Provider: rc.Provider,
			Model:    rc.Model,
			Effort:   string(rc.Effort),
			ReadOnly: rc.ReadOnly,
		})
		if err != nil {
			return err
		}
		_, err = r.bus.Publish(ctx, env)
		return err
	}
	return nil
}

// ToggleRole switches between Plan (read-only) and Build (read/write).
func (r *Runtime) ToggleRole(ctx context.Context) (config.RoleName, error) {
	r.mu.Lock()
	cur := r.activeRole
	r.mu.Unlock()

	next := config.RolePlan
	if cur == config.RolePlan {
		next = config.RoleBuild
	}
	if err := r.SetRole(ctx, next); err != nil {
		return cur, err
	}
	return next, nil
}

// HotSwapModelEffort updates the active role's provider, model, and thinking
// effort mid-session without losing conversation state.
func (r *Runtime) HotSwapModelEffort(ctx context.Context, provider, model string, effort config.EffortLevel) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := r.cfg.Providers[provider]; !ok {
		return fmt.Errorf("runtime: unknown provider %q", provider)
	}
	if model == "" {
		return fmt.Errorf("runtime: model cannot be empty")
	}
	switch effort {
	case config.EffortOff, config.EffortLow, config.EffortMedium, config.EffortHigh, config.EffortXHigh:
	default:
		return fmt.Errorf("runtime: invalid effort %q", effort)
	}

	r.mu.Lock()
	role := r.activeRole
	rc := r.roleConfigs[role]
	fromProv, fromModel, fromEffort := rc.Provider, rc.Model, string(rc.Effort)
	rc.Provider = provider
	rc.Model = model
	rc.Effort = effort
	r.roleConfigs[role] = rc
	r.mu.Unlock()

	if r.bus != nil {
		env, err := event.NewEnvelope(r.sessionID, "", event.TypeModelSwitch, event.ModelSwitchPayload{
			Role:         string(role),
			FromProvider: fromProv,
			FromModel:    fromModel,
			FromEffort:   fromEffort,
			ToProvider:   provider,
			ToModel:      model,
			ToEffort:     string(effort),
		})
		if err != nil {
			return err
		}
		_, err = r.bus.Publish(ctx, env)
		return err
	}
	return nil
}

// ContextPills returns a snapshot of all active context pills.
func (r *Runtime) ContextPills() []event.ContextPill {
	if r.ctxMgr == nil {
		return nil
	}
	return r.ctxMgr.Pills()
}

// CycleMode cycles TAB-controlled modes: default (RoleBuild) -> PLAN (RolePlan)
// -> YEET (RoleYeet) -> default (RoleBuild).
func (r *Runtime) CycleMode(ctx context.Context) (config.RoleName, error) {
	r.mu.Lock()
	cur := r.activeRole
	r.mu.Unlock()

	var next config.RoleName
	switch cur {
	case config.RoleBuild:
		next = config.RolePlan
	case config.RolePlan:
		if _, ok := r.roleConfigs[config.RoleYeet]; ok {
			next = config.RoleYeet
		} else {
			next = config.RoleBuild
		}
	default:
		next = config.RoleBuild
	}
	if err := r.SetRole(ctx, next); err != nil {
		return cur, err
	}
	return next, nil
}

// AvailableSkills returns all discovered skills (embedded, user, workspace).
func (r *Runtime) AvailableSkills() []skills.Skill {
	return skills.Discover(r.cwd)
}

// ActivateSkill persistently activates a named skill for the session.
func (r *Runtime) ActivateSkill(ctx context.Context, name string) (event.ContextPill, bool) {
	if r.ctxMgr == nil {
		return event.ContextPill{}, false
	}
	sk, ok := skills.Find(r.cwd, name)
	if !ok {
		return event.ContextPill{}, false
	}
	pill := r.ctxMgr.ActivateSkill(sk)
	r.publishPillUpdate(ctx, "upsert", pill)
	r.publishBudgetTelemetry(ctx)
	return pill, true
}

// PinContextFile pins a workspace file (or activates an @skill) into the context pill bar.
func (r *Runtime) PinContextFile(ctx context.Context, relPath string) error {
	if r.ctxMgr == nil {
		return nil
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(relPath, "@"))
	if sk, ok := skills.Find(r.cwd, trimmed); ok {
		pill := r.ctxMgr.ActivateSkill(sk)
		r.publishPillUpdate(ctx, "upsert", pill)
		r.publishBudgetTelemetry(ctx)
		return nil
	}
	pill, err := r.ctxMgr.PinFile(relPath)
	if err != nil {
		return err
	}
	r.publishPillUpdate(ctx, "upsert", pill)
	r.publishBudgetTelemetry(ctx)
	return nil
}

// RefreshContextPill reloads a rule or file pill from disk.
func (r *Runtime) RefreshContextPill(ctx context.Context, id string) error {
	if r.ctxMgr == nil {
		return nil
	}
	pill, err := r.ctxMgr.RefreshPill(id)
	if err != nil {
		return err
	}
	r.publishPillUpdate(ctx, "refresh", pill)
	r.publishBudgetTelemetry(ctx)
	return nil
}

// DropContextPill removes a pill from the context bar.
func (r *Runtime) DropContextPill(ctx context.Context, id string) error {
	if r.ctxMgr == nil {
		return nil
	}
	pill, ok := r.ctxMgr.DropPill(id)
	if !ok {
		return nil
	}
	r.publishPillUpdate(ctx, "remove", pill)
	r.publishBudgetTelemetry(ctx)
	return nil
}

// Compact summarizes older turns and verbose tool outputs into a structured
// <session_handoff> checkpoint while preserving pinned context and recent turns.
// If a turn is actively streaming or wedged, it cancels the active stream first
// so compaction never leaves the chat stuck.
func (r *Runtime) Compact(ctx context.Context, keepRecentTurns int) (contextmgr.CompactionOutcome, error) {
	return r.compactHistory(ctx, keepRecentTurns, true)
}

func (r *Runtime) compactHistory(ctx context.Context, keepRecentTurns int, cancelActive bool) (contextmgr.CompactionOutcome, error) {
	return r.runCompaction(ctx, cancelActive, func(hist []llm.Message) (contextmgr.CompactionOutcome, []llm.Message) {
		return r.ctxMgr.Compact(hist, keepRecentTurns)
	})
}

func (r *Runtime) compactToTarget(ctx context.Context, contextWindow, extraPromptTokens int, targetPercent float64, cancelActive bool) (contextmgr.CompactionOutcome, error) {
	return r.runCompaction(ctx, cancelActive, func(hist []llm.Message) (contextmgr.CompactionOutcome, []llm.Message) {
		return r.ctxMgr.CompactToTarget(hist, contextWindow, extraPromptTokens, targetPercent)
	})
}

func (r *Runtime) runCompaction(ctx context.Context, cancelActive bool, fn func([]llm.Message) (contextmgr.CompactionOutcome, []llm.Message)) (contextmgr.CompactionOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.ctxMgr == nil {
		return contextmgr.CompactionOutcome{}, fmt.Errorf("runtime: context manager unavailable")
	}

	if cancelActive {
		r.mu.Lock()
		wasStreaming := r.streaming
		cancel := r.activeCancel
		r.mu.Unlock()
		if wasStreaming && cancel != nil {
			cancel()
			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				r.mu.Lock()
				stillStreaming := r.streaming
				r.mu.Unlock()
				if !stillStreaming {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}

	r.mu.Lock()
	outcome, compactedHistory := fn(r.history)
	r.history = compactedHistory
	r.mu.Unlock()

	r.publishCompactionOutcome(ctx, outcome)
	return outcome, nil
}

func (r *Runtime) publishCompactionOutcome(ctx context.Context, outcome contextmgr.CompactionOutcome) {
	if r.bus == nil || outcome.Summary == "" {
		return
	}
	env, err := event.NewEnvelope(r.sessionID, "", event.TypeCompaction, event.CompactionPayload{
		CompactionID: outcome.CompactionID,
		Summary:      outcome.Summary,
		KeptTurns:    outcome.KeptTurns,
		TokensBefore: outcome.TokensBefore,
		TokensAfter:  outcome.TokensAfter,
	})
	if err == nil {
		_, _ = r.bus.Publish(ctx, env)
	}
	for _, p := range r.ctxMgr.Pills() {
		if p.Kind == "handoff" {
			r.publishPillUpdate(ctx, "upsert", p)
		}
	}
	r.publishBudgetTelemetry(ctx)
	r.saveSessionMeta()
}

// AvailableProfiles returns all YAML presets discovered across repo profiles/,
// user ~/.config/lostra/profiles/, workspace .lostra/profiles/, and configured model stores.
func (r *Runtime) AvailableProfiles() ([]config.Profile, error) {
	r.mu.Lock()
	stores := r.cfg.ModelStores
	r.mu.Unlock()
	return config.DiscoverProfilesWithStores(r.cwd, stores)
}

// ApplyProfile switches engine, model, limits, generation settings, and
// system prompts/rules to the named YAML or model-store profile mid-session.
func (r *Runtime) ApplyProfile(ctx context.Context, name string, restartEngine bool) (config.Profile, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	stores := r.cfg.ModelStores
	r.mu.Unlock()
	prof, err := config.FindProfileWithStores(r.cwd, stores, name)
	if err != nil {
		return config.Profile{}, err
	}

	r.mu.Lock()
	nextCfg := cloneConfigForProfile(r.cfg)
	if err := config.ApplyProfile(&nextCfg, prof); err != nil {
		r.mu.Unlock()
		return config.Profile{}, err
	}

	roleConfigs := make(map[config.RoleName]config.RoleConfig, len(nextCfg.Roles))
	for k, v := range nextCfg.Roles {
		rc := v
		rc.AllowedTools = append([]string(nil), v.AllowedTools...)
		if k == config.RolePlan || k == config.RoleExplore {
			rc.ReadOnly = true
		}
		roleConfigs[k] = rc
	}
	prevRole := r.activeRole
	prevRC := r.roleConfigs[prevRole]
	nextRole := prevRole
	if prof.Generation.DefaultMode != "" {
		if _, ok := roleConfigs[prof.Generation.DefaultMode]; ok {
			nextRole = prof.Generation.DefaultMode
		}
	}
	nextRC := roleConfigs[nextRole]

	r.cfg = nextCfg
	r.roleConfigs = roleConfigs
	r.activeRole = nextRole
	sup := r.supervisor
	newEngineCfg := activeEngineConfig(nextCfg, nextRC)
	if newEngineCfg != nil {
		if sup == nil {
			sup = engine.NewSupervisor(*newEngineCfg, r.bus, r.sessionID, r.prober)
			r.supervisor = sup
		} else {
			_ = sup.UpdateConfig(*newEngineCfg)
		}
	}
	r.mu.Unlock()

	if r.bus != nil && nextRole != prevRole {
		if env, eErr := event.NewEnvelope(r.sessionID, "", event.TypeRoleSwitch, event.RoleSwitchPayload{
			FromRole: string(prevRole),
			ToRole:   string(nextRole),
			Provider: nextRC.Provider,
			Model:    nextRC.Model,
			Effort:   string(nextRC.Effort),
			ReadOnly: nextRC.ReadOnly,
		}); eErr == nil {
			_, _ = r.bus.Publish(ctx, env)
		}
	}
	if r.bus != nil && (nextRC.Provider != prevRC.Provider || nextRC.Model != prevRC.Model || nextRC.Effort != prevRC.Effort) {
		if env, eErr := event.NewEnvelope(r.sessionID, "", event.TypeModelSwitch, event.ModelSwitchPayload{
			Role:         string(nextRole),
			FromProvider: prevRC.Provider,
			FromModel:    prevRC.Model,
			FromEffort:   string(prevRC.Effort),
			ToProvider:   nextRC.Provider,
			ToModel:      nextRC.Model,
			ToEffort:     string(nextRC.Effort),
		}); eErr == nil {
			_, _ = r.bus.Publish(ctx, env)
		}
	}

	r.applyProfilePrompts(ctx, prof.Name, filepath.Dir(prof.SourcePath), prof.Prompts)

	if restartEngine && sup != nil && newEngineCfg != nil {
		if _, _, sErr := sup.ApplyLimitsAndRestart(ctx, newEngineCfg.Limits); sErr != nil {
			return prof, sErr
		}
	} else if sup != nil {
		_ = r.handleEngineCommand(ctx, "status")
	}
	return prof, nil
}

// SaveCurrentProfile writes the current live engine, model, limits, prompts,
// and UI theme as a named YAML profile in the user's profiles directory (~/.config/lostra/profiles/).
func (r *Runtime) SaveCurrentProfile(_ context.Context, name, description string) (string, error) {
	r.mu.Lock()
	cfgSnap := cloneConfigForProfile(r.cfg)
	for k, rc := range r.roleConfigs {
		cfgSnap.Roles[k] = rc
	}
	active := r.activeRole
	if r.supervisor != nil {
		sc := r.supervisor.Config()
		if p, ok := cfgSnap.Providers[cfgSnap.Roles[active].Provider]; ok && p.Strata != nil {
			p.Strata = &sc
			cfgSnap.Providers[cfgSnap.Roles[active].Provider] = p
		}
	}
	r.mu.Unlock()

	prof := config.SnapshotProfile(cfgSnap, name, description, active)
	return config.SaveProfile("", prof)
}

// SetProfileSystemPrompt updates the active session's custom system prompt live.
func (r *Runtime) SetProfileSystemPrompt(ctx context.Context, promptText string) {
	r.mu.Lock()
	r.cfg.ProfilePrompts.SystemPrompt = strings.TrimSpace(promptText)
	name := r.cfg.ActiveProfile
	if name == "" {
		name = "session"
	}
	prompts := r.cfg.ProfilePrompts
	dir := r.cfg.ProfileDir
	r.mu.Unlock()
	r.applyProfilePrompts(ctx, name, dir, prompts)
}

// AddProfileRule appends a custom rule bullet to the active session's profile rules.
func (r *Runtime) AddProfileRule(ctx context.Context, ruleText string) {
	tr := strings.TrimSpace(ruleText)
	if tr == "" {
		return
	}
	r.mu.Lock()
	r.cfg.ProfilePrompts.Rules = append(r.cfg.ProfilePrompts.Rules, tr)
	name := r.cfg.ActiveProfile
	if name == "" {
		name = "session"
	}
	prompts := r.cfg.ProfilePrompts
	dir := r.cfg.ProfileDir
	r.mu.Unlock()
	r.applyProfilePrompts(ctx, name, dir, prompts)
}

func (r *Runtime) applyProfilePrompts(ctx context.Context, profileName, baseDir string, prompts config.ProfilePromptsConfig) {
	if r.ctxMgr == nil {
		return
	}
	// Remove any prior profile pill before upserting the new one.
	for _, p := range r.ctxMgr.Pills() {
		if p.Kind == "profile" {
			if dropped, ok := r.ctxMgr.DropPill(p.ID); ok {
				r.publishPillUpdate(ctx, "remove", dropped)
			}
		}
	}
	if pill := r.ctxMgr.SetProfilePrompts(profileName, baseDir, prompts); pill != nil {
		r.publishPillUpdate(ctx, "upsert", *pill)
	}
	for _, skName := range prompts.AutoSkills {
		r.ActivateSkill(ctx, skName)
	}
	r.publishBudgetTelemetry(ctx)
	r.saveSessionMeta()
}

func activeEngineConfig(cfg config.Config, roleCfg config.RoleConfig) *config.StrataLaunchConfig {
	toLaunch := func(p config.ProviderConfig) *config.StrataLaunchConfig {
		if p.Strata != nil {
			sc := *p.Strata
			if sc.Kind == "" {
				sc.Kind = p.Kind
			}
			return &sc
		}
		if p.Kind == config.ProviderLocalOpenAI {
			sc := config.DefaultLaunchConfigForKind(config.ProviderLocalOpenAI)
			if u, err := url.Parse(strings.TrimSpace(p.BaseURL)); err == nil {
				if h := u.Hostname(); h != "" {
					sc.Host = h
				}
				if ps := u.Port(); ps != "" {
					if pn, pErr := strconv.Atoi(ps); pErr == nil && pn > 0 {
						sc.Port = pn
					}
				}
			}
			sc.Limits.MaxContext = p.ContextWindow
			return &sc
		}
		return nil
	}
	if p, ok := cfg.Providers[roleCfg.Provider]; ok {
		if sc := toLaunch(p); sc != nil {
			return sc
		}
	}
	for _, p := range cfg.Providers {
		if sc := toLaunch(p); sc != nil {
			return sc
		}
	}
	return nil
}

func cloneConfigForProfile(cfg config.Config) config.Config {
	out := cfg
	out.Providers = make(map[string]config.ProviderConfig, len(cfg.Providers))
	for k, v := range cfg.Providers {
		cp := v
		if v.Strata != nil {
			sc := *v.Strata
			sc.ExtraServerArgs = append([]string(nil), v.Strata.ExtraServerArgs...)
			sc.ExtraEngineArgs = append([]string(nil), v.Strata.ExtraEngineArgs...)
			if len(v.Strata.ExtraEnv) > 0 {
				envCopy := make(map[string]string, len(v.Strata.ExtraEnv))
				for ek, ev := range v.Strata.ExtraEnv {
					envCopy[ek] = ev
				}
				sc.ExtraEnv = envCopy
			}
			cp.Strata = &sc
		}
		out.Providers[k] = cp
	}
	out.Roles = make(map[config.RoleName]config.RoleConfig, len(cfg.Roles))
	for k, v := range cfg.Roles {
		rc := v
		rc.AllowedTools = append([]string(nil), v.AllowedTools...)
		out.Roles[k] = rc
	}
	out.Permissions = append([]config.PermissionRule(nil), cfg.Permissions...)
	out.ProfilePrompts.Rules = append([]string(nil), cfg.ProfilePrompts.Rules...)
	out.ProfilePrompts.RuleFiles = append([]string(nil), cfg.ProfilePrompts.RuleFiles...)
	out.ProfilePrompts.AutoSkills = append([]string(nil), cfg.ProfilePrompts.AutoSkills...)
	return out
}

func (r *Runtime) publishPillUpdate(ctx context.Context, action string, pill event.ContextPill) {
	if r.bus == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	env, err := event.NewEnvelope(r.sessionID, "", event.TypeContextPillUpdated, event.ContextPillUpdatedPayload{
		Action: action,
		Pill:   pill,
	})
	if err == nil {
		_, _ = r.bus.Publish(ctx, env)
	}
}

func (r *Runtime) effectiveContextWindow(provCfg config.ProviderConfig) int {
	ctx := provCfg.ContextWindow
	if r.supervisor != nil {
		plan := r.supervisor.LastPlan()
		if plan.EffectiveLimits.MaxContext > 0 && (ctx == 0 || plan.EffectiveLimits.MaxContext < ctx) {
			ctx = plan.EffectiveLimits.MaxContext
		}
	}
	return ctx
}

func (r *Runtime) publishBudgetTelemetry(ctx context.Context) {
	if r.bus == nil || r.ctxMgr == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	roleCfg := r.roleConfigs[r.activeRole]
	provCfg := r.cfg.Providers[roleCfg.Provider]
	hist := append([]llm.Message(nil), r.history...)
	r.mu.Unlock()

	effectiveCtx := r.effectiveContextWindow(provCfg)
	budget := r.ctxMgr.Budget(hist, effectiveCtx)
	env, err := event.NewEnvelope(r.sessionID, "", event.TypeTelemetry, event.TelemetryPayload{
		PromptTokens:   budget.TotalTokens,
		ContextWindow:  budget.ContextWindow,
		ContextPercent: budget.Percent,
		Provider:       roleCfg.Provider,
		Model:          roleCfg.Model,
	})
	if err == nil {
		_, _ = r.bus.Publish(ctx, env)
	}
}
