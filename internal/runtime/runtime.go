// Package runtime orchestrates the async agent loop, prompt queueing,
// immediate steering interrupts, tool execution, shadow checkpoints, and
// /undo + /fork workflows over the event bus.
package runtime

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"lostra/internal/bus"
	"lostra/internal/checkpoint"
	"lostra/internal/clipboard"
	"lostra/internal/config"
	"lostra/internal/contextmgr"
	"lostra/internal/diff"
	"lostra/internal/engine"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/lsp"
	"lostra/internal/mcp"
	"lostra/internal/sessioncrypto"
	"lostra/internal/sessions"
	"lostra/internal/skills"
	"lostra/internal/state"
	"lostra/internal/tools"
	"lostra/internal/web"
)

const (
	maxPinnedFileBytes        = 32 * 1024
	maxHistoryToolOutputBytes = 24 * 1024
)

// Option configures a Runtime instance.
type Option func(*Runtime)

// WithSessionPaths sets the session directory and NDJSON log path used for
// shadow checkpoints and /fork branching.
func WithSessionPaths(sessionDir, storePath string) Option {
	return func(r *Runtime) {
		r.sessionDir = sessionDir
		r.storePath = storePath
	}
}

// WithCheckpoints injects a pre-initialized shadow checkpoint Manager.
func WithCheckpoints(mgr *checkpoint.Manager) Option {
	return func(r *Runtime) {
		r.checkpoints = mgr
	}
}

// WithRegistry overrides the default tool Registry.
func WithRegistry(reg *tools.Registry) Option {
	return func(r *Runtime) {
		if reg != nil {
			r.registry = reg
		}
	}
}

// WithAutoApprove bypasses interactive permission/diff prompts (e.g. headless mode).
func WithAutoApprove(auto bool) Option {
	return func(r *Runtime) {
		r.autoApprove = auto
	}
}

// WithLSPManager injects a pre-configured LSP manager.
func WithLSPManager(mgr *lsp.Manager) Option {
	return func(r *Runtime) {
		r.lspMgr = mgr
	}
}

// WithMCPManager injects a pre-configured MCP manager.
func WithMCPManager(mgr *mcp.Manager) Option {
	return func(r *Runtime) {
		r.mcpMgr = mgr
	}
}

// WithSupervisor injects a pre-configured UnbiasedStrata Supervisor.
func WithSupervisor(sup *engine.Supervisor) Option {
	return func(r *Runtime) {
		r.supervisor = sup
	}
}

// WithSessionCodec attaches a sessioncrypto.Codec for encrypting clipboard
// images and forked session logs.
func WithSessionCodec(codec *sessioncrypto.Codec) Option {
	return func(r *Runtime) {
		r.sessionCodec = codec
	}
}

// QueuedPrompt represents a user instruction waiting in the runtime queue.
type QueuedPrompt struct {
	QueueID     string
	Text        string
	PinnedFiles []string
	Steered     bool
}

// Runtime owns the background turn worker, conversation history, tool loop,
// approval gates, shadow checkpoints, prompt queue, and cancellation handle.
type Runtime struct {
	cfg           config.Config
	bus           *bus.Bus
	streamer      llm.Streamer
	sessionID     string
	cwd           string
	sessionDir    string
	storePath     string
	registry      *tools.Registry
	checkpoints   *checkpoint.Manager
	ctxMgr        *contextmgr.Manager
	lspMgr        *lsp.Manager
	mcpMgr        *mcp.Manager
	supervisor    *engine.Supervisor
	prober        engine.HardwareProber
	sessionAllows *tools.SessionAllowList
	sessionCodec  *sessioncrypto.Codec
	autoApprove   bool

	slotMu       sync.Mutex // Enforces single-slot sequential inference for UnbiasedStrata.
	turnMu       sync.Mutex // Serializes active turn execution against /new session resets.
	mu                 sync.Mutex
	activeRole         config.RoleName
	roleConfigs        map[config.RoleName]config.RoleConfig
	sessionTitle       string
	sessionTitleSource string
	sessionCreatedAt   time.Time
	resumedSession     bool
	history            []llm.Message
	queue        []QueuedPrompt
	streaming    bool
	activeTurnID string
	activeCancel context.CancelFunc
	closed       bool

	gateMu      sync.Mutex
	permWaiters map[string]chan event.PermissionDecisionPayload
	diffWaiters map[string]chan tools.DiffReviewResult

	baseCtx    context.Context
	baseCancel context.CancelFunc
	subMu      sync.Mutex
	subCancels map[string]context.CancelFunc
	subWG      sync.WaitGroup

	wakeCh chan struct{}
	stopCh chan struct{}
	doneCh chan struct{}
}

// New constructs a Runtime and starts its background prompt worker goroutine.
func New(cfg config.Config, b *bus.Bus, streamer llm.Streamer, sessionID, cwd string, opts ...Option) *Runtime {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	roleConfigs := make(map[config.RoleName]config.RoleConfig, len(cfg.Roles))
	for k, v := range cfg.Roles {
		rc := v
		rc.AllowedTools = append([]string(nil), v.AllowedTools...)
		if k == config.RolePlan || k == config.RoleExplore {
			rc.ReadOnly = true
		}
		roleConfigs[k] = rc
	}

	initialRole := config.RoleBuild
	if cfg.DefaultRole != "" {
		if _, ok := roleConfigs[cfg.DefaultRole]; ok {
			initialRole = cfg.DefaultRole
		}
	}

	r := &Runtime{
		cfg:           cfg,
		bus:           b,
		streamer:      streamer,
		sessionID:     sessionID,
		cwd:           cwd,
		registry:      tools.NewDefaultRegistry(),
		ctxMgr:        contextmgr.NewManager(cwd),
		sessionAllows: tools.NewSessionAllowList(),
		activeRole:       initialRole,
		roleConfigs:      roleConfigs,
		sessionCreatedAt: time.Now().UTC(),
		permWaiters:   make(map[string]chan event.PermissionDecisionPayload),
		diffWaiters:   make(map[string]chan tools.DiffReviewResult),
		baseCtx:       baseCtx,
		baseCancel:    baseCancel,
		subCancels:    make(map[string]context.CancelFunc),
		wakeCh:        make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	if r.checkpoints == nil && strings.TrimSpace(cwd) != "" && strings.TrimSpace(r.sessionDir) != "" {
		if mgr, err := checkpoint.NewManager(cwd, filepath.Join(r.sessionDir, "checkpoints")); err == nil {
			r.checkpoints = mgr
		}
	}
	if r.ctxMgr != nil {
		for _, pill := range r.ctxMgr.DiscoverRules() {
			r.publishPillUpdate(context.Background(), "upsert", pill)
		}
		if cfg.ActiveProfile != "" || cfg.ProfilePrompts.SystemPrompt != "" || cfg.ProfilePrompts.SystemPromptFile != "" || len(cfg.ProfilePrompts.Rules) > 0 || len(cfg.ProfilePrompts.AutoSkills) > 0 {
			r.applyProfilePrompts(context.Background(), cfg.ActiveProfile, cfg.ProfileDir, cfg.ProfilePrompts)
		}
	}
	if r.lspMgr == nil {
		r.lspMgr = lsp.NewManager(cfg.LSP, cwd)
	}
	if r.mcpMgr == nil {
		r.mcpMgr = mcp.NewManager(cfg.MCP)
	}
	r.prober = engine.DefaultProber{}
	if r.supervisor == nil {
		if sc := activeEngineConfig(cfg, roleConfigs[initialRole]); sc != nil {
			r.supervisor = engine.NewSupervisor(*sc, b, sessionID, r.prober)
		}
	}
	if len(cfg.MCP.Servers) > 0 {
		_, _ = r.mcpMgr.ConnectAndRegister(r.baseCtx, r.registry)
	}
	go r.workerLoop()
	return r
}

// Checkpoints returns the runtime's shadow checkpoint Manager.
func (r *Runtime) Checkpoints() *checkpoint.Manager {
	return r.checkpoints
}

// Supervisor returns the local UnbiasedStrata Supervisor, if configured.
func (r *Runtime) Supervisor() *engine.Supervisor {
	return r.supervisor
}

// SessionCodec returns the session encryption codec configured on Runtime, if any.
func (r *Runtime) SessionCodec() *sessioncrypto.Codec {
	if r == nil {
		return nil
	}
	return r.sessionCodec
}

// SessionID returns the active session ID.
func (r *Runtime) SessionID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionID
}

// SessionDir returns the active session directory path.
func (r *Runtime) SessionDir() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionDir
}

// StorePath returns the active session events.ndjson path.
func (r *Runtime) StorePath() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.storePath
}

// SessionTitle returns the current human-readable session title, if set.
func (r *Runtime) SessionTitle() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionTitle
}

// TurnCount returns the number of user turns in the active session history.
func (r *Runtime) TurnCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return countUserMessages(r.history)
}

// HasUserTurns reports whether at least one user prompt has been submitted in
// the active session.
func (r *Runtime) HasUserTurns() bool {
	return r.TurnCount() > 0
}

// IsResumedSession reports whether the active session was loaded or resumed
// from an existing on-disk session log.
func (r *Runtime) IsResumedSession() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resumedSession
}

// SaveMeta persists the current session's meta.json sidecar when session paths
// are configured.
func (r *Runtime) SaveMeta() {
	r.saveSessionMeta()
}

