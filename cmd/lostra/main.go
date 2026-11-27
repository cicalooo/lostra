// Command lostra runs the lostra cleanroom local-inference coding agent TUI
// harness, headless runner, engine lifecycle CLI, or deterministic event-log replayer.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"
	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/engine"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/runtime"
	"lostra/internal/sessioncrypto"
	"lostra/internal/sessions"
	"lostra/internal/state"
	"lostra/internal/termguard"
	"lostra/internal/tui"
)

const version = "0.5.0-local"

func main() {
	if err := run(os.Args[1:]); err != nil {
		var sigErr *termguard.SignalError
		if errors.As(err, &sigErr) {
			os.Exit(130)
		}
		fmt.Fprintf(os.Stderr, "lostra: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("lostra", flag.ContinueOnError)
	var (
		showVersion    bool
		configPath     string
		checkConfig    bool
		headless       bool
		promptText     string
		replayPath     string
		replayJSON     bool
		fpsOverride    int
		installEngine  bool
		engineStatus   bool
		startEngine    bool
		stopEngine     bool
		vramReserve    int
		vramMaxBudget  int
		ramReserve     int
		maxContext     int
		kvResident     int
		maxToolSteps   int
		profileName    string
		listProfiles   bool
		continueLatest  bool
		resumeSession   string
		encryptSessions bool
		encryptDir      string
	)
	fs.BoolVar(&showVersion, "version", false, "print version and exit")
	fs.StringVar(&configPath, "config", "", "path to YAML config file")
	fs.BoolVar(&checkConfig, "check-config", false, "validate configuration and exit")
	fs.BoolVar(&headless, "headless", false, "run without launching the TUI")
	fs.StringVar(&promptText, "prompt", "", "single-shot prompt for --headless execution")
	fs.StringVar(&replayPath, "replay", "", "replay an NDJSON session log and print summary")
	fs.BoolVar(&replayJSON, "replay-json", false, "output deterministic JSON state when using --replay")
	fs.IntVar(&fpsOverride, "fps", 0, "override UI FPS (30-60)")
	fs.BoolVar(&installEngine, "install-engine", false, "cleanroom install UnbiasedStrata + CUDA libs and rewire PATH")
	fs.BoolVar(&engineStatus, "engine-status", false, "print UnbiasedStrata health, GPU VRAM, host RAM, and headroom limits")
	fs.BoolVar(&startEngine, "start-engine", false, "run VRAM/RAM handshake and launch UnbiasedStrata engine")
	fs.BoolVar(&stopEngine, "stop-engine", false, "globally stop all running local LLM engines and free VRAM")
	fs.IntVar(&vramReserve, "vram-reserve", 0, "override VRAM headroom reserve in MiB (>=256)")
	fs.IntVar(&vramMaxBudget, "vram-max-budget", -1, "override max GPU VRAM budget in MiB (0=auto)")
	fs.IntVar(&ramReserve, "ram-reserve", 0, "override host RAM headroom reserve in MiB (>=1024)")
	fs.IntVar(&maxContext, "max-context", 0, "override UnbiasedStrata max context tokens (>=4096)")
	fs.IntVar(&kvResident, "kv-resident", 0, "override UnbiasedStrata GPU-resident KV tokens (>=1024)")
	fs.IntVar(&maxToolSteps, "max-tool-steps", -1, "override max tool steps per turn (0=unlimited with loop guard)")
	fs.StringVar(&profileName, "profile", "", "apply a YAML profile preset by name (from ~/.config/lostra/profiles/ or .lostra/profiles/)")
	fs.BoolVar(&listProfiles, "list-profiles", false, "list discovered YAML profiles and exit")
	fs.BoolVar(&continueLatest, "c", false, "continue the most recent session in this workspace")
	fs.BoolVar(&continueLatest, "continue", false, "continue the most recent session in this workspace")
	fs.StringVar(&resumeSession, "session", "", "resume an existing session ID in this workspace")
	fs.BoolVar(&encryptSessions, "encrypt-sessions", false, "encrypt existing plaintext session logs, index, and clipboard images in place")
	fs.StringVar(&encryptDir, "encrypt-dir", "", "path to .lostra directory for --encrypt-sessions (defaults to ./.lostra)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if showVersion {
		fmt.Printf("lostra %s\n", version)
		return nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}

	if installEngine {
		return runInstallEngine(cwd)
	}

	var cfg config.Config
	if configPath != "" {
		cfg, err = config.LoadFile(configPath)
	} else {
		cfg, err = config.Load(config.DefaultSearchPaths(cwd)...)
	}
	if err != nil {
		return err
	}
	if listProfiles {
		return runListProfiles(cwd, cfg.ModelStores)
	}
	if strings.TrimSpace(profileName) != "" {
		prof, pErr := config.FindProfileWithStores(cwd, cfg.ModelStores, profileName)
		if pErr != nil {
			return pErr
		}
		if aErr := config.ApplyProfile(&cfg, prof); aErr != nil {
			return aErr
		}
	}
	if fpsOverride != 0 {
		cfg.UI.FPS = fpsOverride
	}
	if maxToolSteps >= 0 {
		cfg.MaxToolSteps = maxToolSteps
	}
	applyLimitOverrides(&cfg, vramReserve, vramMaxBudget, ramReserve, maxContext, kvResident)
	if err := cfg.Validate(); err != nil {
		return err
	}

	if checkConfig {
		strataCfg := findActiveEngineConfig(cfg)
		ctx := context.Background()
		gpu, _ := engine.DefaultProber{}.ProbeGPU(ctx)
		ram, _ := engine.DefaultProber{}.ProbeRAM(ctx)
		vramInfo := "unavailable"
		if gpu.Available {
			vramInfo = fmt.Sprintf("%d/%d MiB free (%s)", gpu.FreeMiB, gpu.TotalMiB, gpu.Name)
		}
		fmt.Printf("config ok: providers=%d roles=%d permissions=%d fps=%d\n",
			len(cfg.Providers), len(cfg.Roles), len(cfg.Permissions), cfg.UI.FPS)
		if strataCfg != nil {
			fmt.Printf("limits: vram_reserve=%d MiB floor=%d MiB ram_reserve=%d MiB max_ctx=%d kv_resident=%d\n",
				strataCfg.Limits.VRAMReserveMiB, strataCfg.Limits.VRAMMinFreeFloorMiB,
				strataCfg.Limits.RAMReserveMiB, strataCfg.Limits.MaxContext, strataCfg.Limits.KVResident)
		}
		fmt.Printf("hardware: gpu=%s ram_avail=%d MiB\n", vramInfo, ram.AvailableMiB)
		keyDisplay := "env:LOSTRA_SESSION_KEY"
		if strings.TrimSpace(os.Getenv("LOSTRA_SESSION_KEY")) == "" {
			if kp, kErr := sessioncrypto.ResolveKeyPath(cfg.Sessions.Encryption.KeyFile); kErr == nil {
				keyDisplay = kp
			}
		}
		encState := "disabled"
		if cfg.Sessions.Encryption.Enabled {
			encState = "enabled"
		}
		fmt.Printf("sessions_encryption=%s key_path=%s\n", encState, keyDisplay)
		return nil
	}

	if encryptSessions {
		return runEncryptSessions(cfg, cwd, encryptDir)
	}

	if replayPath != "" {
		return runReplay(cfg, replayPath, replayJSON)
	}

	if engineStatus {
		return runEngineStatus(cfg)
	}
	if startEngine {
		return runStartEngine(cfg)
	}
	if stopEngine {
		return runStopEngine(cfg)
	}

	bareHeadless := headless && strings.TrimSpace(promptText) == "" && !continueLatest && strings.TrimSpace(resumeSession) == ""
	var sessionCodec *sessioncrypto.Codec
	if !bareHeadless {
		sessionCodec, _, err = initSessionCodec(cfg, true)
		if err != nil {
			return err
		}
	}

	sessionID, sessionDir, storePath, resumedState, err := resolveSession(cwd, continueLatest, resumeSession, sessionCodec)
	if err != nil {
		return err
	}

	if headless {
		return runHeadless(cwd, sessionID, sessionDir, storePath, cfg, promptText, resumedState, sessionCodec)
	}

	if !term.IsTerminal(os.Stdin.Fd()) || !term.IsTerminal(os.Stdout.Fd()) {
		return errors.New("interactive TUI requires a TTY (use --headless or --replay for non-TTY execution)")
	}

	store, err := event.OpenStore(storePath, event.WithCodec(sessionCodec))
	if err != nil {
		return err
	}
	defer store.Close()

	b := bus.New(bus.WithStore(store))
	defer b.Close()
	defer func() {
		_ = b.CloseStore()
	}()

	st := resumedState
	if st == nil {
		initRole := config.RoleBuild
		if cfg.DefaultRole != "" {
			if _, ok := cfg.Roles[cfg.DefaultRole]; ok {
				initRole = cfg.DefaultRole
			}
		}
		buildRole := cfg.Roles[initRole]
		startEnv, err := event.NewEnvelope(sessionID, "", event.TypeSessionStarted, event.SessionStartedPayload{
			CWD:      cwd,
			Role:     string(initRole),
			Provider: buildRole.Provider,
			Model:    buildRole.Model,
			Effort:   string(buildRole.Effort),
		})
		if err != nil {
			return err
		}
		committedStart, err := b.Publish(context.Background(), startEnv)
		if err != nil {
			return err
		}
		st = state.NewSessionState()
		if err := st.Apply(committedStart); err != nil {
			return err
		}
	}

	client := llm.NewOpenAIClient(nil)
	rt := runtime.New(cfg, b, client, sessionID, cwd,
		runtime.WithSessionPaths(sessionDir, storePath),
		runtime.WithSessionCodec(sessionCodec),
	)
	if resumedState != nil {
		rt.RestoreFromState(resumedState)
	}
	defer rt.Close()

	// Never auto-load an inference engine on bare TUI launch; probe status passively in background.
	if sup := rt.Supervisor(); sup != nil {
		go func() {
			_ = rt.SubmitPrompt(context.Background(), "/engine status", nil)
		}()
	}

	guard := termguard.New(os.Stdin.Fd(), os.Stdout, os.Stderr, termguard.DefaultOptions())
	runErr := guard.RunProtected(context.Background(), func(ctx context.Context) error {
		return tui.Run(ctx, cfg, b, st, rt, cwd)
	})

	activeSessionID := rt.SessionID()
	if activeSessionID == "" {
		activeSessionID = sessionID
	}
	hasActivity := rt.HasUserTurns() || rt.IsResumedSession()
	if !hasActivity && st != nil && st.TurnCount > 0 {
		hasActivity = true
	}
	if hasActivity {
		turns := rt.TurnCount()
		if turns == 0 && st != nil {
			turns = st.TurnCount
		}
		endEnv, err := event.NewEnvelope(activeSessionID, "", event.TypeSessionEnded, event.SessionEndedPayload{
			Reason:     "exit",
			TotalTurns: turns,
		})
		if err == nil {
			_, _ = b.Publish(context.Background(), endEnv)
		}
		rt.SaveMeta()
	} else if emptyDir := rt.SessionDir(); emptyDir != "" {
		_ = b.CloseStore()
		_ = os.RemoveAll(emptyDir)
	}
	if sup := rt.Supervisor(); sup != nil && !sup.Config().KeepAliveOnExit {
		_ = sup.Stop()
	}
	return runErr
}

func runListProfiles(cwd string, stores config.ModelStoresConfig) error {
	profiles, err := config.DiscoverProfilesWithStores(cwd, stores)
	if err != nil {
		return err
	}
	if len(profiles) == 0 {
		fmt.Println("no profiles found")
		return nil
	}
	for _, p := range profiles {
		vram := "full"
		ram := "full"
		if p.Limits != nil {
			if mb := p.Limits.EffectiveVRAMMaxBudgetMiB(); mb > 0 {
				vram = fmt.Sprintf("max %.1f GB (%d MiB)", float64(mb)/1024.0, mb)
			} else {
				vram = fmt.Sprintf("reserve %d MiB", p.Limits.VRAMReserveMiB)
			}
			if sd := p.Limits.SystemdMemoryMaxArg(); sd != "" {
				ram = fmt.Sprintf("max %g GiB (%s)", p.Limits.SystemdMemoryMaxGiB, sd)
			} else {
				ram = fmt.Sprintf("reserve %d MiB", p.Limits.RAMReserveMiB)
			}
		}
		fmt.Printf("%-30s backend=%-11s model=%-28s vram=%-22s ram=%-20s (%s)\n",
			p.Name, engine.DriverDisplayName(p.Engine.Kind, p.Engine.EngineBin), p.Engine.Model, vram, ram, p.SourcePath)
	}
	return nil
}

func runInstallEngine(cwd string) error {
	candidates := []string{
		filepath.Join(cwd, "scripts", "install-unbiased-strata.sh"),
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "scripts", "install-unbiased-strata.sh"),
			filepath.Join(exeDir, "scripts", "install-unbiased-strata.sh"),
		)
	}
	for _, cand := range candidates {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			cmd := exec.Command("bash", cand)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			cmd.Stdin = os.Stdin
			return cmd.Run()
		}
	}
	return errors.New("scripts/install-unbiased-strata.sh not found")
}

