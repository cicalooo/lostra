package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
)

// HealthStatus mirrors unbiased-strata's GET /health JSON payload.
type HealthStatus struct {
	Status     string `json:"status"`
	Busy       bool   `json:"busy"`
	Service    string `json:"service"`
	Loaded     bool   `json:"loaded"`
	Model      string `json:"model"`
	MaxContext int    `json:"max_context"`
}

// PropsInfo mirrors unbiased-strata's GET /props JSON payload.
type PropsInfo struct {
	ModelAlias string `json:"model_alias"`
	ModelPath  string `json:"model_path"`
	TotalSlots int    `json:"total_slots"`
	Engine     string `json:"engine"`
	Modalities struct {
		Vision bool `json:"vision"`
		Audio  bool `json:"audio"`
	} `json:"modalities"`
	DefaultGenerationSettings struct {
		NCtx int `json:"n_ctx"`
	} `json:"default_generation_settings"`
}

// Supervisor manages the cleanroom UnbiasedStrata engine process, health/props
// probing, /tokenize counting, single-slot idle waiting, and VRAM handshakes.
type Supervisor struct {
	mu         sync.Mutex
	cfg        config.StrataLaunchConfig
	bus        *bus.Bus
	sessionID  string
	prober     HardwareProber
	httpClient *http.Client

	cmd                *exec.Cmd
	exitCh             chan error
	lastPlan           HandshakePlan
	engineReportedFree int
}

// NewSupervisor creates a Supervisor for cfg.
func NewSupervisor(cfg config.StrataLaunchConfig, b *bus.Bus, sessionID string, prober HardwareProber) *Supervisor {
	if prober == nil {
		prober = DefaultProber{}
	}
	return &Supervisor{
		cfg:        cfg,
		bus:        b,
		sessionID:  sessionID,
		prober:     prober,
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}
}

// SetSessionID updates the session ID attached to subsequent EngineStatus events.
func (s *Supervisor) SetSessionID(sessionID string) {
	s.mu.Lock()
	s.sessionID = sessionID
	s.mu.Unlock()
}

// BaseURL returns the root HTTP URL (without /v1) for /health, /props, /tokenize.
func (s *Supervisor) BaseURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	host := s.cfg.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := s.cfg.Port
	if port <= 0 {
		port = 18090
	}
	return fmt.Sprintf("http://%s:%d", host, port)
}

// Config returns a copy of the current StrataLaunchConfig.
func (s *Supervisor) Config() config.StrataLaunchConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// LastPlan returns the most recent HandshakePlan.
func (s *Supervisor) LastPlan() HandshakePlan {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPlan
}

// ProbeHealth queries health/model readiness on the configured local endpoint
// using the active backend driver.
func (s *Supervisor) ProbeHealth(ctx context.Context) (HealthStatus, error) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	drv := driverForConfig(cfg)
	return drv.ProbeHealth(ctx, s.httpClient, s.BaseURL(), cfg)
}

// ProbeProps queries GET /props on the configured local endpoint.
func (s *Supervisor) ProbeProps(ctx context.Context) (PropsInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.BaseURL()+"/props", nil)
	if err != nil {
		return PropsInfo{}, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return PropsInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return PropsInfo{}, fmt.Errorf("engine /props HTTP %d", resp.StatusCode)
	}
	var props PropsInfo
	if err := json.NewDecoder(resp.Body).Decode(&props); err != nil {
		return PropsInfo{}, err
	}
	return props, nil
}