// SetSessionTitle updates the active session's title, emits session_titled on
// the bus, and writes updated meta.json to disk.
func (r *Runtime) SetSessionTitle(ctx context.Context, title, source string) error {
	trimmed := normalizeTitleLimit(title, 80)
	if trimmed == "" {
		return errors.New("runtime: session title cannot be empty")
	}
	if strings.TrimSpace(source) == "" {
		source = "user"
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	r.sessionTitle = trimmed
	r.sessionTitleSource = source
	sid := r.sessionID
	r.mu.Unlock()

	if r.bus != nil && sid != "" {
		if env, err := event.NewEnvelope(sid, "", event.TypeSessionTitled, event.SessionTitledPayload{
			Title:  trimmed,
			Source: source,
		}); err == nil {
			_, _ = r.bus.Publish(ctx, env)
		}
	}
	r.saveSessionMeta()
	return nil
}

// RestoreFromState seeds Runtime conversation history from a resumed SessionState.
func (r *Runtime) RestoreFromState(st *state.SessionState) {
	if st == nil {
		return
	}
	r.mu.Lock()
	r.history = nil
	r.resumedSession = true
	for _, it := range st.Items {
		switch it.Kind {
		case state.ItemUser:
			if strings.TrimSpace(it.Text) != "" {
				r.history = append(r.history, llm.Message{Role: "user", Content: it.Text})
			}
		case state.ItemAssistant:
			if strings.TrimSpace(it.Text) != "" {
				r.history = append(r.history, llm.Message{Role: "assistant", Content: it.Text})
			}
		}
	}
	r.sessionTitle = strings.TrimSpace(st.Title)
	r.sessionTitleSource = st.TitleSource
	if r.sessionTitle == "" && countUserMessages(r.history) > 0 {
		r.sessionTitle = sessions.GenerateTitle(titleInputsFromHistory(r.history))
		if countUserMessages(r.history) > 1 {
			r.sessionTitleSource = "refined"
		} else {
			r.sessionTitleSource = "auto"
		}
	}
	if st.ActiveRole != "" {
		r.activeRole = config.RoleName(st.ActiveRole)
	}
	ctxMgr := r.ctxMgr
	cwd := r.cwd
	r.mu.Unlock()

	if ctxMgr != nil {
		if st.LastCompaction != "" {
			ctxMgr.RestoreHandoff(st.LastCompaction)
		}
		for _, p := range st.ContextPills {
			if p.Kind == "skill" {
				if sk, ok := skills.Find(cwd, p.Label); ok {
					ctxMgr.ActivateSkill(sk)
				}
			}
		}
	}
}

// HardwareSnapshot probes live GPU VRAM, host RAM, and current ResourceLimitsConfig.
func (r *Runtime) HardwareSnapshot(ctx context.Context) (engine.GPUInfo, engine.RAMInfo, config.ResourceLimitsConfig) {
	gpu, _ := r.prober.ProbeGPU(ctx)
	ram, _ := r.prober.ProbeRAM(ctx)
	limits := config.DefaultResourceLimits()
	if r.supervisor != nil {
		limits = r.supervisor.Config().Limits
	}
	return gpu, ram, limits
}

// UpdateResourceLimits applies user-inducted VRAM/RAM headroom settings and
// optionally restarts the managed UnbiasedStrata server with a fresh handshake.
func (r *Runtime) UpdateResourceLimits(ctx context.Context, limits config.ResourceLimitsConfig, restart bool) (engine.HandshakePlan, error) {
	if err := config.ValidateResourceLimits(limits); err != nil {
		return engine.HandshakePlan{}, err
	}
	if r.supervisor == nil {
		return engine.HandshakePlan{EffectiveLimits: limits, Safe: true}, nil
	}
	if restart {
		plan, _, err := r.supervisor.ApplyLimitsAndRestart(ctx, limits)
		return plan, err
	}
	if err := r.supervisor.UpdateLimits(limits); err != nil {
		return engine.HandshakePlan{}, err
	}
	bundle, _ := engine.DiscoverModelBundle(r.supervisor.Config().ModelStoreDir)
	return engine.PreSpawnHandshake(ctx, r.prober, limits, bundle)
}

// ResolvePermission delivers a user decision (allow_once, allow_always, deny)
// to a waiting tool permission request.
func (r *Runtime) ResolvePermission(dec event.PermissionDecisionPayload) {
	if r.bus != nil {
		env, err := event.NewEnvelope(r.sessionID, "", event.TypePermissionDecision, dec)
		if err == nil {
			_, _ = r.bus.Publish(context.Background(), env)
		}
	}
	r.gateMu.Lock()
	ch, ok := r.permWaiters[dec.RequestID]
	if ok {
		delete(r.permWaiters, dec.RequestID)
	}
	r.gateMu.Unlock()
	if ok {
		ch <- dec
		close(ch)
	}
}

// ResolveDiff delivers an inline diff review decision (accepted, rejected, partial)
// to a waiting edit tool invocation.
func (r *Runtime) ResolveDiff(diffID, path string, res tools.DiffReviewResult) {
	if r.bus != nil {
		env, err := event.NewEnvelope(r.sessionID, "", event.TypeDiffDecision, event.DiffDecisionPayload{
			DiffID:        diffID,
			Path:          path,
			Decision:      res.Decision,
			AcceptedHunks: res.AcceptedHunks,
			RejectedHunks: res.RejectedHunks,
		})
		if err == nil {
			_, _ = r.bus.Publish(context.Background(), env)
		}
	}
	r.gateMu.Lock()
	ch, ok := r.diffWaiters[diffID]
	if ok {
		delete(r.diffWaiters, diffID)
	}
	r.gateMu.Unlock()
	if ok {
		ch <- res
		close(ch)
	}
}

// SubmitPrompt handles local slash commands (/undo, /fork) or runs/queues text.
func (r *Runtime) SubmitPrompt(ctx context.Context, text string, pinnedFiles []string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if trimmed == "/new" {
		_, err := r.NewSession(ctx)
		return err
	}
	if trimmed == "/rename" || strings.HasPrefix(trimmed, "/rename ") || trimmed == "/title" || strings.HasPrefix(trimmed, "/title ") {
		arg := trimmed
		if strings.HasPrefix(trimmed, "/rename") {
			arg = strings.TrimSpace(strings.TrimPrefix(trimmed, "/rename"))
		} else {
			arg = strings.TrimSpace(strings.TrimPrefix(trimmed, "/title"))
		}
		if arg == "" {
			curTitle := r.SessionTitle()
			if curTitle == "" {
				curTitle = "(untitled)"
			}
			r.emitInfoMessage(ctx, fmt.Sprintf("Current session title: **%s** (`%s`)\n\nUsage: `/rename <title>`", curTitle, r.SessionID()))
			return nil
		}
		if err := r.SetSessionTitle(ctx, arg, "user"); err != nil {
			r.emitError("rename_session", err.Error())
			return err
		}
		r.emitInfoMessage(ctx, fmt.Sprintf("Renamed session to **%s**.", r.SessionTitle()))
		return nil
	}
	if trimmed == "/stop" {
		r.StopAgent()
		return nil
	}
	if trimmed == "/undo" {
		_, err := r.Undo(ctx)
		return err
	}
	if trimmed == "/compact" || strings.HasPrefix(trimmed, "/compact ") {
		keep := 2
		if arg := strings.TrimSpace(strings.TrimPrefix(trimmed, "/compact")); arg != "" {
			if n, err := strconv.Atoi(arg); err == nil && n > 0 {
				keep = n
			}
		}
		_, err := r.Compact(ctx, keep)
		return err
	}
	if strings.HasPrefix(trimmed, "/explore ") {
		task := strings.TrimSpace(strings.TrimPrefix(trimmed, "/explore"))
		_, err := r.SpawnExplore(ctx, task)
		return err
	}
	if trimmed == "/engine" || strings.HasPrefix(trimmed, "/engine ") {
		return r.handleEngineCommand(ctx, strings.TrimSpace(strings.TrimPrefix(trimmed, "/engine")))
	}
	if trimmed == "/skills" || strings.HasPrefix(trimmed, "/skills ") {
		return r.handleSkillsCommand(ctx, strings.TrimSpace(strings.TrimPrefix(trimmed, "/skills")))
	}
	if trimmed == "/firecrawl" || strings.HasPrefix(trimmed, "/firecrawl ") {
		return r.handleFirecrawlCommand(ctx, strings.TrimSpace(strings.TrimPrefix(trimmed, "/firecrawl")))
	}
	if trimmed == "/profile" || strings.HasPrefix(trimmed, "/profile ") {
		return r.handleProfileCommand(ctx, strings.TrimSpace(strings.TrimPrefix(trimmed, "/profile")))
	}
	if trimmed == "/fork" || strings.HasPrefix(trimmed, "/fork ") {
		var targetSeq uint64
		if arg := strings.TrimSpace(strings.TrimPrefix(trimmed, "/fork")); arg != "" {
			n, err := strconv.ParseUint(arg, 10, 64)
			if err != nil {
				r.emitError("invalid_fork_seq", fmt.Sprintf("invalid /fork sequence %q", arg))
				return err
			}
			targetSeq = n
		}
		_, err := r.Fork(ctx, targetSeq)
		return err
	}

	for _, pf := range pinnedFiles {
		_ = r.PinContextFile(ctx, pf)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("runtime: closed")
	}
	wasStreaming := r.streaming
	qp := QueuedPrompt{
		QueueID:     event.NewID("que"),
		Text:        trimmed,
		PinnedFiles: append([]string(nil), pinnedFiles...),
	}
	r.queue = append(r.queue, qp)
	r.mu.Unlock()

	if wasStreaming && r.bus != nil {
		env, err := event.NewEnvelope(r.sessionID, "", event.TypePromptQueued, event.PromptQueuedPayload{
			QueueID: qp.QueueID,
			Text:    qp.Text,
			Steered: false,
		})
		if err != nil {
			return err
		}
		if _, err := r.bus.Publish(ctx, env); err != nil {
			return err
		}
	}

	r.wake()
	return nil
}

// Undo reverts the latest shadow checkpoint batch without polluting git status.
func (r *Runtime) Undo(ctx context.Context) (checkpoint.RestoreResult, error) {
	if r.checkpoints == nil {
		err := errors.New("runtime: checkpoints not configured")
		r.emitError("undo_unavailable", err.Error())
		return checkpoint.RestoreResult{}, err
	}
	res, err := r.checkpoints.UndoLatest()
	if err != nil {
		r.emitError("undo_failed", err.Error())
		return checkpoint.RestoreResult{}, err
	}
	if r.bus != nil {
		env, eErr := event.NewEnvelope(r.sessionID, "", event.TypeCheckpointRestored, event.CheckpointRestoredPayload{
			CheckpointID:  res.CheckpointID,
			RestoredFiles: res.RestoredFiles,
			RemovedFiles:  res.RemovedFiles,
		})
		if eErr == nil {
			_, _ = r.bus.Publish(ctx, env)
		}
	}
	return res, nil
}

// Fork branches the current session log and shadow checkpoint tree up to
// targetSeq (0 means all events so far) into a new sibling session directory.
func (r *Runtime) Fork(ctx context.Context, targetSeq uint64) (checkpoint.ForkMetadata, error) {
	if strings.TrimSpace(r.storePath) == "" || strings.TrimSpace(r.sessionDir) == "" {
		err := errors.New("runtime: session paths required for /fork")
		r.emitError("fork_unavailable", err.Error())
		return checkpoint.ForkMetadata{}, err
	}
	newSessionID := sessions.NewSessionID(time.Now().UTC())
	sessionsRoot := filepath.Dir(r.sessionDir)
	dstDir := filepath.Join(sessionsRoot, newSessionID)
	srcCheckpointsDir := filepath.Join(r.sessionDir, "checkpoints")

	var chkID string
	if r.checkpoints != nil {
		for _, man := range r.checkpoints.List() {
			if targetSeq == 0 || man.EventSeq <= targetSeq {
				chkID = man.CheckpointID
			}
		}
	}

	meta, err := checkpoint.ForkSessionWithCodec(
		r.storePath,
		srcCheckpointsDir,
		dstDir,
		newSessionID,
		r.sessionID,
		targetSeq,
		chkID,
		r.cwd,
		r.sessionCodec,
	)
	if err != nil {
		r.emitError("fork_failed", err.Error())
		return checkpoint.ForkMetadata{}, err
	}

	if stFork, envsFork, fErr := sessions.LoadTranscriptWithCodec(filepath.Join(dstDir, "events.ndjson"), r.sessionCodec); fErr == nil {
		var createdAt, updatedAt time.Time
		if len(envsFork) > 0 {
			createdAt = envsFork[0].TS
			updatedAt = envsFork[len(envsFork)-1].TS
		}
		if title := r.SessionTitle(); title != "" {
			stFork.Title = normalizeTitleLimit(title+" (fork)", 80)
			stFork.TitleSource = "user"
		}
		sMeta := sessions.BuildMetaFromState(stFork, createdAt, updatedAt)
		sMeta.SessionID = newSessionID
		_ = sessions.WriteMeta(dstDir, sMeta, r.sessionCodec)
	}

	if r.bus != nil {
		env, eErr := event.NewEnvelope(r.sessionID, "", event.TypeSessionForked, event.SessionForkedPayload{
			ParentSessionID: r.sessionID,
			ForkedAtSeq:     meta.ForkedAtSeq,
			CheckpointID:    meta.CheckpointID,
		})
		if eErr == nil {
			_, _ = r.bus.Publish(ctx, env)
		}
	}
	return meta, nil
}

// SteerPrompt immediately interrupts any active generation and prioritizes text
// at the front of the queue (emitting prompt_steered). If idle, it behaves like
// SubmitPrompt.
func (r *Runtime) SteerPrompt(ctx context.Context, text string, pinnedFiles []string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	for _, pf := range pinnedFiles {
		_ = r.PinContextFile(ctx, pf)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("runtime: closed")
	}
	wasStreaming := r.streaming
	interruptedTurn := r.activeTurnID
	cancel := r.activeCancel
	qp := QueuedPrompt{
		QueueID:     event.NewID("que"),
		Text:        trimmed,
		PinnedFiles: append([]string(nil), pinnedFiles...),
		Steered:     wasStreaming,
	}
	if wasStreaming {
		r.queue = append([]QueuedPrompt{qp}, r.queue...)
	} else {
		r.queue = append(r.queue, qp)
	}
	r.mu.Unlock()

	if wasStreaming {
		if r.bus != nil {
			env, err := event.NewEnvelope(r.sessionID, interruptedTurn, event.TypePromptSteered, event.PromptSteeredPayload{
				QueueID:           qp.QueueID,
				Text:              qp.Text,
				InterruptedTurnID: interruptedTurn,
			})
			if err != nil {
				return err
			}
			if _, err := r.bus.Publish(ctx, env); err != nil {
				return err
			}
		}
		if cancel != nil {
			cancel()
		}
	}

	r.wake()
	return nil
}

// NewSession clears conversation/context state and starts a brand-new
// persisted session while preserving the active working directory, role/model
// bindings, live engine supervisor, and encryption codec.
func (r *Runtime) NewSession(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", errors.New("runtime: closed")
	}
	r.queue = nil
	cancel := r.activeCancel
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	r.CancelAllSubagents()
	r.subWG.Wait()

	r.turnMu.Lock()
	defer r.turnMu.Unlock()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", errors.New("runtime: closed")
	}
	oldSessionID := r.sessionID
	oldSessionDir := r.sessionDir
	oldStorePath := r.storePath
	oldResumed := r.resumedSession
	oldCheckpoints := r.checkpoints
	cwd := r.cwd
	codec := r.sessionCodec
	role := r.activeRole
	roleCfg := r.roleConfigs[role]
	activeProfile := r.cfg.ActiveProfile
	profileDir := r.cfg.ProfileDir
	profilePrompts := r.cfg.ProfilePrompts
	turnCount := countUserMessages(r.history)
	r.mu.Unlock()

	oldHasCheckpoints := oldCheckpoints != nil && len(oldCheckpoints.List()) > 0
	pruneOld := turnCount == 0 && !oldResumed && !oldHasCheckpoints && oldSessionDir != ""

	if !pruneOld {
		if r.bus != nil && oldSessionID != "" {
			if endEnv, err := event.NewEnvelope(oldSessionID, "", event.TypeSessionEnded, event.SessionEndedPayload{
				Reason:     "new_session",
				TotalTurns: turnCount,
			}); err == nil {
				_, _ = r.bus.Publish(ctx, endEnv)
			}
		}
		r.saveSessionMeta()
	}

	newSessionID := sessions.NewSessionID(time.Now().UTC())
	var sessionsRoot string
	if strings.TrimSpace(oldSessionDir) != "" {
		sessionsRoot = filepath.Dir(oldSessionDir)
	} else if strings.TrimSpace(cwd) != "" && (oldStorePath != "" || (r.bus != nil && r.bus.HasStore())) {
		sessionsRoot = filepath.Join(cwd, ".lostra", "sessions")
	}

	var newSessionDir, newStorePath string
	if sessionsRoot != "" {
		newSessionDir = filepath.Join(sessionsRoot, newSessionID)
		newStorePath = filepath.Join(newSessionDir, "events.ndjson")
	}

	if r.bus != nil {
		if newStorePath != "" && (oldStorePath != "" || r.bus.HasStore()) {
			newStore, err := event.OpenStore(newStorePath, event.WithCodec(codec))
			if err != nil {
				return "", err
			}
			if prevStore := r.bus.SwapStore(newStore); prevStore != nil {
				_ = prevStore.Close()
			}
		} else if prevStore := r.bus.SwapStore(nil); prevStore != nil {
			_ = prevStore.Close()
		}
	}
	if pruneOld && oldSessionDir != newSessionDir {
		_ = os.RemoveAll(oldSessionDir)
	}

	var newCheckpoints *checkpoint.Manager
	if strings.TrimSpace(cwd) != "" && strings.TrimSpace(newSessionDir) != "" {
		if mgr, err := checkpoint.NewManager(cwd, filepath.Join(newSessionDir, "checkpoints")); err == nil {
			newCheckpoints = mgr
		}
	}

	r.mu.Lock()
	r.sessionID = newSessionID
	r.sessionDir = newSessionDir
	r.storePath = newStorePath
	r.sessionTitle = ""
	r.sessionTitleSource = ""
	r.sessionCreatedAt = time.Now().UTC()
	r.resumedSession = false
	r.history = nil
	r.queue = nil
	r.streaming = false
	r.activeTurnID = ""
	r.activeCancel = nil
	r.sessionAllows = tools.NewSessionAllowList()
	r.ctxMgr = contextmgr.NewManager(cwd)
	r.checkpoints = newCheckpoints
	r.mu.Unlock()

	if r.supervisor != nil {
		r.supervisor.SetSessionID(newSessionID)
	}

	if r.bus != nil {
		if startEnv, err := event.NewEnvelope(newSessionID, "", event.TypeSessionStarted, event.SessionStartedPayload{
			CWD:      cwd,
			Role:     string(role),
			Provider: roleCfg.Provider,
			Model:    roleCfg.Model,
			Effort:   string(roleCfg.Effort),
		}); err == nil {
			if _, pErr := r.bus.Publish(ctx, startEnv); pErr != nil {
				return "", pErr
			}
		}
	}

	if r.ctxMgr != nil {
		for _, pill := range r.ctxMgr.DiscoverRules() {
			r.publishPillUpdate(ctx, "upsert", pill)
		}
		if activeProfile != "" || profilePrompts.SystemPrompt != "" || profilePrompts.SystemPromptFile != "" || len(profilePrompts.Rules) > 0 || len(profilePrompts.AutoSkills) > 0 {
			r.applyProfilePrompts(ctx, activeProfile, profileDir, profilePrompts)
		}
	}

	return newSessionID, nil
}

