package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"lostra/internal/config"
)

// LaunchSpec describes the OS command, environment, and runtime log/PID files
// produced by an EngineDriver.
type LaunchSpec struct {
	Binary      string
	Args        []string
	Env         []string
	LogName     string
	PIDName     string
	DisplayName string
}

// Driver abstracts local inference server backends so the TUI and runtime
// remain decoupled from any single engine binary or CLI convention.
type Driver interface {
	Kind() config.ProviderKind
	DisplayName(cfg config.StrataLaunchConfig) string
	Managed() bool
	BuildLaunch(cfg config.StrataLaunchConfig, bundle ModelBundle, limits config.ResourceLimitsConfig) (LaunchSpec, error)
	ProbeHealth(ctx context.Context, client *http.Client, baseURL string, cfg config.StrataLaunchConfig) (HealthStatus, error)
}

func driverForConfig(cfg config.StrataLaunchConfig) Driver {
	switch cfg.Kind {
	case config.ProviderLlamaCpp:
		return llamaCppDriver{}
	case config.ProviderNInfer:
		return ninferDriver{}
	case config.ProviderLocalOpenAI:
		return externalDriver{}
	case "", config.ProviderUnbiasedStrata:
		return strataDriver{}
	default:
		return externalDriver{}
	}
}

// DriverDisplayName returns a concise human-readable engine label for UI/CLI display.
func DriverDisplayName(kind config.ProviderKind, engineBin string) string {
	switch kind {
	case config.ProviderLlamaCpp:
		return "llama.cpp"
	case config.ProviderNInfer:
		return "ninfer"
	case config.ProviderLocalOpenAI:
		return "external"
	case "", config.ProviderUnbiasedStrata:
		if isInklingEngine(engineBin) {
			return "strata-ik2"
		}
		return "strata"
	default:
		return string(kind)
	}
}

func effectiveHostAndPort(cfg config.StrataLaunchConfig, defaultPort int) (string, int) {
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	port := cfg.Port
	if port <= 0 {
		if defaultPort > 0 {
			port = defaultPort
		} else {
			port = 18090
		}
	}
	return host, port
}

func effectiveAlias(cfg config.StrataLaunchConfig, bundle ModelBundle) string {
	if alias := strings.TrimSpace(cfg.Alias); alias != "" {
		return alias
	}
	if strings.TrimSpace(bundle.Name) != "" {
		return bundle.Name
	}
	return "local-model"
}

func resolveBinary(configured, defaultName string, fallbacks ...string) (string, error) {
	var candidates []string
	if strings.TrimSpace(configured) != "" {
		candidates = append(candidates, strings.TrimSpace(configured))
	}
	if p, err := exec.LookPath(defaultName); err == nil {
		candidates = append(candidates, p)
	}
	candidates = append(candidates, fallbacks...)

	seen := make(map[string]struct{}, len(candidates))
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if _, ok := seen[cand]; ok {
			continue
		}
		seen[cand] = struct{}{}
		if !strings.Contains(cand, string(filepath.Separator)) {
			if p, err := exec.LookPath(cand); err == nil {
				return p, nil
			}
			continue
		}
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand, nil
		}
	}
	return "", fmt.Errorf("engine binary %q not found (configured=%q)", defaultName, configured)
}

func prependLDLibraryPath(env []string, dirs ...string) []string {
	var clean []string
	seen := make(map[string]struct{})
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if info, err := os.Stat(d); err != nil || !info.IsDir() {
			continue
		}
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		clean = append(clean, d)
	}
	if len(clean) == 0 {
		return env
	}
	existing := ""
	for _, entry := range env {
		if strings.HasPrefix(entry, "LD_LIBRARY_PATH=") {
			existing = strings.TrimPrefix(entry, "LD_LIBRARY_PATH=")
			break
		}
	}
	joined := strings.Join(clean, ":")
	if existing != "" {
		joined = joined + ":" + existing
	}
	return setEnvVar(env, "LD_LIBRARY_PATH", joined)
}

func applyExtraEnv(env []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return env
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = setEnvVar(env, k, extra[k])
	}
	return env
}

func hasAnyArg(args []string, names ...string) bool {
	for _, a := range args {
		for _, n := range names {
			if a == n || strings.HasPrefix(a, n+"=") {
				return true
			}
		}
	}
	return false
}