// Tokenize calls POST /tokenize on the running engine to obtain an exact token count.
func (s *Supervisor) Tokenize(ctx context.Context, content string) (int, error) {
	bodyBytes, _ := json.Marshal(map[string]any{
		"content":       content,
		"add_special":   false,
		"parse_special": true,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.BaseURL()+"/tokenize", strings.NewReader(string(bodyBytes)))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("engine /tokenize HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Tokens []int `json:"tokens"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return 0, err
	}
	return len(parsed.Tokens), nil
}

var slotIdleWaitTimeout = 120 * time.Second

// WaitSlotIdle polls GET /health until busy == false (critical for Strata's
// single-slot architecture after a cancelled/steered turn).
func (s *Supervisor) WaitSlotIdle(ctx context.Context) error {
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	waitStart := time.Now()
	var lastEmit time.Time
	for {
		st, err := s.ProbeHealth(ctx)
		if err != nil {
			// If endpoint is unreachable, don't spin forever.
			return nil
		}
		if !st.Busy {
			return nil
		}
		if slotIdleWaitTimeout > 0 && time.Since(waitStart) >= slotIdleWaitTimeout {
			return fmt.Errorf("engine: slot remained busy for %s (engine may be wedged; try /engine restart)", slotIdleWaitTimeout.Round(time.Second))
		}
		if time.Since(waitStart) >= 1500*time.Millisecond && (lastEmit.IsZero() || time.Since(lastEmit) >= 3*time.Second) {
			lastEmit = time.Now()
			s.emitStatus(event.EngineStatusPayload{
				State:      "busy",
				Endpoint:   s.BaseURL(),
				Model:      st.Model,
				MaxContext: st.MaxContext,
				Message:    fmt.Sprintf("waiting for engine slot (%s)...", time.Since(waitStart).Round(time.Second)),
			})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func isInklingEngine(engineBin string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(engineBin)))
	return base == "strata-ik2" || base == "strata-ik2.bin" || base == "strata-inkling"
}

// BuildLaunchArgs constructs the exact frontend (`unbiased-strata`) and engine
// (`strata` or `strata-ik2`) argument lists from bundle and negotiated limits.
func (s *Supervisor) BuildLaunchArgs(bundle ModelBundle, limits config.ResourceLimitsConfig) (frontendArgs, engineArgs []string) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	return buildStrataLaunchParts(cfg, bundle, limits)
}

// BuildLaunchSpec builds the full driver LaunchSpec for the configured backend.
func (s *Supervisor) BuildLaunchSpec(bundle ModelBundle, limits config.ResourceLimitsConfig) (LaunchSpec, error) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	return driverForConfig(cfg).BuildLaunch(cfg, bundle, limits)
}

func modelMatches(running, desired string) bool {
	r := strings.ToLower(strings.TrimSpace(running))
	d := strings.ToLower(strings.TrimSpace(desired))
	if r == "" || d == "" {
		return true
	}
	return r == d || strings.Contains(r, d) || strings.Contains(d, r)
}

func serviceMatchesDriver(service string, cfg config.StrataLaunchConfig) bool {
	svc := strings.ToLower(strings.TrimSpace(service))
	if svc == "" {
		return true
	}
	switch cfg.Kind {
	case config.ProviderLlamaCpp:
		return strings.Contains(svc, "llama")
	case config.ProviderNInfer:
		return strings.Contains(svc, "ninfer")
	case "", config.ProviderUnbiasedStrata:
		return strings.Contains(svc, "strata")
	default:
		return true
	}
}