// SwitchSession loads an existing session log from eventsPath, closes/prunes
// the outgoing session cleanly, swaps the bus store onto target eventsPath, and
// restores conversation history, handoff checkpoint, and active skills.
func (r *Runtime) SwitchSession(ctx context.Context, eventsPath string) (*state.SessionState, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(eventsPath) == "" {
		return nil, errors.New("runtime: eventsPath is required to switch session")
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errors.New("runtime: closed")
	}
	r.queue = nil
	cancel := r.activeCancel
	codec := r.sessionCodec
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	r.CancelAllSubagents()
	r.subWG.Wait()

	r.turnMu.Lock()
	defer r.turnMu.Unlock()

	st, envs, err := sessions.LoadTranscriptWithCodec(eventsPath, codec)
	if err != nil {
		return nil, fmt.Errorf("runtime: load session %s: %w", eventsPath, err)
	}

	targetDir := filepath.Dir(eventsPath)
	targetID := st.SessionID
	if targetID == "" {
		targetID = filepath.Base(targetDir)
		st.SessionID = targetID
	}

	targetStore, err := event.OpenStore(eventsPath, event.WithCodec(codec))
	if err != nil {
		return nil, fmt.Errorf("runtime: open session store %s: %w", eventsPath, err)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = targetStore.Close()
		return nil, errors.New("runtime: closed")
	}
	oldSessionID := r.sessionID
	oldSessionDir := r.sessionDir
	oldResumed := r.resumedSession
	oldCheckpoints := r.checkpoints
	cwd := r.cwd
	activeProfile := r.cfg.ActiveProfile
	profileDir := r.cfg.ProfileDir
	profilePrompts := r.cfg.ProfilePrompts
	turnCount := countUserMessages(r.history)
	r.mu.Unlock()

	oldHasCheckpoints := oldCheckpoints != nil && len(oldCheckpoints.List()) > 0
	pruneOld := turnCount == 0 && !oldResumed && !oldHasCheckpoints && oldSessionDir != "" && oldSessionDir != targetDir

	if !pruneOld && oldSessionID != targetID {
		if r.bus != nil && oldSessionID != "" {
			if endEnv, eErr := event.NewEnvelope(oldSessionID, "", event.TypeSessionEnded, event.SessionEndedPayload{
				Reason:     "switched",
				TotalTurns: turnCount,
			}); eErr == nil {
				_, _ = r.bus.Publish(ctx, endEnv)
			}
		}
		r.saveSessionMeta()
	}

	if r.bus != nil {
		if prevStore := r.bus.SwapStore(targetStore); prevStore != nil {
			_ = prevStore.Close()
		}
	} else {
		_ = targetStore.Close()
	}
	if pruneOld {
		_ = os.RemoveAll(oldSessionDir)
	}

	var newCheckpoints *checkpoint.Manager
	if strings.TrimSpace(cwd) != "" && strings.TrimSpace(targetDir) != "" {
		if mgr, cErr := checkpoint.NewManager(cwd, filepath.Join(targetDir, "checkpoints")); cErr == nil {
			newCheckpoints = mgr
		}
	}

	createdAt := time.Now().UTC()
	if len(envs) > 0 && !envs[0].TS.IsZero() {
		createdAt = envs[0].TS
	}

	r.mu.Lock()
	r.sessionID = targetID
	r.sessionDir = targetDir
	r.storePath = eventsPath
	r.sessionCreatedAt = createdAt
	r.resumedSession = true
	r.queue = nil
	r.streaming = false
	r.activeTurnID = ""
	r.activeCancel = nil
	r.sessionAllows = tools.NewSessionAllowList()
	r.ctxMgr = contextmgr.NewManager(cwd)
	r.checkpoints = newCheckpoints
	r.mu.Unlock()

	if r.ctxMgr != nil {
		_ = r.ctxMgr.DiscoverRules()
		if activeProfile != "" || profilePrompts.SystemPrompt != "" || profilePrompts.SystemPromptFile != "" || len(profilePrompts.Rules) > 0 || len(profilePrompts.AutoSkills) > 0 {
			r.applyProfilePrompts(ctx, activeProfile, profileDir, profilePrompts)
		}
	}

	r.RestoreFromState(st)
	if st.Title == "" {
		if restoredTitle := r.SessionTitle(); restoredTitle != "" {
			st.Title = restoredTitle
			r.mu.Lock()
			st.TitleSource = r.sessionTitleSource
			r.mu.Unlock()
		}
	}

	if r.supervisor != nil {
		r.supervisor.SetSessionID(targetID)
	}
	r.saveSessionMeta()
	return st, nil
}

