package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lostra/internal/config"
)

func TestSupervisorBuildLaunchArgs(t *testing.T) {
	sc := config.StrataLaunchConfig{
		FrontendBin: "/opt/lostra/engine/bin/unbiased-strata",
		EngineBin:   "/opt/lostra/engine/bin/strata",
		Host:        "127.0.0.1",
		Port:        18090,
		Alias:       "flash-next",
		Vision:      true,
		Limits: config.ResourceLimitsConfig{
			VRAMReserveMiB:   1536,
			RAMReserveMiB:    8192,
			MaxContext:       131072,
			KVResident:       32768,
			KVType:           "int8",
			SpecWindow:       4,
			PoolWorkers:      15,
			PromptCacheSlots: 1,
		},
	}
	sup := NewSupervisor(sc, nil, "ses_test", fakeProber{})
	bundle := ModelBundle{
		Name:    "flash-next",
		Shard1:  "/models/s1.gguf",
		Shard2:  "/models/s2.gguf",
		PackDir: "/models/pack-iq3-xxs",
		MTPDir:  "/models/mtp-rt",
		MMProj:  "/models/mmproj.gguf",
	}

	fe, eng := sup.BuildLaunchArgs(bundle, sc.Limits)
	feJoined := strings.Join(fe, " ")
	engJoined := strings.Join(eng, " ")

	for _, want := range []string{"--engine /opt/lostra/engine/bin/strata", "--mmproj /models/mmproj.gguf", "--alias flash-next"} {
		if !strings.Contains(feJoined, want) {
			t.Fatalf("expected %q in frontend args %q", want, feJoined)
		}
	}
	for _, want := range []string{"--native /models/s1.gguf", "--ple-gguf /models/s2.gguf", "--pack /models/pack-iq3-xxs", "--mtp /models/mtp-rt", "--vram-reserve-mib 1536", "--kv-resident 32768", "--max-context 131072", "--vision"} {
		if !strings.Contains(engJoined, want) {
			t.Fatalf("expected %q in engine args %q", want, engJoined)
		}
	}
}

func TestSupervisorHealthPropsTokenizeAndWaitSlotIdle(t *testing.T) {
	var busy atomic.Int32
	busy.Store(2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			rem := busy.Add(-1)
			_ = json.NewEncoder(w).Encode(HealthStatus{
				Status:     "ok",
				Busy:       rem >= 1,
				Service:    "unbiased-strata",
				Loaded:     true,
				Model:      "flash-next",
				MaxContext: 131072,
			})
		case "/props":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_alias": "flash-next",
				"total_slots": 1,
				"engine":      "strata",
			})
		case "/tokenize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tokens": []int{10, 20, 30, 40},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	sup := NewSupervisor(config.StrataLaunchConfig{
		Host:   u.Hostname(),
		Port:   port,
		Limits: config.DefaultResourceLimits(),
	}, nil, "ses_test", fakeProber{})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := sup.WaitSlotIdle(ctx); err != nil {
		t.Fatalf("WaitSlotIdle: %v", err)
	}
	props, err := sup.ProbeProps(ctx)
	if err != nil {
		t.Fatalf("ProbeProps: %v", err)
	}
	if props.TotalSlots != 1 || props.ModelAlias != "flash-next" {
		t.Fatalf("unexpected props: %+v", props)
	}
	toks, err := sup.Tokenize(ctx, "hello local world")
	if err != nil {
		t.Fatalf("Tokenize: %v", err)
	}
	if toks != 4 {
		t.Fatalf("expected 4 tokens, got %d", toks)
	}
}

func TestSupervisorBuildLaunchArgsInkling2Mini(t *testing.T) {
	sc := config.StrataLaunchConfig{
		FrontendBin: "/opt/lostra/engine/bin/unbiased-strata",
		EngineBin:   "/opt/lostra/engine/bin/strata-ik2",
		Host:        "127.0.0.1",
		Port:        18090,
		Alias:       "inkling-2-mini-abliterated",
		Vision:      true,
		Limits: config.ResourceLimitsConfig{
			VRAMReserveMiB:   512,
			RAMReserveMiB:    4096,
			MaxContext:       196608,
			KVResident:       32768,
			KVType:           "fp8",
			SpecWindow:       5,
			PoolWorkers:      16,
			PromptCacheSlots: 12,
		},
	}
	bundle := ModelBundle{
		Name:      "inkling-2-mini-abliterated",
		Shard1:    "/models/Inkling-2-Mini-abliterated-UD-Q4_K_XL.gguf",
		MMProj:    "/models/mmproj-Inkling-2-Mini-BF16.gguf",
		DraftFile: "/models/mtp.safetensors",
	}

	sup := NewSupervisor(sc, nil, "ses_ik2", fakeProber{})
	fe, eng := sup.BuildLaunchArgs(bundle, sc.Limits)
	feJoined := strings.Join(fe, " ")
	engJoined := strings.Join(eng, " ")

	for _, want := range []string{"--engine /opt/lostra/engine/bin/strata-ik2", "--mmproj /models/mmproj-Inkling-2-Mini-BF16.gguf", "--alias inkling-2-mini-abliterated"} {
		if !strings.Contains(feJoined, want) {
			t.Fatalf("expected %q in frontend args %q", want, feJoined)
		}
	}
	for _, want := range []string{"--model /models/Inkling-2-Mini-abliterated-UD-Q4_K_XL.gguf", "--max-context 196608", "--threads 16", "--draft /models/mtp.safetensors"} {
		if !strings.Contains(engJoined, want) {
			t.Fatalf("expected %q in Inkling engine args %q", want, engJoined)
		}
	}
	for _, forbidden := range []string{"--native", "--pack", "--kv-resident", "--vram-reserve-mib", "--vision"} {
		if strings.Contains(engJoined, forbidden) {
			t.Fatalf("unexpected Flash-Next-only flag %q in Inkling engine args %q", forbidden, engJoined)
		}
	}

	// When spec_window == 0, --draft must be omitted.
	noDraftLimits := sc.Limits
	noDraftLimits.SpecWindow = 0
	_, noDraftEng := sup.BuildLaunchArgs(bundle, noDraftLimits)
	if strings.Contains(strings.Join(noDraftEng, " "), "--draft") {
		t.Fatalf("expected --draft omitted when spec_window=0, got %v", noDraftEng)
	}

	if !isEngineCommand([]string{"/usr/local/bin/strata-ik2"}) {
		t.Fatal("expected strata-ik2 recognized as an engine command")
	}
}

func TestSupervisorLogAndPIDPathsSystemFrontend(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
	wantDir := engineCacheDir()
	wantLog := filepath.Join(wantDir, "unbiased-strata.log")
	wantPID := filepath.Join(wantDir, "unbiased-strata.pid")

	sup := NewSupervisor(config.StrataLaunchConfig{}, nil, "ses_log", fakeProber{})
	for _, kind := range []config.ProviderKind{"", config.ProviderUnbiasedStrata} {
		logPath, pidPath := sup.logAndPIDPaths(config.StrataLaunchConfig{
			Kind:        kind,
			FrontendBin: "/usr/local/bin/unbiased-strata",
		})
		if logPath != wantLog || pidPath != wantPID {
			t.Fatalf("kind=%q: got (%q, %q), want (%q, %q)", kind, logPath, pidPath, wantLog, wantPID)
		}
		if strings.HasPrefix(logPath, "/usr/local") || strings.HasPrefix(pidPath, "/usr/local") {
			t.Fatalf("kind=%q: log/pid path must not point inside /usr/local: (%q, %q)", kind, logPath, pidPath)
		}
	}
}