// EnsureRunning attaches to a matching already-loaded engine on the configured
// port, or stops conflicting local GPU engines, runs PreSpawnHandshake, and
// launches the configured backend driver until ready.
func (s *Supervisor) EnsureRunning(ctx context.Context) (HandshakePlan, HealthStatus, error) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	drv := driverForConfig(cfg)
	drvName := drv.DisplayName(cfg)

	if st, err := s.ProbeHealth(ctx); err == nil && st.Loaded {
		if !drv.Managed() || (serviceMatchesDriver(st.Service, cfg) && modelMatches(st.Model, cfg.Alias)) {
			gpu, _ := s.prober.ProbeGPU(ctx)
			ram, _ := s.prober.ProbeRAM(ctx)
			plan := HandshakePlan{GPU: gpu, RAM: ram, EffectiveLimits: cfg.Limits, Safe: true}
			s.mu.Lock()
			s.lastPlan = plan
			s.mu.Unlock()
			s.emitStatus(event.EngineStatusPayload{
				State:          "online",
				Endpoint:       s.BaseURL(),
				Model:          st.Model,
				MaxContext:     st.MaxContext,
				VRAMFreeMiB:    gpu.FreeMiB,
				VRAMTotalMiB:   gpu.TotalMiB,
				VRAMReserveMiB: cfg.Limits.VRAMReserveMiB,
				RAMAvailMiB:    ram.AvailableMiB,
				Message:        fmt.Sprintf("attached to warm %s engine", drvName),
			})
			return plan, st, nil
		}
	}

	if !drv.Managed() {
		s.emitStatus(event.EngineStatusPayload{
			State:    "offline",
			Endpoint: s.BaseURL(),
			Model:    cfg.Alias,
			Message:  fmt.Sprintf("external server offline at %s", s.BaseURL()),
		})
		return HandshakePlan{}, HealthStatus{}, fmt.Errorf("external server not reachable at %s", s.BaseURL())
	}

	// Stop any conflicting local GPU engine (different model or backend) before
	// probing free VRAM so switching profiles doesn't collide on 24 GB VRAM.
	if len(findRunningEnginePIDs()) > 0 {
		_, _ = StopAllEngines(ctx, config.Config{
			Providers: map[string]config.ProviderConfig{
				"active": {Kind: cfg.Kind, Strata: &cfg},
			},
		}, s.prober)
		time.Sleep(400 * time.Millisecond)
	}

	var (
		bundle ModelBundle
		err    error
	)
	if cfg.Kind != config.ProviderNInfer || strings.TrimSpace(cfg.ModelStoreDir) != "" || strings.TrimSpace(cfg.ConfigFile) == "" {
		_ = RepairRelativeMTPLink(cfg.ModelStoreDir)
		bundle, err = DiscoverModelBundle(cfg.ModelStoreDir)
		if err != nil {
			return HandshakePlan{}, HealthStatus{}, err
		}
	}

	plan, err := PreSpawnHandshake(ctx, s.prober, cfg.Limits, bundle)
	s.mu.Lock()
	s.lastPlan = plan
	s.mu.Unlock()
	if err != nil {
		s.emitStatus(event.EngineStatusPayload{
			State:       "offline",
			Endpoint:    s.BaseURL(),
			VRAMFreeMiB: plan.GPU.FreeMiB,
			RAMAvailMiB: plan.RAM.AvailableMiB,
			Message:     err.Error(),
		})
		return plan, HealthStatus{}, err
	}

	spec, err := drv.BuildLaunch(cfg, bundle, plan.EffectiveLimits)
	if err != nil {
		return plan, HealthStatus{}, err
	}

	var cmd *exec.Cmd
	if memMax := plan.EffectiveLimits.SystemdMemoryMaxArg(); memMax != "" {
		if systemdBin, lErr := exec.LookPath("systemd-run"); lErr == nil {
			sdArgs := []string{
				"--user", "--scope",
				"-p", "MemoryMax=" + memMax,
				"-p", "MemorySwapMax=0",
				spec.Binary,
			}
			sdArgs = append(sdArgs, spec.Args...)
			cmd = exec.Command(systemdBin, sdArgs...)
		}
	}
	if cmd == nil {
		cmd = exec.Command(spec.Binary, spec.Args...)
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = spec.Env

	logPath, pidPath := s.logAndPIDPaths(cfg)
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return plan, HealthStatus{}, fmt.Errorf("open engine log %s: %w", logPath, err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return plan, HealthStatus{}, fmt.Errorf("engine start failed (%s): %w", drvName, err)
	}
	_ = logFile.Close()
	if cmd.Process != nil {
		_ = os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644)
	}

	exitCh := make(chan error, 1)
	go func(c *exec.Cmd, ch chan error) {
		ch <- c.Wait()
		close(ch)
	}(cmd, exitCh)

	s.mu.Lock()
	s.cmd = cmd
	s.exitCh = exitCh
	s.engineReportedFree = 0
	s.mu.Unlock()

	s.emitStatus(event.EngineStatusPayload{
		State:          "loading",
		Endpoint:       s.BaseURL(),
		Model:          cfg.Alias,
		MaxContext:     plan.EffectiveLimits.MaxContext,
		VRAMFreeMiB:    plan.GPU.FreeMiB,
		VRAMTotalMiB:   plan.GPU.TotalMiB,
		VRAMReserveMiB: plan.EffectiveLimits.VRAMReserveMiB,
		RAMAvailMiB:    plan.RAM.AvailableMiB,
		Adjustments:    plan.Adjustments,
		Message:        fmt.Sprintf("starting %s engine", drvName),
	})

	// Poll /health until engine finishes loading weights or process exits early.
	readyTimeout := time.NewTimer(180 * time.Second)
	defer readyTimeout.Stop()
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()

	for {
		if st, hErr := s.ProbeHealth(ctx); hErr == nil && st.Loaded {
			repFree := scanEngineReportedVRAM(logPath)
			s.mu.Lock()
			s.engineReportedFree = repFree
			s.mu.Unlock()
			freeMiB, postWarns := PostLoadHandshake(ctx, s.prober, plan.EffectiveLimits, repFree)
			plan.Warnings = append(plan.Warnings, postWarns...)
			s.mu.Lock()
			s.lastPlan = plan
			s.mu.Unlock()

			stateStr := "online"
			msg := fmt.Sprintf("%s ready", drvName)
			if len(postWarns) > 0 {
				stateStr = "warning"
				msg = strings.Join(postWarns, "; ")
			}
			s.emitStatus(event.EngineStatusPayload{
				State:          stateStr,
				Endpoint:       s.BaseURL(),
				Model:          st.Model,
				MaxContext:     st.MaxContext,
				VRAMFreeMiB:    freeMiB,
				VRAMTotalMiB:   plan.GPU.TotalMiB,
				VRAMReserveMiB: plan.EffectiveLimits.VRAMReserveMiB,
				RAMAvailMiB:    plan.RAM.AvailableMiB,
				Adjustments:    plan.Adjustments,
				Message:        msg,
			})
			return plan, st, nil
		}

		select {
		case wErr := <-exitCh:
			_ = os.Remove(pidPath)
			return plan, HealthStatus{}, fmt.Errorf("%s exited before ready (%v); see %s", drvName, wErr, logPath)
		case <-ctx.Done():
			return plan, HealthStatus{}, ctx.Err()
		case <-readyTimeout.C:
			return plan, HealthStatus{}, fmt.Errorf("%s startup timed out waiting for ready", drvName)
		case <-ticker.C:
		}
	}
}