// CancelActive interrupts the active streaming turn, if any.
func (r *Runtime) CancelActive() {
	r.mu.Lock()
	cancel := r.activeCancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// IsBusy reports whether a turn is active, prompts are queued, or any
// background Explore sub-agents are running.
func (r *Runtime) IsBusy() bool {
	r.mu.Lock()
	busy := r.streaming || len(r.queue) > 0 || r.activeCancel != nil
	r.mu.Unlock()
	if busy {
		return true
	}
	r.subMu.Lock()
	subBusy := len(r.subCancels) > 0
	r.subMu.Unlock()
	return subBusy
}

// StopAgent clears queued prompts, cancels the active turn (streaming or
// executing tools), and cancels any running Explore sub-agents.
func (r *Runtime) StopAgent() bool {
	r.mu.Lock()
	hadQueue := len(r.queue) > 0
	r.queue = nil
	cancel := r.activeCancel
	wasActive := r.streaming || cancel != nil
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	stoppedSubs := r.CancelAllSubagents()
	return wasActive || hadQueue || stoppedSubs > 0
}

// Close cancels any active stream and waits for the worker goroutine to exit.
func (r *Runtime) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	cancel := r.activeCancel
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	r.CancelAllSubagents()
	if r.baseCancel != nil {
		r.baseCancel()
	}
	close(r.stopCh)
	<-r.doneCh
	r.subWG.Wait()
	if r.lspMgr != nil {
		_ = r.lspMgr.Close()
	}
	if r.mcpMgr != nil {
		_ = r.mcpMgr.Close()
	}
}

func (r *Runtime) wake() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

func (r *Runtime) workerLoop() {
	defer close(r.doneCh)
	for {
		qp, ok := r.popNext()
		if !ok {
			select {
			case <-r.stopCh:
				return
			case <-r.wakeCh:
				continue
			}
		}
		r.runTurn(qp)
	}
}

func (r *Runtime) popNext() (QueuedPrompt, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || len(r.queue) == 0 {
		return QueuedPrompt{}, false
	}
	qp := r.queue[0]
	r.queue = r.queue[1:]
	return qp, true
}

