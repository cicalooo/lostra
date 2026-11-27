package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"lostra/internal/config"
)

func TestLlamaCppDriverBuildLaunchAndProbe(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "llama-server")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	modelPath := filepath.Join(dir, "DaisyRose-27B-Q4_K_XL.gguf")
	mmprojPath := filepath.Join(dir, "mmproj-DaisyRose-27B-BF16.gguf")
	_ = os.WriteFile(modelPath, []byte("GGUF"), 0o644)
	_ = os.WriteFile(mmprojPath, []byte("GGUF"), 0o644)

	bundle, err := DiscoverModelBundle(dir)
	if err != nil {
		t.Fatalf("DiscoverModelBundle: %v", err)
	}

	sc := config.DefaultLaunchConfigForKind(config.ProviderLlamaCpp)
	sc.EngineBin = fakeBin
	sc.Alias = "daisyrose-27b-q4_k_xl"
	sc.Port = 18095
	sc.Limits.MaxContext = 131072
	sc.Limits.KVType = "q4_0"
	sc.Limits.SpecWindow = 3

	sup := NewSupervisor(sc, nil, "ses_llama", fakeProber{})
	spec, err := sup.BuildLaunchSpec(bundle, sc.Limits)
	if err != nil {
		t.Fatalf("BuildLaunchSpec: %v", err)
	}
	joined := strings.Join(spec.Args, " ")
	for _, want := range []string{
		"-m " + modelPath,
		"--port 18095",
		"--alias daisyrose-27b-q4_k_xl",
		"-ngl 999",
		"-fa on",
		"--jinja",
		"-c 131072",
		"-ctk q4_0 -ctv q4_0",
		"--spec-type draft-mtp --spec-draft-n-max 3",
		"--mmproj " + mmprojPath,
		"--no-mmproj-offload",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in llama.cpp args %q", want, joined)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/props":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_alias": "daisyrose-27b-q4_k_xl",
				"default_generation_settings": map[string]any{
					"n_ctx": 131072,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	sc.Host = u.Hostname()
	sc.Port = port
	_ = sup.UpdateConfig(sc)

	st, err := sup.ProbeHealth(context.Background())
	if err != nil {
		t.Fatalf("ProbeHealth(llama_cpp): %v", err)
	}
	if !st.Loaded || st.Model != "daisyrose-27b-q4_k_xl" || st.MaxContext != 131072 || st.Service != "llama.cpp" {
		t.Fatalf("unexpected llama.cpp health: %+v", st)
	}
}

func TestNInferAndExternalDrivers(t *testing.T) {
	dir := t.TempDir()
	ninferBin := filepath.Join(dir, "ninfer-serve")
	_ = os.WriteFile(ninferBin, []byte("#!/bin/sh\n"), 0o755)
	artPath := filepath.Join(dir, "DaisyRose-27B.ninfer")
	_ = os.WriteFile(artPath, []byte("NINF"), 0o644)

	bundle, err := DiscoverModelBundle(artPath)
	if err != nil {
		t.Fatalf("DiscoverModelBundle(.ninfer): %v", err)
	}
	if bundle.NInferFile != artPath {
		t.Fatalf("expected NInferFile=%s, got %+v", artPath, bundle)
	}

	scN := config.DefaultLaunchConfigForKind(config.ProviderNInfer)
	scN.EngineBin = ninferBin
	scN.Alias = "daisyrose-ninfer"
	scN.Limits.MaxContext = 65536
	scN.Limits.VRAMReserveMiB = 1024
	scN.Limits.KVType = "auto"
	scN.Limits.SpecWindow = 3
	scN.Limits.PoolWorkers = 12
	specN, err := NewSupervisor(scN, nil, "ses_ninfer", fakeProber{}).BuildLaunchSpec(bundle, scN.Limits)
	if err != nil {
		t.Fatalf("ninfer BuildLaunchSpec: %v", err)
	}
	joinedN := strings.Join(specN.Args, " ")
	for _, want := range []string{
		artPath,
		"--model-id daisyrose-ninfer",
		"--max-context 65536",
		"--kv-headroom-mib 1024",
		"--vision --vision-residency overlay",
		"--max-concurrency 1",
	} {
		if !strings.Contains(joinedN, want) {
			t.Fatalf("expected %q in ninfer args %q", want, joinedN)
		}
	}
	if strings.Contains(joinedN, "--kv-dtype") || strings.Contains(joinedN, "--draft-tokens") || strings.Contains(joinedN, "--expert-cpu-threads") {
		t.Fatalf("expected kv_type=auto, unset --spec, and device residency to omit --kv-dtype/--draft-tokens/--expert-cpu-threads, got %q", joinedN)
	}

	// Explicit kv_type, --spec dflash2 + spec_window=4, and spec_window=0 (--spec none) + config_file mode.
	scN2 := scN
	scN2.Limits.KVType = "rk8v4"
	scN2.Limits.SpecWindow = 0
	scN2.ConfigFile = filepath.Join(dir, "swift15.ini")
	specN2, err := NewSupervisor(scN2, nil, "ses_ninfer2", fakeProber{}).BuildLaunchSpec(ModelBundle{}, scN2.Limits)
	if err != nil {
		t.Fatalf("ninfer config_file BuildLaunchSpec: %v", err)
	}
	joinedN2 := strings.Join(specN2.Args, " ")
	for _, want := range []string{"--config " + scN2.ConfigFile, "--kv-dtype rk8v4", "--spec none"} {
		if !strings.Contains(joinedN2, want) {
			t.Fatalf("expected %q in ninfer args %q", want, joinedN2)
		}
	}

	scN3 := scN
	scN3.Limits.SpecWindow = 4
	scN3.ExtraEngineArgs = []string{"--spec", "dflash2"}
	specN3, err := NewSupervisor(scN3, nil, "ses_ninfer3", fakeProber{}).BuildLaunchSpec(bundle, scN3.Limits)
	if err != nil {
		t.Fatalf("ninfer explicit spec BuildLaunchSpec: %v", err)
	}
	joinedN3 := strings.Join(specN3.Args, " ")
	if !strings.Contains(joinedN3, "--draft-tokens 4") || !strings.Contains(joinedN3, "--spec dflash2") {
		t.Fatalf("expected explicit --spec dflash2 with --draft-tokens 4, got %q", joinedN3)
	}

	// NInfer ProbeHealth handles 503 (loading) and 200 (/health + /v1/models).
	var ninferLoaded bool
	nSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			if !ninferLoaded {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "loading model"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "daisyrose-ninfer"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nSrv.Close()

	nu, _ := url.Parse(nSrv.URL)
	nPort, _ := strconv.Atoi(nu.Port())
	scProbe := scN
	scProbe.Host = nu.Hostname()
	scProbe.Port = nPort
	nSup := NewSupervisor(scProbe, nil, "ses_nprobe", fakeProber{})

	stLoading, err := nSup.ProbeHealth(context.Background())
	if err != nil || stLoading.Loaded || stLoading.Service != "ninfer" {
		t.Fatalf("expected loading ninfer status on 503, got st=%+v err=%v", stLoading, err)
	}
	ninferLoaded = true
	stReady, err := nSup.ProbeHealth(context.Background())
	if err != nil || !stReady.Loaded || stReady.Model != "daisyrose-ninfer" || stReady.MaxContext != 65536 {
		t.Fatalf("expected ready ninfer status on 200, got st=%+v err=%v", stReady, err)
	}

	// External local_openai server is attach-only and probes /v1/models.
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "daisyrose-27b-external"}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer extSrv.Close()

	u, _ := url.Parse(extSrv.URL)
	port, _ := strconv.Atoi(u.Port())
	scExt := config.DefaultLaunchConfigForKind(config.ProviderLocalOpenAI)
	scExt.Host = u.Hostname()
	scExt.Port = port
	scExt.Limits.MaxContext = 65536

	supExt := NewSupervisor(scExt, nil, "ses_ext", fakeProber{})
	if _, err := supExt.BuildLaunchSpec(ModelBundle{}, scExt.Limits); err == nil {
		t.Fatal("expected external driver BuildLaunchSpec to refuse spawning")
	}
	_, stExt, err := supExt.EnsureRunning(context.Background())
	if err != nil {
		t.Fatalf("EnsureRunning(external): %v", err)
	}
	if !stExt.Loaded || stExt.Model != "daisyrose-27b-external" || stExt.Service != "external" {
		t.Fatalf("unexpected external health: %+v", stExt)
	}
}