// ApplyLimitsAndRestart updates user-inducted resource limits, stops any running
// engine instance, and performs a fresh handshake + relaunch.
func (s *Supervisor) ApplyLimitsAndRestart(ctx context.Context, limits config.ResourceLimitsConfig) (HandshakePlan, HealthStatus, error) {
	if err := config.ValidateResourceLimits(limits); err != nil {
		return HandshakePlan{}, HealthStatus{}, err
	}
	s.mu.Lock()
	s.cfg.Limits = limits
	cfg := s.cfg
	s.mu.Unlock()

	if drv := driverForConfig(cfg); drv.Managed() {
		_, _ = StopAllEngines(ctx, config.Config{
			Providers: map[string]config.ProviderConfig{
				"active": {Kind: cfg.Kind, Strata: &cfg},
			},
		}, s.prober)
		time.Sleep(300 * time.Millisecond)
	}
	return s.EnsureRunning(ctx)
}

// UpdateLimits updates stored limits without restarting the running process.
func (s *Supervisor) UpdateLimits(limits config.ResourceLimitsConfig) error {
	if err := config.ValidateResourceLimits(limits); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg.Limits = limits
	s.mu.Unlock()
	return nil
}

// UpdateConfig replaces the supervisor's StrataLaunchConfig (e.g. on profile switch).
func (s *Supervisor) UpdateConfig(cfg config.StrataLaunchConfig) error {
	if err := config.ValidateResourceLimits(cfg.Limits); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	return nil
}

// Stop sends SIGTERM to the supervised process group (if any, including across CLI calls via PID file).
func (s *Supervisor) Stop() error {
	s.mu.Lock()
	cmd := s.cmd
	exitCh := s.exitCh
	cfg := s.cfg
	s.cmd = nil
	s.exitCh = nil
	s.mu.Unlock()

	if drv := driverForConfig(cfg); !drv.Managed() {
		return nil
	}

	_, pidPath := s.logAndPIDPaths(cfg)

	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if exitCh != nil {
			select {
			case <-exitCh:
			case <-time.After(3 * time.Second):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		}
	} else if rawPID, rErr := os.ReadFile(pidPath); rErr == nil {
		if pid, pErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); pErr == nil && pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if err := syscall.Kill(-pid, 0); err != nil {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
	_ = os.Remove(pidPath)

	s.emitStatus(event.EngineStatusPayload{
		State:    "offline",
		Endpoint: s.BaseURL(),
		Message:  "engine stopped",
	})
	return nil
}

func engineCacheDir() string {
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "lostra", "engines")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cache", "lostra", "engines")
	}
	return filepath.Join(os.TempDir(), "lostra-engines")
}