func (r *Runtime) runTurn(qp QueuedPrompt) {
	r.turnMu.Lock()
	defer r.turnMu.Unlock()

	turnID := event.NewID("trn")
	turnStart := time.Now()
	turnCtx, cancel := context.WithCancel(context.Background())

	turnDoneEmitted := false
	emitCancelledOnce := func(durMs int64) {
		if turnDoneEmitted {
			return
		}
		turnDoneEmitted = true
		if durMs <= 0 {
			durMs = time.Since(turnStart).Milliseconds()
		}
		if r.bus != nil {
			doneEnv, dErr := event.NewEnvelope(r.sessionID, turnID, event.TypeTurnDone, event.TurnDonePayload{
				FinishReason: "cancelled",
				DurationMs:   durMs,
			})
			if dErr == nil {
				_, _ = r.bus.Publish(context.Background(), doneEnv)
			}
		}
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		cancel()
		return
	}
	role := r.activeRole
	roleCfg := r.roleConfigs[role]
	if role == config.RolePlan || role == config.RoleExplore {
		roleCfg.ReadOnly = true
	}
	provCfg := r.cfg.Providers[roleCfg.Provider]

	userContent, userImages := r.buildUserPromptContent(qp.Text, qp.PinnedFiles)
	r.history = append(r.history, llm.Message{
		Role:    "user",
		Content: userContent,
		Images:  userImages,
	})
	r.streaming = true
	r.activeTurnID = turnID
	r.activeCancel = cancel
	r.mu.Unlock()

	defer func() {
		cancel()
		r.mu.Lock()
		r.streaming = false
		r.activeTurnID = ""
		r.activeCancel = nil
		r.mu.Unlock()
		r.maybeAutoTitle(context.Background(), false)
		r.saveSessionMeta()
	}()

	stopWatcher := make(chan struct{})
	go func() {
		select {
		case <-r.stopCh:
			cancel()
		case <-stopWatcher:
		}
	}()
	defer close(stopWatcher)

	var lastSeq uint64
	if r.bus != nil {
		env, err := event.NewEnvelope(r.sessionID, turnID, event.TypeUserMsg, event.UserMsgPayload{
			Text:        qp.Text,
			Role:        string(role),
			PinnedFiles: qp.PinnedFiles,
		})
		if err == nil {
			if committed, pErr := r.bus.Publish(turnCtx, env); pErr == nil {
				lastSeq = committed.Seq
			}
		}
	}
	r.maybeAutoTitle(turnCtx, true)

	if r.streamer == nil {
		return
	}

	toolDefs := r.registry.Definitions(roleCfg.AllowedTools, roleCfg.ReadOnly)
	toolDefsTok := contextmgr.EstimateToolDefsTokens(toolDefs)
	effectiveCtx := r.effectiveContextWindow(provCfg)
	reqProv := provCfg
	if effectiveCtx > 0 {
		reqProv.ContextWindow = effectiveCtx
	}
	stepLimit := r.effectiveMaxToolSteps(roleCfg)
	var guard toolLoopGuard
	lastEnginePromptTokens := 0
	lastEngineHistLen := 0

	for step := 0; stepLimit == 0 || step < stepLimit; step++ {
		if r.ctxMgr != nil && effectiveCtx > 0 {
			r.mu.Lock()
			histSnap := append([]llm.Message(nil), r.history...)
			r.mu.Unlock()
			if len(histSnap) > 0 {
				budget := r.ctxMgr.Budget(histSnap, effectiveCtx)
				projected := budget.TotalTokens + toolDefsTok
				if lastEnginePromptTokens > 0 && len(histSnap) >= lastEngineHistLen {
					deltaEst := contextmgr.EstimateMessagesTokens(histSnap[lastEngineHistLen:])
					if lastEnginePromptTokens+deltaEst > projected {
						projected = lastEnginePromptTokens + deltaEst
					}
				}
				outputReserve := roleCfg.MaxTokens
				if maxCap := effectiveCtx / 4; maxCap > 0 && (outputReserve <= 0 || outputReserve > maxCap) {
					outputReserve = maxCap
				}
				if projected >= int(float64(effectiveCtx)*0.75) || (outputReserve > 0 && projected+outputReserve >= effectiveCtx) {
					_, _ = r.compactToTarget(turnCtx, effectiveCtx, toolDefsTok, 55.0, false)
					lastEnginePromptTokens = 0
					lastEngineHistLen = 0
					if turnCtx.Err() != nil {
						emitCancelledOnce(0)
						return
					}
				}
			}
		}

		req := llm.StreamRequest{
			SessionID:    r.sessionID,
			TurnID:       turnID,
			Provider:     reqProv,
			ProviderName: roleCfg.Provider,
			Model:        roleCfg.Model,
			Effort:       roleCfg.Effort,
			MaxTokens:    roleCfg.MaxTokens,
			Temperature:  roleCfg.Temperature,
			Messages:     r.buildPromptMessages(),
			Tools:        toolDefs,
		}

		var res llm.StreamResult
		var err error
		for overflowAttempt := 0; ; overflowAttempt++ {
			res, err = r.streamSingleSlot(turnCtx, reqProv, req, r.bus)
			if err != nil && !errors.Is(err, context.Canceled) && turnCtx.Err() == nil &&
				isContextOverflowError(err) && overflowAttempt < 2 && r.ctxMgr != nil && effectiveCtx > 0 {
				targetPct := 45.0
				if overflowAttempt == 1 {
					targetPct = 30.0
				}
				outcome, cErr := r.compactToTarget(turnCtx, effectiveCtx, toolDefsTok, targetPct, false)
				if cErr == nil && outcome.TokensAfter < outcome.TokensBefore {
					lastEnginePromptTokens = 0
					lastEngineHistLen = 0
					req.Messages = r.buildPromptMessages()
					continue
				}
			}
			break
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(turnCtx.Err(), context.Canceled) {
				if res.Text != "" {
					r.mu.Lock()
					r.history = append(r.history, llm.Message{Role: "assistant", Content: res.Text})
					r.mu.Unlock()
				}
				if res.FinishReason == "cancelled" {
					turnDoneEmitted = true
				} else {
					emitCancelledOnce(res.DurationMs)
				}
				return
			}
			r.emitError("stream_error", err.Error())
			if r.bus != nil {
				doneEnv, dErr := event.NewEnvelope(r.sessionID, turnID, event.TypeTurnDone, event.TurnDonePayload{
					FinishReason: "error",
					DurationMs:   res.DurationMs,
				})
				if dErr == nil {
					_, _ = r.bus.Publish(context.Background(), doneEnv)
				}
			}
			turnDoneEmitted = true
			return
		}

		if res.Text != "" || len(res.ToolCalls) > 0 {
			r.mu.Lock()
			r.history = append(r.history, llm.Message{
				Role:      "assistant",
				Content:   res.Text,
				ToolCalls: res.ToolCalls,
			})
			r.mu.Unlock()
		}
		if res.Usage.PromptTokens > 0 {
			lastEnginePromptTokens = res.Usage.PromptTokens + res.Usage.CompletionTokens
			r.mu.Lock()
			lastEngineHistLen = len(r.history)
			r.mu.Unlock()
		}

		if len(res.ToolCalls) == 0 {
			turnDoneEmitted = true
			return
		}

		var anyMutatedOK, allFailed bool
		lastSeq, anyMutatedOK, allFailed = r.executeToolBatch(turnCtx, turnID, roleCfg, lastSeq, res.ToolCalls)
		if turnCtx.Err() != nil {
			emitCancelledOnce(0)
			return
		}

		action, reason := guard.Record(res.ToolCalls, anyMutatedOK, allFailed)
		switch action {
		case loopNudge:
			r.appendToolHistoryNote("[lostra loop-guard: " + reason + "]")
		case loopAbort:
			r.appendToolHistoryNote("[lostra loop-guard: Stopping tool loop (" + reason + "). Provide a concise summary of progress and any blockers without calling tools.]")
			okSummary, emittedCancel := r.runFinalSummaryStep(turnCtx, turnID, provCfg, roleCfg)
			if emittedCancel {
				turnDoneEmitted = true
				return
			}
			if turnCtx.Err() != nil {
				emitCancelledOnce(0)
				return
			}
			if !okSummary {
				r.emitInfoMessage(context.Background(), fmt.Sprintf("Stopped unproductive tool loop (%s). Send a follow-up prompt to guide the next step.", reason))
			}
			return
		}
	}

	if stepLimit > 0 {
		r.appendToolHistoryNote(fmt.Sprintf("[lostra: Configured max_tool_steps (%d) reached. Summarize progress and remaining work without calling tools.]", stepLimit))
		okSummary, emittedCancel := r.runFinalSummaryStep(turnCtx, turnID, provCfg, roleCfg)
		if emittedCancel {
			turnDoneEmitted = true
			return
		}
		if turnCtx.Err() != nil {
			emitCancelledOnce(0)
			return
		}
		if !okSummary {
			r.emitInfoMessage(context.Background(), fmt.Sprintf("Reached configured max_tool_steps (%d) for this turn. Send a follow-up prompt to continue.", stepLimit))
		}
	}
}

func (r *Runtime) effectiveMaxToolSteps(roleCfg config.RoleConfig) int {
	if roleCfg.MaxToolSteps > 0 {
		return roleCfg.MaxToolSteps
	}
	r.mu.Lock()
	limit := r.cfg.MaxToolSteps
	r.mu.Unlock()
	if limit > 0 {
		return limit
	}
	return 0
}

func (r *Runtime) buildPromptMessages() []llm.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	msgs := make([]llm.Message, 0, len(r.history)+1)
	if r.ctxMgr != nil {
		if sys := r.ctxMgr.BuildSystemMessage(); sys != "" {
			msgs = append(msgs, llm.Message{Role: "system", Content: sys})
		}
	}
	msgs = append(msgs, r.history...)
	return msgs
}

func (r *Runtime) appendToolHistoryNote(note string) {
	if strings.TrimSpace(note) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.history) - 1; i >= 0; i-- {
		if r.history[i].Role == "tool" {
			r.history[i].Content += "\n" + note
			return
		}
	}
}

func (r *Runtime) runFinalSummaryStep(ctx context.Context, turnID string, provCfg config.ProviderConfig, roleCfg config.RoleConfig) (handled bool, emittedCancel bool) {
	if ctx != nil && ctx.Err() != nil {
		return true, false
	}
	req := llm.StreamRequest{
		SessionID:    r.sessionID,
		TurnID:       turnID,
		Provider:     provCfg,
		ProviderName: roleCfg.Provider,
		Model:        roleCfg.Model,
		Effort:       roleCfg.Effort,
		MaxTokens:    roleCfg.MaxTokens,
		Temperature:  roleCfg.Temperature,
		Messages:     r.buildPromptMessages(),
		Tools:        nil,
	}
	res, err := r.streamSingleSlot(ctx, provCfg, req, r.bus)
	if err != nil {
		return errors.Is(err, context.Canceled), res.FinishReason == "cancelled"
	}
	if strings.TrimSpace(res.Text) == "" {
		return false, false
	}
	r.mu.Lock()
	r.history = append(r.history, llm.Message{
		Role:    "assistant",
		Content: res.Text,
	})
	r.mu.Unlock()
	return true, false
}