func applyLimitOverrides(cfg *config.Config, vramReserve, vramMaxBudget, ramReserve, maxContext, kvResident int) {
	for name, prov := range cfg.Providers {
		if prov.Strata == nil {
			continue
		}
		sc := *prov.Strata
		if vramReserve > 0 {
			sc.Limits.VRAMReserveMiB = vramReserve
		}
		if vramMaxBudget >= 0 {
			sc.Limits.VRAMMaxBudgetMiB = vramMaxBudget
		}
		if ramReserve > 0 {
			sc.Limits.RAMReserveMiB = ramReserve
		}
		if maxContext > 0 {
			sc.Limits.MaxContext = maxContext
			prov.ContextWindow = maxContext
		}
		if kvResident > 0 {
			sc.Limits.KVResident = kvResident
		}
		prov.Strata = &sc
		cfg.Providers[name] = prov
	}
}

func findActiveEngineConfig(cfg config.Config) *config.StrataLaunchConfig {
	roleName := cfg.DefaultRole
	if roleName == "" {
		roleName = config.RoleBuild
	}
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
	if rc, ok := cfg.Roles[roleName]; ok {
		if p, ok := cfg.Providers[rc.Provider]; ok {
			if sc := toLaunch(p); sc != nil {
				return sc
			}
		}
	}
	for _, p := range cfg.Providers {
		if sc := toLaunch(p); sc != nil {
			return sc
		}
	}
	return nil
}