func (s *Supervisor) logAndPIDPaths(cfg config.StrataLaunchConfig) (logPath, pidPath string) {
	dir := engineCacheDir()
	if cfg.Kind == "" || cfg.Kind == config.ProviderUnbiasedStrata {
		return filepath.Join(dir, "unbiased-strata.log"), filepath.Join(dir, "unbiased-strata.pid")
	}
	stem := string(cfg.Kind)
	if stem == "" {
		stem = "engine"
	}
	return filepath.Join(dir, stem+".log"), filepath.Join(dir, stem+".pid")
}

func scanEngineReportedVRAM(logPath string) int {
	f, err := os.Open(logPath)
	if err != nil {
		return 0
	}
	defer f.Close()
	last := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if idx := strings.Index(line, "vram_free_mib="); idx >= 0 {
			fields := strings.Fields(line[idx+len("vram_free_mib="):])
			if len(fields) > 0 {
				if n, pErr := strconv.Atoi(strings.TrimSpace(fields[0])); pErr == nil {
					last = n
				}
			}
		}
	}
	return last
}

func (s *Supervisor) emitStatus(p event.EngineStatusPayload) {
	if s.bus == nil {
		return
	}
	s.mu.Lock()
	sid := s.sessionID
	s.mu.Unlock()
	env, err := event.NewEnvelope(sid, "", event.TypeEngineStatus, p)
	if err == nil {
		_, _ = s.bus.Publish(context.Background(), env)
	}
}

func setEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			out = append(out, prefix+val)
			replaced = true
		} else {
			out = append(out, entry)
		}
	}
	if !replaced {
		out = append(out, prefix+val)
	}
	return out
}

// StopReport summarizes all stopped scopes/processes and post-stop GPU VRAM.
type StopReport struct {
	StoppedScopes []string `json:"stopped_scopes,omitempty"`
	StoppedPIDs   []int    `json:"stopped_pids,omitempty"`
	GPU           GPUInfo  `json:"gpu"`
}