func (r *Runtime) executeToolBatch(ctx context.Context, turnID string, roleCfg config.RoleConfig, seq uint64, calls []llm.ToolCall) (uint64, bool, bool) {
	// Snapshot mutated paths into a shadow checkpoint before executing mutating tools.
	var mutatingFiles []string
	var mutatingLabels []string
	for _, tc := range calls {
		tool, ok := r.registry.Get(tc.Name)
		if !ok || tool.ReadOnly() {
			continue
		}
		mutatingLabels = append(mutatingLabels, tc.Name)
		if p, ok := tc.Arguments["path"].(string); ok && strings.TrimSpace(p) != "" {
			mutatingFiles = append(mutatingFiles, p)
		}
	}

	if len(mutatingFiles) > 0 && r.checkpoints != nil {
		man, err := r.checkpoints.Create(r.sessionID, turnID, seq, strings.Join(mutatingLabels, ", "), mutatingFiles)
		if err == nil && r.bus != nil {
			chkEnv, cErr := event.NewEnvelope(r.sessionID, turnID, event.TypeCheckpoint, event.CheckpointPayload{
				CheckpointID:       man.CheckpointID,
				ParentCheckpointID: man.ParentCheckpointID,
				EventSeq:           man.EventSeq,
				BatchLabel:         man.BatchLabel,
				Files:              mutatingFiles,
			})
			if cErr == nil {
				if committed, pErr := r.bus.Publish(ctx, chkEnv); pErr == nil {
					seq = committed.Seq
				}
			}
		}
	}

	anyOK := false
	anyMutatedOK := false

	for _, tc := range calls {
		if ctx.Err() != nil {
			return seq, anyMutatedOK, len(calls) > 0 && !anyOK
		}
		tool, ok := r.registry.Get(tc.Name)
		var result tools.Result
		if !ok {
			result = tools.Result{
				OK:      false,
				Summary: "unknown tool: " + tc.Name,
				Output:  fmt.Sprintf("tool %q is not registered", tc.Name),
			}
		} else if rawErr, hasRaw := tc.Arguments["_raw"].(string); hasRaw {
			preview := rawErr
			if len(preview) > 160 {
				preview = preview[:160] + "..."
			}
			result = tools.Result{
				OK:      false,
				Summary: tc.Name + ": malformed or truncated JSON arguments",
				Output: fmt.Sprintf(
					"Tool %q received invalid/truncated JSON arguments (likely hit max_tokens). Retry with valid JSON or smaller writes/edits. Prefix: %q",
					tc.Name, preview,
				),
			}
		} else if roleCfg.ReadOnly && !tool.ReadOnly() {
			result = tools.Result{
				OK:      false,
				Summary: "read-only role blocked " + tc.Name,
				Output:  fmt.Sprintf("tool %q is blocked in read-only mode", tc.Name),
			}
		} else {
			ec := tools.ExecContext{
				WorkspaceRoot:  r.cwd,
				Bus:            r.bus,
				SessionID:      r.sessionID,
				TurnID:         turnID,
				CallID:         tc.ID,
				Config:         r.cfg,
				PermissionGate: &runtimePermGate{rt: r, turnID: turnID},
				DiffReviewer:   r.diffReviewer(turnID),
				Checkpoints:    r.checkpoints,
				SessionAllows:  r.sessionAllows,
				ExploreSpawner: r,
				LSP:            r.lspMgr,
				SessionCodec:   r.sessionCodec,
			}
			execRes, err := tool.Execute(ctx, ec, tc.Arguments)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return seq, anyMutatedOK, len(calls) > 0 && !anyOK
				}
				result = tools.Result{OK: false, Summary: tc.Name + " error", Output: err.Error()}
			} else {
				result = execRes
			}
		}

		if result.OK {
			anyOK = true
			if ok && !tool.ReadOnly() {
				anyMutatedOK = true
			}
		}

		if r.bus != nil {
			resEnv, err := event.NewEnvelope(r.sessionID, turnID, event.TypeToolResult, event.ToolResultPayload{
				CallID:    tc.ID,
				Name:      tc.Name,
				OK:        result.OK,
				Summary:   result.Summary,
				Output:    result.Output,
				Truncated: result.Truncated,
			})
			if err == nil {
				if committed, pErr := r.bus.Publish(ctx, resEnv); pErr == nil {
					seq = committed.Seq
				}
			}
		}

		r.mu.Lock()
		r.history = append(r.history, llm.Message{
			Role:       "tool",
			ToolCallID: tc.ID,
			Content:    capToolOutputForHistory(result.Output, maxHistoryToolOutputBytes),
		})
		if len(result.Images) > 0 {
			r.history = append(r.history, llm.Message{
				Role:    "user",
				Content: fmt.Sprintf("Image attached from %s tool:", tc.Name),
				Images:  result.Images,
			})
		}
		r.mu.Unlock()
	}
	return seq, anyMutatedOK, len(calls) > 0 && !anyOK
}

func (r *Runtime) isYeetMode() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeRole == config.RoleYeet
}

func (r *Runtime) diffReviewer(turnID string) tools.DiffReviewer {
	if r.autoApprove || r.isYeetMode() || r.bus == nil {
		return nil
	}
	return &runtimeDiffReviewer{rt: r, turnID: turnID}
}

type runtimePermGate struct {
	rt     *Runtime
	turnID string
}

func (g *runtimePermGate) Request(ctx context.Context, req event.PermissionRequestPayload) (event.PermissionDecisionPayload, error) {
	if g.rt.autoApprove || g.rt.isYeetMode() {
		return event.PermissionDecisionPayload{
			RequestID: req.RequestID,
			CallID:    req.CallID,
			Decision:  "allow_once",
		}, nil
	}
	ch := make(chan event.PermissionDecisionPayload, 1)
	g.rt.gateMu.Lock()
	g.rt.permWaiters[req.RequestID] = ch
	g.rt.gateMu.Unlock()

	cleanup := func() {
		g.rt.gateMu.Lock()
		delete(g.rt.permWaiters, req.RequestID)
		g.rt.gateMu.Unlock()
	}

	if g.rt.bus != nil {
		env, err := event.NewEnvelope(g.rt.sessionID, g.turnID, event.TypePermissionRequest, req)
		if err != nil {
			cleanup()
			return event.PermissionDecisionPayload{}, err
		}
		if _, err := g.rt.bus.Publish(ctx, env); err != nil {
			cleanup()
			return event.PermissionDecisionPayload{}, err
		}
	}

	select {
	case dec := <-ch:
		return dec, nil
	case <-ctx.Done():
		cleanup()
		return event.PermissionDecisionPayload{}, ctx.Err()
	}
}

type runtimeDiffReviewer struct {
	rt     *Runtime
	turnID string
}

func (d *runtimeDiffReviewer) Review(ctx context.Context, fd diff.FileDiff) (tools.DiffReviewResult, error) {
	diffID := event.NewID("dif")
	ch := make(chan tools.DiffReviewResult, 1)
	d.rt.gateMu.Lock()
	d.rt.diffWaiters[diffID] = ch
	d.rt.gateMu.Unlock()

	cleanup := func() {
		d.rt.gateMu.Lock()
		delete(d.rt.diffWaiters, diffID)
		d.rt.gateMu.Unlock()
	}

	if d.rt.bus != nil {
		env, err := event.NewEnvelope(d.rt.sessionID, d.turnID, event.TypeFileDiff, event.FileDiffPayload{
			DiffID:    diffID,
			Path:      fd.Path,
			Unified:   fd.Unified,
			Hunks:     len(fd.Hunks),
			Additions: fd.Additions,
			Deletions: fd.Deletions,
			Status:    "pending",
		})
		if err != nil {
			cleanup()
			return tools.DiffReviewResult{}, err
		}
		if _, err := d.rt.bus.Publish(ctx, env); err != nil {
			cleanup()
			return tools.DiffReviewResult{}, err
		}
	}

	select {
	case res := <-ch:
		return res, nil
	case <-ctx.Done():
		cleanup()
		return tools.DiffReviewResult{}, ctx.Err()
	}
}

func (r *Runtime) emitError(code, msg string) {
	if r.bus == nil {
		return
	}
	env, err := event.NewEnvelope(r.sessionID, "", event.TypeError, event.ErrorPayload{
		Code:    code,
		Message: msg,
		Fatal:   false,
	})
	if err == nil {
		_, _ = r.bus.Publish(context.Background(), env)
	}
}

func capToolOutputForHistory(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	headLen := maxBytes * 7 / 10
	tailLen := maxBytes - headLen - 128
	if tailLen < 0 {
		tailLen = 0
	}
	dropped := len(s) - headLen - tailLen
	if tailLen == 0 {
		return s[:headLen] + fmt.Sprintf("\n...[truncated %d bytes to fit context budget]", len(s)-headLen)
	}
	return s[:headLen] + fmt.Sprintf("\n...[truncated %d bytes to fit context budget]...\n", dropped) + s[len(s)-tailLen:]
}

func (r *Runtime) streamSingleSlot(ctx context.Context, provCfg config.ProviderConfig, req llm.StreamRequest, targetBus *bus.Bus) (llm.StreamResult, error) {
	if provCfg.SingleSlot || provCfg.Kind == config.ProviderUnbiasedStrata || provCfg.Kind == config.ProviderLlamaCpp || provCfg.Kind == config.ProviderNInfer {
		if !r.slotMu.TryLock() {
			if targetBus != nil {
				if env, err := event.NewEnvelope(req.SessionID, req.TurnID, event.TypeEngineStatus, event.EngineStatusPayload{
					State:   "busy",
					Model:   req.Model,
					Message: "waiting for single-slot engine lock...",
				}); err == nil {
					_, _ = targetBus.Publish(context.Background(), env)
				}
			}
			r.slotMu.Lock()
		}
		defer r.slotMu.Unlock()
		if ctx != nil && ctx.Err() != nil {
			return llm.StreamResult{}, ctx.Err()
		}
		if r.supervisor != nil && r.supervisor.Config().Kind != config.ProviderLocalOpenAI {
			if _, hErr := engine.PreTurnHandshake(ctx, r.prober, r.supervisor.Config().Limits); hErr != nil {
				r.emitError("vram_handshake", hErr.Error())
				return llm.StreamResult{}, hErr
			}
			if wErr := r.supervisor.WaitSlotIdle(ctx); wErr != nil {
				return llm.StreamResult{}, wErr
			}
		}
	}
	return r.streamer.StreamChat(ctx, req, targetBus)
}