func runEngineStatus(cfg config.Config) error {
	sc := findActiveEngineConfig(cfg)
	if sc == nil {
		return errors.New("no local inference provider configured")
	}
	ctx := context.Background()
	sup := engine.NewSupervisor(*sc, nil, "", engine.DefaultProber{})
	gpu, gpuErr := engine.DefaultProber{}.ProbeGPU(ctx)
	ram, ramErr := engine.DefaultProber{}.ProbeRAM(ctx)
	health, hErr := sup.ProbeHealth(ctx)
	var (
		bundle engine.ModelBundle
		bErr   error
	)
	if strings.TrimSpace(sc.ModelStoreDir) != "" {
		bundle, bErr = engine.DiscoverModelBundle(sc.ModelStoreDir)
	}
	var (
		plan engine.HandshakePlan
		pErr error
	)
	if hErr == nil && health.Loaded {
		freeMiB, postWarns := engine.PostLoadHandshake(ctx, engine.DefaultProber{}, sc.Limits, gpu.FreeMiB)
		plan = engine.HandshakePlan{
			GPU:             gpu,
			RAM:             ram,
			EffectiveLimits: sc.Limits,
			Warnings:        postWarns,
			Safe:            freeMiB >= 512 || gpu.Available == false,
		}
	} else {
		plan, pErr = engine.PreSpawnHandshake(ctx, engine.DefaultProber{}, sc.Limits, bundle)
	}

	out := map[string]any{
		"backend":         engine.DriverDisplayName(sc.Kind, sc.EngineBin),
		"endpoint":        sup.BaseURL(),
		"health":          health,
		"health_error":    errString(hErr),
		"gpu":             gpu,
		"gpu_error":       errString(gpuErr),
		"ram":             ram,
		"ram_error":       errString(ramErr),
		"model_bundle":    bundle,
		"bundle_error":    errString(bErr),
		"handshake_plan":  plan,
		"handshake_error": errString(pErr),
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func runStartEngine(cfg config.Config) error {
	sc := findActiveEngineConfig(cfg)
	if sc == nil {
		return errors.New("no local inference provider configured")
	}
	sup := engine.NewSupervisor(*sc, nil, "", engine.DefaultProber{})
	plan, health, err := sup.EnsureRunning(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("engine online: backend=%s endpoint=%s model=%s ctx=%d vram_free=%d MiB effective_reserve=%d MiB\n",
		engine.DriverDisplayName(sc.Kind, sc.EngineBin), sup.BaseURL(), health.Model, health.MaxContext, plan.GPU.FreeMiB, plan.EffectiveLimits.VRAMReserveMiB)
	for _, adj := range plan.Adjustments {
		fmt.Printf("  adjustment: %s\n", adj)
	}
	for _, warn := range plan.Warnings {
		fmt.Printf("  warning: %s\n", warn)
	}
	return nil
}

func runStopEngine(cfg config.Config) error {
	report, err := engine.StopAllEngines(context.Background(), cfg, engine.DefaultProber{})
	if err != nil {
		return err
	}
	fmt.Printf("lostra stop-engine: scopes_stopped=%d pids_stopped=%d", len(report.StoppedScopes), len(report.StoppedPIDs))
	if report.GPU.Available {
		fmt.Printf(" vram_free=%d/%d MiB", report.GPU.FreeMiB, report.GPU.TotalMiB)
	}
	fmt.Println()
	for _, s := range report.StoppedScopes {
		fmt.Printf("  stopped scope: %s\n", s)
	}
	for _, pid := range report.StoppedPIDs {
		fmt.Printf("  stopped pid: %d\n", pid)
	}
	return nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func initSessionCodec(cfg config.Config, createIfMissing bool) (*sessioncrypto.Codec, string, error) {
	if !cfg.Sessions.Encryption.Enabled {
		return nil, "", nil
	}
	if createIfMissing {
		return sessioncrypto.LoadOrCreateCodec(cfg.Sessions.Encryption.KeyFile)
	}
	return sessioncrypto.LoadCodecIfExists(cfg.Sessions.Encryption.KeyFile)
}

func runEncryptSessions(cfg config.Config, cwd, encryptDir string) error {
	codec, keySource, err := sessioncrypto.LoadOrCreateCodec(cfg.Sessions.Encryption.KeyFile)
	if err != nil {
		return err
	}
	targetDir := strings.TrimSpace(encryptDir)
	if targetDir == "" {
		targetDir = filepath.Join(cwd, ".lostra")
	}
	rep, err := sessions.MigrateLostraDir(targetDir, codec)
	if err != nil {
		return err
	}
	fmt.Printf("sessions encrypted: dir=%s key=%s sessions_converted=%d sessions_already_encrypted=%d index_encrypted=%v clipboard_converted=%d clipboard_already_encrypted=%d\n",
		targetDir, keySource, rep.SessionsEncrypted, rep.SessionsAlreadyEncrypted, rep.IndexEncrypted, rep.ClipboardEncrypted, rep.ClipboardAlreadyEncrypted)
	return nil
}

func resolveSession(cwd string, continueLatest bool, explicitID string, codec *sessioncrypto.Codec) (sessionID, sessionDir, storePath string, resumed *state.SessionState, err error) {
	sessionsRoot := filepath.Join(cwd, ".lostra", "sessions")
	if strings.TrimSpace(explicitID) != "" {
		q := strings.TrimSpace(explicitID)
		sessionID = q
		sessionDir = filepath.Join(sessionsRoot, sessionID)
		storePath = filepath.Join(sessionDir, "events.ndjson")
		st, _, lErr := sessions.LoadTranscriptWithCodec(storePath, codec)
		if lErr == nil {
			return sessionID, sessionDir, storePath, st, nil
		}
		// Fallback: search by session ID prefix, slug, or title via Indexer.
		idx := sessions.NewIndexerWithCodec(sessionsRoot, codec)
		if _, rErr := idx.Refresh(); rErr == nil {
			if hits := idx.Search(q, 5); len(hits) > 0 {
				match := hits[0]
				st, _, lErr2 := sessions.LoadTranscriptWithCodec(match.EventsPath, codec)
				if lErr2 == nil {
					return match.SessionID, filepath.Dir(match.EventsPath), match.EventsPath, st, nil
				}
			}
		}
		return "", "", "", nil, fmt.Errorf("resume session %s: %w", sessionID, lErr)
	}
	if continueLatest {
		idx := sessions.NewIndexerWithCodec(sessionsRoot, codec)
		list, rErr := idx.Refresh()
		if rErr != nil {
			return "", "", "", nil, rErr
		}
		if len(list) == 0 {
			return "", "", "", nil, errors.New("no previous session found to continue (-c)")
		}
		latest := list[0]
		for _, item := range list {
			if item.TurnCount > 0 {
				latest = item
				break
			}
		}
		st, _, lErr := sessions.LoadTranscriptWithCodec(latest.EventsPath, codec)
		if lErr != nil {
			return "", "", "", nil, lErr
		}
		return latest.SessionID, filepath.Dir(latest.EventsPath), latest.EventsPath, st, nil
	}
	sessionID = sessions.NewSessionID(time.Now().UTC())
	sessionDir = filepath.Join(sessionsRoot, sessionID)
	storePath = filepath.Join(sessionDir, "events.ndjson")
	return sessionID, sessionDir, storePath, nil, nil
}

func runHeadless(cwd, sessionID, sessionDir, storePath string, cfg config.Config, prompt string, resumedState *state.SessionState, codec *sessioncrypto.Codec) error {
	if strings.TrimSpace(prompt) == "" {
		b := bus.New()
		defer b.Close()

		buildRole := cfg.Roles[config.RoleBuild]
		startEnv, err := event.NewEnvelope(sessionID, "", event.TypeSessionStarted, event.SessionStartedPayload{
			CWD:      cwd,
			Role:     string(config.RoleBuild),
			Provider: buildRole.Provider,
			Model:    buildRole.Model,
			Effort:   string(buildRole.Effort),
			Headless: true,
		})
		if err != nil {
			return err
		}
		committed, err := b.Publish(context.Background(), startEnv)
		if err != nil {
			return err
		}
		st := state.NewSessionState()
		if err := st.Apply(committed); err != nil {
			return err
		}
		fmt.Printf("lostra headless ready: session=%s role=%s provider=%s model=%s seq=%d\n",
			st.SessionID, st.ActiveRole, st.ActiveProvider, st.ActiveModel, st.LastSeq)
		return nil
	}

	store, err := event.OpenStore(storePath, event.WithCodec(codec))
	if err != nil {
		return err
	}
	defer store.Close()

	bPersisted := bus.New(bus.WithStore(store))
	defer bPersisted.Close()

	sub, err := bPersisted.Subscribe()
	if err != nil {
		return err
	}
	defer sub.Close()

	if resumedState == nil {
		buildRole := cfg.Roles[config.RoleBuild]
		if startEnv, sErr := event.NewEnvelope(sessionID, "", event.TypeSessionStarted, event.SessionStartedPayload{
			CWD:      cwd,
			Role:     string(config.RoleBuild),
			Provider: buildRole.Provider,
			Model:    buildRole.Model,
			Effort:   string(buildRole.Effort),
			Headless: true,
		}); sErr == nil {
			_, _ = bPersisted.Publish(context.Background(), startEnv)
		}
	}

	client := llm.NewOpenAIClient(nil)
	rt := runtime.New(cfg, bPersisted, client, sessionID, cwd,
		runtime.WithSessionPaths(sessionDir, storePath),
		runtime.WithSessionCodec(codec),
		runtime.WithAutoApprove(true),
	)
	if resumedState != nil {
		rt.RestoreFromState(resumedState)
	}
	defer rt.Close()

	if sup := rt.Supervisor(); sup != nil && sup.Config().AutoStart {
		if _, _, sErr := sup.EnsureRunning(context.Background()); sErr != nil {
			return fmt.Errorf("engine auto-start: %w", sErr)
		}
	}

	if err := rt.SubmitPrompt(context.Background(), prompt, nil); err != nil {
		return err
	}

	timeout := time.After(180 * time.Second)
	for {
		select {
		case env := <-sub.Events():
			if env.Type == event.TypeTextDelta {
				p, _ := event.DecodePayload[event.TextDeltaPayload](env)
				fmt.Print(p.Delta)
			}
			if env.Type == event.TypeError {
				p, _ := event.DecodePayload[event.ErrorPayload](env)
				return fmt.Errorf("%s: %s", p.Code, p.Message)
			}
			if env.Type == event.TypeTurnDone {
				p, _ := event.DecodePayload[event.TurnDonePayload](env)
				if p.FinishReason == "tool_calls" {
					continue
				}
				fmt.Println()
				if sup := rt.Supervisor(); sup != nil && !sup.Config().KeepAliveOnExit {
					_ = sup.Stop()
				}
				return nil
			}
		case <-timeout:
			return errors.New("headless prompt timed out")
		}
	}
}

func runReplay(cfg config.Config, path string, asJSON bool) error {
	codec, _, err := initSessionCodec(cfg, false)
	if err != nil {
		return err
	}
	st, envs, err := sessions.LoadTranscriptWithCodec(path, codec)
	if err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	fmt.Printf("replay ok: session=%s events=%d last_seq=%d turns=%d items=%d ended=%v\n",
		st.SessionID, len(envs), st.LastSeq, st.TurnCount, len(st.Items), st.Ended)
	return nil
}