func probeHealthEndpoint(ctx context.Context, client *http.Client, baseURL string) (HealthStatus, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health", nil)
	if err != nil {
		return HealthStatus{}, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return HealthStatus{}, 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var st HealthStatus
	_ = json.Unmarshal(body, &st)
	return st, resp.StatusCode, nil
}

func probePropsEndpoint(ctx context.Context, client *http.Client, baseURL string) (PropsInfo, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/props", nil)
	if err != nil {
		return PropsInfo{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return PropsInfo{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return PropsInfo{}, false
	}
	var props PropsInfo
	if err := json.NewDecoder(resp.Body).Decode(&props); err != nil {
		return PropsInfo{}, false
	}
	return props, true
}

func probeModelsEndpoint(ctx context.Context, client *http.Client, baseURL string) (string, bool) {
	endpoint := strings.TrimRight(baseURL, "/") + "/v1/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", false
	}
	if len(payload.Data) > 0 {
		return payload.Data[0].ID, true
	}
	return "", true
}

// --- 1. UnbiasedStrata Driver ---

type strataDriver struct{}

func (strataDriver) Kind() config.ProviderKind { return config.ProviderUnbiasedStrata }
func (strataDriver) DisplayName(cfg config.StrataLaunchConfig) string {
	return DriverDisplayName(config.ProviderUnbiasedStrata, cfg.EngineBin)
}
func (strataDriver) Managed() bool { return true }

func (strataDriver) ProbeHealth(ctx context.Context, client *http.Client, baseURL string, _ config.StrataLaunchConfig) (HealthStatus, error) {
	st, code, err := probeHealthEndpoint(ctx, client, baseURL)
	if err != nil {
		return HealthStatus{}, err
	}
	if code != http.StatusOK {
		return HealthStatus{}, fmt.Errorf("engine /health HTTP %d", code)
	}
	return st, nil
}

func buildStrataLaunchParts(cfg config.StrataLaunchConfig, bundle ModelBundle, limits config.ResourceLimitsConfig) (frontendArgs, engineArgs []string) {
	host, port := effectiveHostAndPort(cfg, 18090)
	alias := effectiveAlias(cfg, bundle)

	frontendArgs = []string{
		"--engine", cfg.EngineBin,
		"-m", bundle.Shard1,
		"--host", host,
		"--port", strconv.Itoa(port),
		"--alias", alias,
		"--sse-ping-interval", "10",
	}
	if cfg.Vision && bundle.MMProj != "" {
		frontendArgs = append(frontendArgs, "--mmproj", bundle.MMProj, "--threads", "4")
		if limits.VisionOnGPU {
			frontendArgs = append(frontendArgs, "--mmproj-gpu")
		}
	}
	frontendArgs = append(frontendArgs, cfg.ExtraServerArgs...)

	if isInklingEngine(cfg.EngineBin) {
		engineArgs = []string{
			"--model", bundle.Shard1,
			"--max-context", strconv.Itoa(limits.MaxContext),
		}
		if limits.PoolWorkers > 0 {
			engineArgs = append(engineArgs, "--threads", strconv.Itoa(limits.PoolWorkers))
		}
		if limits.SpecWindow > 0 && bundle.DraftFile != "" {
			engineArgs = append(engineArgs, "--draft", bundle.DraftFile)
		}
		engineArgs = append(engineArgs, cfg.ExtraEngineArgs...)
		return frontendArgs, engineArgs
	}

	engineArgs = []string{
		"--native", bundle.Shard1,
	}
	if bundle.Shard2 != "" {
		engineArgs = append(engineArgs, "--ple-gguf", bundle.Shard2)
	}
	if bundle.PackDir != "" {
		engineArgs = append(engineArgs, "--pack", bundle.PackDir)
	}
	if cfg.ExpertProfile != "" {
		if _, err := os.Stat(cfg.ExpertProfile); err == nil {
			engineArgs = append(engineArgs, "--expert-profile", cfg.ExpertProfile)
		}
	}
	engineArgs = append(engineArgs,
		"--expert-cache", "auto",
		"--prefill", "auto",
		"--spec", strconv.Itoa(limits.SpecWindow),
		"--spec-min-p", "0.5",
	)
	if bundle.MTPDir != "" {
		engineArgs = append(engineArgs, "--mtp", bundle.MTPDir)
	}
	engineArgs = append(engineArgs,
		"--max-context", strconv.Itoa(limits.MaxContext),
		"--kv", limits.KVType,
		"--ple-io", "ram",
		"--pool-workers", strconv.Itoa(limits.PoolWorkers),
		"--kv-resident", strconv.Itoa(limits.KVResident),
		"--vram-reserve-mib", strconv.Itoa(limits.VRAMReserveMiB),
		"--prompt-cache", strconv.Itoa(limits.PromptCacheSlots),
	)
	if cfg.Vision && bundle.MMProj != "" {
		engineArgs = append(engineArgs, "--vision")
	}
	if bundle.ControlVector != "" && cfg.ControlVectorScale > 0 {
		engineArgs = append(engineArgs,
			"--control-vector-scaled", fmt.Sprintf("%s:%.1f", bundle.ControlVector, cfg.ControlVectorScale),
			"--control-vector-layer-range", strconv.Itoa(cfg.ControlLayerStart), strconv.Itoa(cfg.ControlLayerEnd),
			"--cvec-mode", "project",
			"--cvec-dir", "per-layer",
		)
	}
	engineArgs = append(engineArgs, cfg.ExtraEngineArgs...)
	return frontendArgs, engineArgs
}

func (d strataDriver) BuildLaunch(cfg config.StrataLaunchConfig, bundle ModelBundle, limits config.ResourceLimitsConfig) (LaunchSpec, error) {
	if _, err := os.Stat(cfg.FrontendBin); err != nil {
		return LaunchSpec{}, fmt.Errorf("engine frontend binary missing at %s (run install-unbiased-strata.sh or lostra --install-engine): %w", cfg.FrontendBin, err)
	}
	if _, err := os.Stat(cfg.EngineBin); err != nil {
		return LaunchSpec{}, fmt.Errorf("engine binary missing at %s: %w", cfg.EngineBin, err)
	}
	feArgs, engArgs := buildStrataLaunchParts(cfg, bundle, limits)
	allArgs := append(append([]string{}, feArgs...), "--")
	allArgs = append(allArgs, engArgs...)

	env := os.Environ()
	env = prependLDLibraryPath(env, cfg.LibDir)
	if isInklingEngine(cfg.EngineBin) {
		kvEnv := "fp8"
		if strings.EqualFold(limits.KVType, "f16") {
			kvEnv = "f16"
		}
		env = setEnvVar(env, "IK2_KV", kvEnv)
		env = setEnvVar(env, "IK2_GATE_BF16", "1")
		env = setEnvVar(env, "IK2_GATE_TILE", "64")
		env = setEnvVar(env, "IK2_Q8_UNROLL", "1")
		env = setEnvVar(env, "IK2_BATCH_PREFILL", "1")
		if limits.SpecWindow > 0 {
			dw := limits.SpecWindow
			if dw < 2 {
				dw = 2
			} else if dw > 5 {
				dw = 5
			}
			env = setEnvVar(env, "IK2_DRAFT_WIDTH", strconv.Itoa(dw))
		}
		if limits.VRAMReserveMiB > 0 {
			resStr := strconv.Itoa(limits.VRAMReserveMiB)
			env = setEnvVar(env, "IK2_ROOM_MIB", resStr)
			env = setEnvVar(env, "IK2_HEADROOM_MIB", resStr)
		}
	}
	env = applyExtraEnv(env, cfg.ExtraEnv)

	return LaunchSpec{
		Binary:      cfg.FrontendBin,
		Args:        allArgs,
		Env:         env,
		LogName:     "unbiased-strata.log",
		PIDName:     "unbiased-strata.pid",
		DisplayName: d.DisplayName(cfg),
	}, nil
}

// --- 2. llama.cpp Driver (`llama-server`) ---

type llamaCppDriver struct{}

func (llamaCppDriver) Kind() config.ProviderKind                { return config.ProviderLlamaCpp }
func (llamaCppDriver) DisplayName(config.StrataLaunchConfig) string { return "llama.cpp" }
func (llamaCppDriver) Managed() bool                            { return true }

func llamaKVType(kv string) string {
	switch strings.ToLower(strings.TrimSpace(kv)) {
	case "f16":
		return "f16"
	case "q4_0":
		return "q4_0"
	case "int8", "fp8", "q8_0", "rk8v4", "":
		return "q8_0"
	default:
		return strings.TrimSpace(kv)
	}
}

func (llamaCppDriver) ProbeHealth(ctx context.Context, client *http.Client, baseURL string, cfg config.StrataLaunchConfig) (HealthStatus, error) {
	st, code, err := probeHealthEndpoint(ctx, client, baseURL)
	if err != nil {
		return HealthStatus{}, err
	}
	if code == http.StatusServiceUnavailable {
		return HealthStatus{Status: "loading", Loaded: false, Service: "llama.cpp"}, nil
	}
	if code != http.StatusOK {
		return HealthStatus{}, fmt.Errorf("llama-server /health HTTP %d", code)
	}
	st.Service = "llama.cpp"
	if strings.EqualFold(st.Status, "ok") || st.Loaded {
		st.Loaded = true
	}
	if st.Loaded {
		if props, ok := probePropsEndpoint(ctx, client, baseURL); ok {
			if st.Model == "" {
				st.Model = props.ModelAlias
			}
			if st.MaxContext == 0 {
				st.MaxContext = props.DefaultGenerationSettings.NCtx
			}
		}
		if st.Model == "" {
			if id, ok := probeModelsEndpoint(ctx, client, baseURL); ok {
				st.Model = id
			}
		}
		if st.Model == "" {
			st.Model = cfg.Alias
		}
		if st.MaxContext == 0 {
			st.MaxContext = cfg.Limits.MaxContext
		}
	}
	return st, nil
}

func (d llamaCppDriver) BuildLaunch(cfg config.StrataLaunchConfig, bundle ModelBundle, limits config.ResourceLimitsConfig) (LaunchSpec, error) {
	if bundle.Shard1 == "" {
		return LaunchSpec{}, errors.New("llama.cpp launch requires a GGUF model file")
	}
	home, _ := os.UserHomeDir()
	bin, err := resolveBinary(
		cfg.EngineBin,
		"llama-server",
		filepath.Join(home, ".local", "bin", "llama-server"),
		"/usr/local/bin/llama-server",
	)
	if err != nil {
		return LaunchSpec{}, err
	}
	realBin := bin
	if resolved, rErr := filepath.EvalSymlinks(bin); rErr == nil {
		realBin = resolved
	}

	host, port := effectiveHostAndPort(cfg, 18090)
	alias := effectiveAlias(cfg, bundle)

	args := []string{
		"-m", bundle.Shard1,
		"--host", host,
		"--port", strconv.Itoa(port),
		"--alias", alias,
		"-ngl", "999",
		"-fa", "on",
		"--jinja",
	}
	if limits.MaxContext > 0 {
		args = append(args, "-c", strconv.Itoa(limits.MaxContext))
	}
	if kv := llamaKVType(limits.KVType); kv != "" {
		args = append(args, "-ctk", kv, "-ctv", kv)
	}
	if limits.PoolWorkers > 0 {
		args = append(args, "-t", strconv.Itoa(limits.PoolWorkers))
	}
	if limits.SpecWindow > 0 && !hasAnyArg(cfg.ExtraServerArgs, "--spec-type") && !hasAnyArg(cfg.ExtraEngineArgs, "--spec-type") {
		args = append(args, "--spec-type", "draft-mtp", "--spec-draft-n-max", strconv.Itoa(limits.SpecWindow))
	}
	if !hasAnyArg(cfg.ExtraServerArgs, "-np", "--parallel") && !hasAnyArg(cfg.ExtraEngineArgs, "-np", "--parallel") {
		args = append(args, "-np", "1")
	}
	if cfg.Vision && bundle.MMProj != "" {
		args = append(args, "--mmproj", bundle.MMProj)
		if !limits.VisionOnGPU {
			args = append(args, "--no-mmproj-offload")
		}
	}
	args = append(args, cfg.ExtraServerArgs...)
	args = append(args, cfg.ExtraEngineArgs...)

	env := os.Environ()
	env = prependLDLibraryPath(env, cfg.LibDir, filepath.Dir(realBin), "/opt/cuda/lib64")
	env = applyExtraEnv(env, cfg.ExtraEnv)

	return LaunchSpec{
		Binary:      bin,
		Args:        args,
		Env:         env,
		LogName:     "llama_cpp.log",
		PIDName:     "llama_cpp.pid",
		DisplayName: d.DisplayName(cfg),
	}, nil
}

// --- 3. NInfer Driver (`ninfer-serve`) ---

type ninferDriver struct{}

func (ninferDriver) Kind() config.ProviderKind                { return config.ProviderNInfer }
func (ninferDriver) DisplayName(config.StrataLaunchConfig) string { return "ninfer" }
func (ninferDriver) Managed() bool                            { return true }

func (ninferDriver) ProbeHealth(ctx context.Context, client *http.Client, baseURL string, cfg config.StrataLaunchConfig) (HealthStatus, error) {
	st, code, err := probeHealthEndpoint(ctx, client, baseURL)
	if err == nil {
		if code == http.StatusServiceUnavailable {
			return HealthStatus{Status: "loading", Loaded: false, Service: "ninfer"}, nil
		}
		if code == http.StatusOK {
			st.Service = "ninfer"
			if st.Status == "" {
				st.Status = "ok"
			}
			st.Loaded = true
			if id, ok := probeModelsEndpoint(ctx, client, baseURL); ok && id != "" {
				st.Model = id
			}
			if props, ok := probePropsEndpoint(ctx, client, baseURL); ok {
				if st.Model == "" && props.ModelAlias != "" {
					st.Model = props.ModelAlias
				}
				if st.MaxContext == 0 && props.DefaultGenerationSettings.NCtx > 0 {
					st.MaxContext = props.DefaultGenerationSettings.NCtx
				}
			}
			if st.Model == "" {
				st.Model = cfg.Alias
			}
			if st.MaxContext == 0 {
				st.MaxContext = cfg.Limits.MaxContext
			}
			return st, nil
		}
	}

	if modelID, ok := probeModelsEndpoint(ctx, client, baseURL); ok {
		if modelID == "" {
			modelID = cfg.Alias
		}
		return HealthStatus{
			Status:     "ok",
			Loaded:     true,
			Service:    "ninfer",
			Model:      modelID,
			MaxContext: cfg.Limits.MaxContext,
		}, nil
	}
	if err != nil {
		return HealthStatus{}, err
	}
	return HealthStatus{}, fmt.Errorf("ninfer /health HTTP %d", code)
}

func (d ninferDriver) BuildLaunch(cfg config.StrataLaunchConfig, bundle ModelBundle, limits config.ResourceLimitsConfig) (LaunchSpec, error) {
	home, _ := os.UserHomeDir()
	bin, err := resolveBinary(
		cfg.EngineBin,
		"ninfer-serve",
		filepath.Join(home, ".local", "bin", "ninfer-serve"),
		filepath.Join(home, ".local", "ninfer", "ninfer-serve"),
	)
	if err != nil {
		return LaunchSpec{}, err
	}
	realBin := bin
	if resolved, rErr := filepath.EvalSymlinks(bin); rErr == nil {
		realBin = resolved
	}

	host, port := effectiveHostAndPort(cfg, 18090)
	alias := effectiveAlias(cfg, bundle)

	var args []string
	if strings.TrimSpace(cfg.ConfigFile) != "" {
		args = append(args, "--config", strings.TrimSpace(cfg.ConfigFile))
	} else {
		artifact := bundle.NInferFile
		if artifact == "" {
			artifact = bundle.Shard1
		}
		if artifact == "" {
			return LaunchSpec{}, errors.New("ninfer launch requires a .ninfer artifact, GGUF path, or config_file")
		}
		args = append(args, artifact)
	}
	args = append(args,
		"--host", host,
		"--port", strconv.Itoa(port),
		"--model-id", alias,
	)
	if limits.MaxContext > 0 {
		args = append(args, "--max-context", strconv.Itoa(limits.MaxContext))
	}
	kv := strings.TrimSpace(limits.KVType)
	if kv != "" && !strings.EqualFold(kv, "auto") {
		args = append(args, "--kv-dtype", kv)
	}
	if limits.VRAMReserveMiB > 0 &&
		!hasAnyArg(cfg.ExtraServerArgs, "--kv-headroom-mib", "--vram-headroom-mib") &&
		!hasAnyArg(cfg.ExtraEngineArgs, "--kv-headroom-mib", "--vram-headroom-mib") {
		args = append(args, "--kv-headroom-mib", strconv.Itoa(limits.VRAMReserveMiB))
	}
	if cfg.Vision &&
		!hasAnyArg(cfg.ExtraServerArgs, "--vision", "--no-vision", "--vision-cpu") &&
		!hasAnyArg(cfg.ExtraEngineArgs, "--vision", "--no-vision", "--vision-cpu") {
		args = append(args, "--vision")
		if !hasAnyArg(cfg.ExtraServerArgs, "--vision-residency", "--vision-offload") &&
			!hasAnyArg(cfg.ExtraEngineArgs, "--vision-residency", "--vision-offload") {
			if limits.VisionOnGPU {
				args = append(args, "--vision-residency", "resident")
			} else {
				args = append(args, "--vision-residency", "overlay")
			}
		}
	}
	hasSpecArg := hasAnyArg(cfg.ExtraServerArgs, "--spec") || hasAnyArg(cfg.ExtraEngineArgs, "--spec")
	hasDraftTokArg := hasAnyArg(cfg.ExtraServerArgs, "--draft-tokens") || hasAnyArg(cfg.ExtraEngineArgs, "--draft-tokens")
	if !hasSpecArg && limits.SpecWindow == 0 {
		args = append(args, "--spec", "none")
	} else if hasSpecArg && limits.SpecWindow > 0 && !hasDraftTokArg {
		args = append(args, "--draft-tokens", strconv.Itoa(limits.SpecWindow))
	}
	hasHostExperts := false
	for _, list := range [][]string{cfg.ExtraServerArgs, cfg.ExtraEngineArgs} {
		for i, a := range list {
			if strings.HasPrefix(a, "--expert-residency=") {
				v := strings.TrimPrefix(a, "--expert-residency=")
				if v == "host" || v == "disk" {
					hasHostExperts = true
				}
			} else if a == "--expert-residency" && i+1 < len(list) && (list[i+1] == "host" || list[i+1] == "disk") {
				hasHostExperts = true
			}
		}
	}
	if hasHostExperts && limits.PoolWorkers > 0 &&
		!hasAnyArg(cfg.ExtraServerArgs, "--expert-cpu-threads") &&
		!hasAnyArg(cfg.ExtraEngineArgs, "--expert-cpu-threads") {
		args = append(args, "--expert-cpu-threads", strconv.Itoa(limits.PoolWorkers))
	}
	if !hasAnyArg(cfg.ExtraServerArgs, "--max-concurrency") && !hasAnyArg(cfg.ExtraEngineArgs, "--max-concurrency") {
		args = append(args, "--max-concurrency", "1")
	}
	args = append(args, cfg.ExtraServerArgs...)
	args = append(args, cfg.ExtraEngineArgs...)

	env := os.Environ()
	env = prependLDLibraryPath(env, cfg.LibDir, filepath.Dir(realBin), "/opt/cuda/lib64")
	env = applyExtraEnv(env, cfg.ExtraEnv)

	return LaunchSpec{
		Binary:      bin,
		Args:        args,
		Env:         env,
		LogName:     "ninfer.log",
		PIDName:     "ninfer.pid",
		DisplayName: d.DisplayName(cfg),
	}, nil
}

// --- 4. External OpenAI-Compatible Driver (`local_openai`: TabbyAPI, vLLM, SGLang, Ollama) ---

type externalDriver struct{}

func (externalDriver) Kind() config.ProviderKind                { return config.ProviderLocalOpenAI }
func (externalDriver) DisplayName(config.StrataLaunchConfig) string { return "external" }
func (externalDriver) Managed() bool                            { return false }

func (externalDriver) BuildLaunch(cfg config.StrataLaunchConfig, _ ModelBundle, _ config.ResourceLimitsConfig) (LaunchSpec, error) {
	host, port := effectiveHostAndPort(cfg, 8080)
	return LaunchSpec{}, fmt.Errorf("external provider at http://%s:%d is attach-only (start your external server manually or choose a managed profile)", host, port)
}

func (externalDriver) ProbeHealth(ctx context.Context, client *http.Client, baseURL string, cfg config.StrataLaunchConfig) (HealthStatus, error) {
	if modelID, ok := probeModelsEndpoint(ctx, client, baseURL); ok {
		if modelID == "" {
			modelID = cfg.Alias
		}
		return HealthStatus{
			Status:     "ok",
			Loaded:     true,
			Service:    "external",
			Model:      modelID,
			MaxContext: cfg.Limits.MaxContext,
		}, nil
	}
	st, code, err := probeHealthEndpoint(ctx, client, baseURL)
	if err != nil {
		return HealthStatus{}, err
	}
	if code == http.StatusOK {
		st.Loaded = true
		st.Service = "external"
		if st.Model == "" {
			st.Model = cfg.Alias
		}
		if st.MaxContext == 0 {
			st.MaxContext = cfg.Limits.MaxContext
		}
		return st, nil
	}
	return HealthStatus{}, fmt.Errorf("external endpoint /health HTTP %d", code)
}