func (r *Runtime) handleEngineCommand(ctx context.Context, subcmd string) error {
	if r.supervisor == nil {
		r.emitError("engine_unavailable", "no local engine supervisor configured")
		return errors.New("engine supervisor not configured")
	}
	supCfg := r.supervisor.Config()
	drvName := engine.DriverDisplayName(supCfg.Kind, supCfg.EngineBin)
	switch strings.ToLower(subcmd) {
	case "", "status":
		st, err := r.supervisor.ProbeHealth(ctx)
		gpu, ram, limits := r.HardwareSnapshot(ctx)
		stateStr := "offline"
		msg := fmt.Sprintf("%s engine offline", drvName)
		if err == nil && st.Loaded {
			stateStr = "online"
			msg = fmt.Sprintf("[%s] model=%s ctx=%d busy=%v", drvName, st.Model, st.MaxContext, st.Busy)
		}
		if r.bus != nil {
			env, _ := event.NewEnvelope(r.sessionID, "", event.TypeEngineStatus, event.EngineStatusPayload{
				State:          stateStr,
				Endpoint:       r.supervisor.BaseURL(),
				Model:          st.Model,
				MaxContext:     st.MaxContext,
				VRAMFreeMiB:    gpu.FreeMiB,
				VRAMTotalMiB:   gpu.TotalMiB,
				VRAMReserveMiB: limits.VRAMReserveMiB,
				RAMAvailMiB:    ram.AvailableMiB,
				Message:        msg,
			})
			_, _ = r.bus.Publish(ctx, env)
		}
		return nil
	case "start":
		_, _, err := r.supervisor.EnsureRunning(ctx)
		if err != nil {
			r.emitError("engine_start", err.Error())
		}
		return err
	case "stop", "stop-all":
		report, err := engine.StopAllEngines(ctx, r.cfg, r.prober)
		if err != nil {
			r.emitError("engine_stop", err.Error())
			return err
		}
		if r.bus != nil {
			env, _ := event.NewEnvelope(r.sessionID, "", event.TypeEngineStatus, event.EngineStatusPayload{
				State:        "offline",
				Endpoint:     r.supervisor.BaseURL(),
				VRAMFreeMiB:  report.GPU.FreeMiB,
				VRAMTotalMiB: report.GPU.TotalMiB,
				Message:      fmt.Sprintf("stopped %d scopes, %d pids", len(report.StoppedScopes), len(report.StoppedPIDs)),
			})
			_, _ = r.bus.Publish(ctx, env)
		}
		return nil
	case "restart":
		_, _, err := r.supervisor.ApplyLimitsAndRestart(ctx, r.supervisor.Config().Limits)
		if err != nil {
			r.emitError("engine_restart", err.Error())
		}
		return err
	default:
		r.emitError("engine_cmd", "usage: /engine [status|start|stop|restart]")
		return nil
	}
}

func (r *Runtime) emitInfoMessage(ctx context.Context, markdown string) {
	if r.bus == nil || strings.TrimSpace(markdown) == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	turnID := event.NewID("info")
	txtEnv, err := event.NewEnvelope(r.sessionID, turnID, event.TypeTextDelta, event.TextDeltaPayload{
		BlockID: event.NewID("txt"),
		Delta:   markdown,
	})
	if err == nil {
		_, _ = r.bus.Publish(ctx, txtEnv)
	}
	doneEnv, err := event.NewEnvelope(r.sessionID, turnID, event.TypeTurnDone, event.TurnDonePayload{
		FinishReason: "stop",
	})
	if err == nil {
		_, _ = r.bus.Publish(ctx, doneEnv)
	}
}

func (r *Runtime) handleSkillsCommand(ctx context.Context, arg string) error {
	if arg != "" {
		if pill, ok := r.ActivateSkill(ctx, arg); ok {
			r.emitInfoMessage(ctx, fmt.Sprintf("Activated skill **@%s** persistently for this session (`%d` tokens).", pill.Label, pill.Tokens))
			return nil
		}
		r.emitError("skill_not_found", fmt.Sprintf("skill %q not found", arg))
		return nil
	}
	all := skills.Discover(r.cwd)
	active := make(map[string]bool)
	if r.ctxMgr != nil {
		for _, p := range r.ctxMgr.Pills() {
			if p.Kind == "skill" {
				active[strings.ToLower(p.Label)] = true
			}
		}
	}
	var b strings.Builder
	b.WriteString("### Available Skills (`@<name>` to activate persistently)\n\n")
	for _, sk := range all {
		mark := " "
		if active[strings.ToLower(sk.Name)] {
			mark = "★"
		}
		fmt.Fprintf(&b, "- `%s` **@%s** (%s) — %s\n", mark, sk.Name, sk.Source, sk.Description)
	}
	r.emitInfoMessage(ctx, b.String())
	return nil
}

func (r *Runtime) handleFirecrawlCommand(ctx context.Context, arg string) error {
	fields := strings.Fields(arg)
	if len(fields) >= 2 && (fields[0] == "set" || fields[0] == "url") {
		newURL := strings.TrimRight(fields[1], "/")
		newToken := ""
		if len(fields) >= 3 {
			newToken = fields[2]
		}
		r.mu.Lock()
		r.cfg.Web.FirecrawlURL = newURL
		if newToken != "" {
			r.cfg.Web.FirecrawlToken = newToken
		}
		curTok := r.cfg.Web.FirecrawlToken
		r.mu.Unlock()
		if err := config.SaveFirecrawlConfig(config.DefaultUserConfigPath(), newURL, newToken); err != nil {
			r.emitError("firecrawl_save", err.Error())
			return err
		}
		ok, detail, _ := web.ProbeFirecrawlHealth(ctx, newURL, curTok)
		r.emitInfoMessage(ctx, fmt.Sprintf("Saved Firecrawl Local URL `%s` (healthy=%v: %s).", newURL, ok, detail))
		return nil
	}
	if len(fields) >= 2 && fields[0] == "token" {
		tok := fields[1]
		r.mu.Lock()
		r.cfg.Web.FirecrawlToken = tok
		curURL := r.cfg.Web.FirecrawlURL
		r.mu.Unlock()
		if err := config.SaveFirecrawlConfig(config.DefaultUserConfigPath(), curURL, tok); err != nil {
			r.emitError("firecrawl_save", err.Error())
			return err
		}
		ok, detail, _ := web.ProbeFirecrawlHealth(ctx, curURL, tok)
		r.emitInfoMessage(ctx, fmt.Sprintf("Saved Firecrawl Local bearer token for `%s` (healthy=%v: %s).", curURL, ok, detail))
		return nil
	}

	r.mu.Lock()
	fcURL := r.cfg.Web.FirecrawlURL
	fcTok := r.cfg.Web.FirecrawlToken
	r.mu.Unlock()
	ok, detail, _ := web.ProbeFirecrawlHealth(ctx, fcURL, fcTok)
	tokState := "not set"
	if fcTok != "" {
		tokState = "configured"
	}
	msg := fmt.Sprintf(
		"### Firecrawl Local Status\n- URL: `%s`\n- Token: `%s`\n- Health: `%v` (%s)\n\nTo update: `/firecrawl set <url> [bearer_token]` or `/firecrawl token <bearer_token>`",
		fcURL, tokState, ok, detail,
	)
	r.emitInfoMessage(ctx, msg)
	return nil
}

func (r *Runtime) handleProfileCommand(ctx context.Context, arg string) error {
	if arg == "" || strings.EqualFold(arg, "list") {
		profiles, err := r.AvailableProfiles()
		if err != nil {
			r.emitError("profile_list", err.Error())
			return err
		}
		r.mu.Lock()
		active := r.cfg.ActiveProfile
		r.mu.Unlock()
		var b strings.Builder
		b.WriteString("### YAML Profiles (`profiles/*.yaml`)\n\n")
		if len(profiles) == 0 {
			b.WriteString("No profiles found. Use `/profile save <name>` to create one.\n")
		}
		for _, p := range profiles {
			mark := " "
			if strings.EqualFold(p.Name, active) {
				mark = "★"
			}
			vramInfo := "full"
			ramInfo := "full"
			if p.Limits != nil {
				if mb := p.Limits.EffectiveVRAMMaxBudgetMiB(); mb > 0 {
					vramInfo = fmt.Sprintf("max %.1f GB (%d MiB)", float64(mb)/1024.0, mb)
				} else {
					vramInfo = fmt.Sprintf("reserve %d MiB", p.Limits.VRAMReserveMiB)
				}
				if sd := p.Limits.SystemdMemoryMaxArg(); sd != "" {
					ramInfo = fmt.Sprintf("max %g GiB (%s)", p.Limits.SystemdMemoryMaxGiB, sd)
				} else {
					ramInfo = fmt.Sprintf("reserve %d MiB", p.Limits.RAMReserveMiB)
				}
			}
			fmt.Fprintf(&b, "- `%s` **%s** (`%s` / `%s`) — VRAM: `%s`, RAM: `%s` (`%s`)\n",
				mark, p.Name, p.Engine.Provider, p.Engine.Model, vramInfo, ramInfo, p.SourcePath)
		}
		b.WriteString("\nUsage: `/profile use <name>` | `/profile save <name>` | `/profile prompt <text>` | `/profile rule <text>` | `Ctrl+L`")
		r.emitInfoMessage(ctx, b.String())
		return nil
	}

	fields := strings.Fields(arg)
	sub := strings.ToLower(fields[0])
	switch sub {
	case "use", "load":
		if len(fields) < 2 {
			r.emitError("profile_cmd", "usage: /profile use <name>")
			return nil
		}
		prof, err := r.ApplyProfile(ctx, fields[1], false)
		if err != nil {
			r.emitError("profile_use", err.Error())
			return err
		}
		r.emitInfoMessage(ctx, fmt.Sprintf("Switched to profile **%s** (`%s`). Run `/engine restart` or press `r` in `Ctrl+L` to restart the engine with updated VRAM/RAM limits.", prof.Name, prof.SourcePath))
		return nil
	case "save":
		if len(fields) < 2 {
			r.emitError("profile_cmd", "usage: /profile save <name>")
			return nil
		}
		saved, err := r.SaveCurrentProfile(ctx, fields[1], "")
		if err != nil {
			r.emitError("profile_save", err.Error())
			return err
		}
		r.emitInfoMessage(ctx, fmt.Sprintf("Saved profile **%s** to `%s`.", fields[1], saved))
		return nil
	case "prompt":
		text := strings.TrimSpace(strings.TrimPrefix(arg, fields[0]))
		r.SetProfileSystemPrompt(ctx, text)
		r.emitInfoMessage(ctx, "Updated session profile system prompt.")
		return nil
	case "rule":
		text := strings.TrimSpace(strings.TrimPrefix(arg, fields[0]))
		if text == "" {
			r.emitError("profile_cmd", "usage: /profile rule <rule text>")
			return nil
		}
		r.AddProfileRule(ctx, text)
		r.emitInfoMessage(ctx, fmt.Sprintf("Added profile rule: %s", text))
		return nil
	default:
		prof, err := r.ApplyProfile(ctx, fields[0], false)
		if err != nil {
			r.emitError("profile_use", err.Error())
			return err
		}
		r.emitInfoMessage(ctx, fmt.Sprintf("Switched to profile **%s** (`%s`).", prof.Name, prof.SourcePath))
		return nil
	}
}