// StopAllEngines globally stops any running local inference engine regardless
// of model/engine backend (UnbiasedStrata, Strata, llama-server, ninfer, etc.)
// across supervised PIDs, systemd user scopes, and /proc processes.
func StopAllEngines(ctx context.Context, cfg config.Config, prober HardwareProber) (StopReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if prober == nil {
		prober = DefaultProber{}
	}
	var report StopReport

	// 1. Stop any configured managed engine supervisors + known PID files.
	seenPIDFiles := make(map[string]struct{})
	for _, p := range cfg.Providers {
		if p.Strata != nil && driverForConfig(*p.Strata).Managed() {
			sc := *p.Strata
			if sc.Kind == "" {
				sc.Kind = p.Kind
			}
			sup := NewSupervisor(sc, nil, "", prober)
			_, pidPath := sup.logAndPIDPaths(sc)
			seenPIDFiles[pidPath] = struct{}{}
			_ = sup.Stop()
		}
	}
	pidCandidates := []string{
		filepath.Join(engineCacheDir(), "unbiased-strata.pid"),
		filepath.Join(engineCacheDir(), "llama_cpp.pid"),
		filepath.Join(engineCacheDir(), "ninfer.pid"),
	}
	for _, pidFile := range pidCandidates {
		if _, ok := seenPIDFiles[pidFile]; ok {
			continue
		}
		seenPIDFiles[pidFile] = struct{}{}
		if pid := readPIDFile(pidFile); pid > 0 {
			killPIDSafe(pid, syscall.SIGTERM)
			report.StoppedPIDs = appendUniqueInt(report.StoppedPIDs, pid)
			_ = os.Remove(pidFile)
		}
	}

	// 2. Stop known and active engine systemd --user scopes.
	if _, err := exec.LookPath("systemctl"); err == nil {
		scopes := discoverEngineScopes(ctx)
		for _, scope := range scopes {
			if stopUserScope(ctx, scope) {
				report.StoppedScopes = append(report.StoppedScopes, scope)
			}
		}
	}

	// 3. Scan /proc for any remaining user-owned local engine processes.
	pids := findRunningEnginePIDs()
	for _, pid := range pids {
		killPIDSafe(pid, syscall.SIGTERM)
		report.StoppedPIDs = appendUniqueInt(report.StoppedPIDs, pid)
	}
	if len(pids) > 0 {
		deadline := time.Now().Add(2500 * time.Millisecond)
		for time.Now().Before(deadline) {
			alive := false
			for _, pid := range pids {
				if pidAlive(pid) {
					alive = true
					break
				}
			}
			if !alive {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		for _, pid := range pids {
			if pidAlive(pid) {
				killPIDSafe(pid, syscall.SIGKILL)
			}
		}
	}

	gpu, _ := prober.ProbeGPU(ctx)
	report.GPU = gpu
	return report, nil
}

func readPIDFile(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func discoverEngineScopes(ctx context.Context) []string {
	seen := make(map[string]struct{})
	var scopes []string

	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "systemctl", "--user", "list-units", "--type=scope", "--all", "--no-legend", "--plain").Output()
	if err != nil {
		return scopes
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		unit := fields[0]
		lower := strings.ToLower(unit)
		if strings.Contains(lower, "strata") ||
			strings.Contains(lower, "llama-server") ||
			strings.Contains(lower, "ninfer") ||
			strings.Contains(lower, "lostra-") {
			if _, ok := seen[unit]; !ok {
				seen[unit] = struct{}{}
				scopes = append(scopes, unit)
			}
		}
	}
	return scopes
}

func stopUserScope(ctx context.Context, unit string) bool {
	cmdCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	loadOut, err := exec.CommandContext(cmdCtx, "systemctl", "--user", "show", "-p", "LoadState", "--value", unit).Output()
	loadState := strings.TrimSpace(string(loadOut))
	activeErr := exec.CommandContext(cmdCtx, "systemctl", "--user", "is-active", "--quiet", unit).Run()
	if activeErr != nil && (err != nil || loadState != "loaded") {
		return false
	}
	_ = exec.CommandContext(cmdCtx, "systemctl", "--user", "stop", unit).Run()
	_ = exec.CommandContext(cmdCtx, "systemctl", "--user", "reset-failed", unit).Run()
	return true
}

func findRunningEnginePIDs() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	selfPID := os.Getpid()
	parentPID := os.Getppid()
	uidStr := strconv.Itoa(os.Getuid())

	var pids []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == selfPID || pid == parentPID {
			continue
		}
		statusBytes, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if err != nil {
			continue
		}
		if !procOwnedByUID(string(statusBytes), uidStr) {
			continue
		}
		cmdBytes, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(cmdBytes) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(cmdBytes), "\x00"), "\x00")
		if len(args) == 0 || args[0] == "" {
			continue
		}
		if isEngineCommand(args) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func procOwnedByUID(statusContent, uidStr string) bool {
	for _, line := range strings.Split(statusContent, "\n") {
		if strings.HasPrefix(line, "Uid:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[1] == uidStr {
				return true
			}
			return false
		}
	}
	return false
}

func isEngineCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	base := filepath.Base(args[0])
	switch base {
	case "unbiased-strata", "strata", "strata.bin",
		"strata-ik2", "strata-ik2.bin",
		"llama-server", "ninfer-serve":
		return true
	}
	if strings.Contains(args[0], "/engine/bin/strata") || strings.Contains(args[0], "llama-server") {
		return true
	}
	return false
}

func killPIDSafe(pid int, sig syscall.Signal) {
	if pid <= 1 || pid == os.Getpid() || pid == os.Getppid() {
		return
	}
	myPgid := syscall.Getpgrp()
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid > 1 && pgid == pid && pgid != myPgid {
		_ = syscall.Kill(-pgid, sig)
	}
	_ = syscall.Kill(pid, sig)
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func appendUniqueInt(slice []int, v int) []int {
	for _, x := range slice {
		if x == v {
			return slice
		}
	}
	return append(slice, v)
}