var inlineImagePathRe = regexp.MustCompile(`(?i)(?:~|/)?[^\s"'<>]+\.(?:png|jpe?g|webp|gif|bmp)`)

func (r *Runtime) buildUserPromptContent(text string, pinned []string) (string, []llm.ImageAttachment) {
	candidates := append([]string(nil), pinned...)
	for _, m := range inlineImagePathRe.FindAllString(text, -1) {
		candidates = append(candidates, m)
	}
	if len(candidates) == 0 {
		return text, nil
	}

	absRoot := ""
	if strings.TrimSpace(r.cwd) != "" {
		absRoot, _ = filepath.Abs(r.cwd)
	}

	var attachments []string
	var images []llm.ImageAttachment
	seen := make(map[string]struct{}, len(candidates))
	for _, rawRef := range candidates {
		ref := strings.TrimSpace(strings.TrimPrefix(rawRef, "@"))
		if ref == "" || ref == "." {
			continue
		}
		if strings.EqualFold(ref, "clipboard") || strings.EqualFold(ref, "clip") {
			saveDir := os.TempDir()
			if absRoot != "" {
				saveDir = filepath.Join(absRoot, ".lostra", "clipboard")
			}
			if saved, mime, err := clipboard.ReadImageWithCodec(saveDir, r.sessionCodec); err == nil {
				if data, rErr := clipboard.ReadImageFile(saved, r.sessionCodec); rErr == nil && len(data) <= 16*1024*1024 {
					images = append(images, llm.ImageAttachment{
						Path:       filepath.ToSlash(saved),
						MIMEType:   mime,
						Base64Data: base64.StdEncoding.EncodeToString(data),
					})
				}
			}
			continue
		}
		if _, ok := skills.Find(r.cwd, ref); ok {
			continue
		}

		expanded := ref
		if expanded == "~" || strings.HasPrefix(expanded, "~/") {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				if expanded == "~" {
					expanded = home
				} else {
					expanded = filepath.Join(home, expanded[2:])
				}
			}
		}

		var full string
		inWS := false
		if filepath.IsAbs(expanded) {
			full = filepath.Clean(expanded)
			if absRoot != "" && strings.HasPrefix(full, absRoot+string(filepath.Separator)) {
				inWS = true
			}
		} else if absRoot != "" {
			clean := filepath.Clean(expanded)
			full = filepath.Join(absRoot, clean)
			inWS = strings.HasPrefix(full, absRoot+string(filepath.Separator))
		} else {
			continue
		}

		if _, ok := seen[full]; ok {
			continue
		}
		seen[full] = struct{}{}

		info, err := os.Stat(full)
		if err != nil || info.IsDir() {
			continue
		}
		if mime := imageMIMEForExt(filepath.Ext(full)); mime != "" {
			if info.Size() <= 16*1024*1024+1024 {
				if data, rErr := clipboard.ReadImageFile(full, r.sessionCodec); rErr == nil && len(data) <= 16*1024*1024 {
					disp := filepath.ToSlash(ref)
					if inWS && absRoot != "" {
						if rel, rErr2 := filepath.Rel(absRoot, full); rErr2 == nil {
							disp = filepath.ToSlash(rel)
						}
					}
					images = append(images, llm.ImageAttachment{
						Path:       disp,
						MIMEType:   mime,
						Base64Data: base64.StdEncoding.EncodeToString(data),
					})
				}
			}
			continue
		}
		if !inWS || info.Size() > maxPinnedFileBytes {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		rel := filepath.ToSlash(ref)
		if absRoot != "" {
			if rPath, rErr2 := filepath.Rel(absRoot, full); rErr2 == nil {
				rel = filepath.ToSlash(rPath)
			}
		}
		attachments = append(attachments, fmt.Sprintf("<pinned_file path=%q>\n%s\n</pinned_file>", rel, string(data)))
	}
	if len(attachments) == 0 {
		return text, images
	}
	return text + "\n\n" + strings.Join(attachments, "\n\n"), images
}

func imageMIMEForExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	default:
		return ""
	}
}

func isContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	markers := []string{
		"exceeds the available context",
		"context_length_exceeded",
		"context length",
		"maximum context",
		"prompt is too long",
		"too many tokens",
		"kv cache is full",
		"n_ctx",
		"request too large",
	}
	for _, marker := range markers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (r *Runtime) maybeAutoTitle(ctx context.Context, beforeResponse bool) {
	r.mu.Lock()
	if r.sessionTitleSource == "user" {
		r.mu.Unlock()
		return
	}
	curTitle := r.sessionTitle
	userTurns := countUserMessages(r.history)
	if userTurns == 0 || userTurns > 3 {
		r.mu.Unlock()
		return
	}
	if beforeResponse && userTurns == 1 && curTitle != "" {
		r.mu.Unlock()
		return
	}
	inputs := titleInputsFromHistory(r.history)
	r.mu.Unlock()

	if len(inputs) == 0 {
		return
	}
	candidate := sessions.GenerateTitle(inputs)
	if strings.TrimSpace(candidate) == "" || candidate == curTitle {
		return
	}

	shouldUpdate := curTitle == "" || (!beforeResponse && (sessions.IsWeakTitle(curTitle) || userTurns <= 3))
	if !shouldUpdate {
		return
	}
	source := "auto"
	if userTurns > 1 || (!beforeResponse && curTitle != "") {
		source = "refined"
	}
	_ = r.SetSessionTitle(ctx, candidate, source)
}

func (r *Runtime) saveSessionMeta() {
	r.mu.Lock()
	sesDir := r.sessionDir
	storePath := r.storePath
	if strings.TrimSpace(sesDir) == "" || strings.TrimSpace(storePath) == "" {
		r.mu.Unlock()
		return
	}
	sid := r.sessionID
	title := r.sessionTitle
	titleSource := r.sessionTitleSource
	cwd := r.cwd
	role := r.activeRole
	roleCfg := r.roleConfigs[role]
	createdAt := r.sessionCreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	codec := r.sessionCodec
	histSnap := append([]llm.Message(nil), r.history...)
	chkMgr := r.checkpoints
	r.mu.Unlock()

	turnCount := countUserMessages(histSnap)
	var firstPrompt, lastPrompt string
	var previewLines []string
	toolCount := 0
	for _, msg := range histSnap {
		switch msg.Role {
		case "user":
			clean := strings.TrimSpace(msg.Content)
			if firstPrompt == "" {
				firstPrompt = clean
			}
			lastPrompt = clean
			if len(previewLines) < 8 {
				previewLines = append(previewLines, "You: "+singleLineSummary(clean, 80))
			}
		case "assistant":
			if len(msg.ToolCalls) > 0 {
				toolCount += len(msg.ToolCalls)
			}
			if clean := strings.TrimSpace(msg.Content); clean != "" && len(previewLines) < 8 {
				previewLines = append(previewLines, "AI: "+singleLineSummary(clean, 80))
			}
		}
	}
	chkCount := 0
	if chkMgr != nil {
		chkCount = len(chkMgr.List())
	}

	meta := sessions.SessionMeta{
		SessionID:       sid,
		Title:           title,
		TitleSource:     titleSource,
		Slug:            sessions.SlugifyTitle(title),
		CWD:             cwd,
		Role:            string(role),
		Provider:        roleCfg.Provider,
		Model:           roleCfg.Model,
		CreatedAt:       createdAt,
		UpdatedAt:       time.Now().UTC(),
		TurnCount:       turnCount,
		ToolCallCount:   toolCount,
		CheckpointCount: chkCount,
		FirstPrompt:     firstPrompt,
		LastPrompt:      lastPrompt,
		PreviewLines:    previewLines,
	}
	_ = sessions.WriteMeta(sesDir, meta, codec)
}

func countUserMessages(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

func titleInputsFromHistory(msgs []llm.Message) []sessions.TitleInput {
	var out []sessions.TitleInput
	userSeen := 0
	asstSeen := 0
	for _, m := range msgs {
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		if m.Role == "user" && userSeen < 3 {
			out = append(out, sessions.TitleInput{Role: "user", Text: m.Content})
			userSeen++
		} else if m.Role == "assistant" && asstSeen < 2 {
			out = append(out, sessions.TitleInput{Role: "assistant", Text: m.Content})
			asstSeen++
		}
		if userSeen >= 3 && asstSeen >= 2 {
			break
		}
	}
	return out
}

func normalizeTitleLimit(raw string, maxRunes int) string {
	joined := strings.Join(strings.Fields(raw), " ")
	runes := []rune(joined)
	if maxRunes > 0 && len(runes) > maxRunes {
		return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
	}
	return joined
}

func singleLineSummary(raw string, maxLen int) string {
	joined := strings.Join(strings.Fields(raw), " ")
	if len(joined) <= maxLen {
		return joined
	}
	return joined[:maxLen-3] + "..."
}
