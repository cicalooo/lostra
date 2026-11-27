# Configuration, Engine Wiring & Profiles

`lostra` is **strictly local-inference only**: `config.Validate()` rejects any provider kind other than `unbiased_strata`, `llama_cpp`, `ninfer`, or `local_openai`.

No hardware-specific profiles are bundled in the repository. Instead, wire your installed local engine binary and model files/directories, then create a YAML profile sized to your GPU VRAM, system RAM, CPU cores, and workload requirements.

---

## 1. Configuration Precedence

Settings are loaded and merged in increasing precedence order (`internal/config/config.go`):
1. Built-in defaults (`config.DefaultConfig()`)
2. User global config: `~/.config/lostra/config.yaml` (`$XDG_CONFIG_HOME/lostra/config.yaml`)
3. Project config: `<cwd>/.lostra/config.yaml`
4. Active YAML profile (`active_profile` or `LOSTRA_PROFILE` or `--profile`)
5. Environment variable overrides
6. CLI flags (`--config`, `--fps`, `--max-tool-steps`, `--vram-reserve`, `--vram-max-budget`, `--ram-reserve`, `--max-context`, `--kv-resident`)

---

## 2. `config.yaml` Schema Reference

```yaml
active_profile: ""               # optional YAML profile name (e.g. my-local-profile)
default_role: build              # plan | build | yeet | explore
max_tool_steps: 0                # 0 = unlimited productive steps with automatic loop guard

providers:
  local-strata:
    kind: unbiased_strata        # unbiased_strata | llama_cpp | ninfer | local_openai
    base_url: http://127.0.0.1:18090/v1
    timeout_ms: 180000
    context_window: 131072
    supports_reasoning: true
    reasoning_effort_param: reasoning_effort
    single_slot: true
    strata:
      auto_start: false
      keep_alive_on_exit: true
      frontend_bin: /usr/local/bin/unbiased-strata
      engine_bin: /usr/local/bin/strata
      lib_dir: /usr/local/lib/unbiased-strata
      model_store_dir: ~/.local/share/models/local-strata
      expert_profile: /usr/local/share/unbiased-strata/expert-profile.bin
      host: 127.0.0.1
      port: 18090
      alias: my-local-model
      vision: true
      control_vector_scale: 1.0
      control_layer_start: 4
      control_layer_end: 44
      extra_env: {}              # optional engine env overrides (e.g. IK2_* for strata-ik2)
      limits:
        vram_reserve_mib: 1536
        vram_min_free_floor_mib: 768
        vram_max_budget_mib: 0       # 0 = auto; or set vram_max_budget_gb (e.g. 22.0)
        auto_negotiate_headroom: true
        ram_reserve_mib: 12288
        systemd_memory_max_gib: 52
        max_context: 131072
        kv_resident: 32768
        kv_type: int8                # auto | int8 | f16 | fp8 | q8_0 | q4_0 | rk8v4 | rk4v4 | mxfp8 | bf16
        spec_window: 4               # 0..6
        pool_workers: 15
        prompt_cache_slots: 12
        vision_on_gpu: false

  local-llama:
    kind: llama_cpp              # unbiased_strata | llama_cpp | ninfer | local_openai
    base_url: http://127.0.0.1:8080/v1
    timeout_ms: 120000
    context_window: 32768
    supports_reasoning: true
    reasoning_effort_param: reasoning_effort

roles:
  plan:
    provider: local-strata
    model: my-local-model
    effort: high                 # off | low | medium | high | xhigh
    max_tokens: 16384
    temperature: 0.2
    read_only: true              # enforced true for plan and explore
    allowed_tools: [read, glob, rg, ast_search, explore, view_image, web_fetch, web_search]
  build:
    provider: local-strata
    model: my-local-model
    effort: medium
    max_tokens: 32768
    max_tool_steps: 0            # optional per-role override (0 = inherit root max_tool_steps)
    temperature: 0.1
    read_only: false
    allowed_tools: [read, glob, rg, ast_search, edit, write, bash, explore, view_image, web_fetch, web_search]
  yeet:
    provider: local-strata
    model: my-local-model
    effort: high
    max_tokens: 32768
    temperature: 0.1
    read_only: false             # auto-approves permissions & diffs in runtime
    allowed_tools: [read, glob, rg, ast_search, edit, write, bash, explore, view_image, web_fetch, web_search]
  explore:
    provider: local-strata
    model: my-local-model
    effort: low
    max_tokens: 4096
    temperature: 0.0
    read_only: true
    allowed_tools: [read, glob, rg, ast_search, view_image, web_fetch, web_search]

ui:
  fps: 60                        # 30..60
  theme: high-contrast           # high-contrast | cyber-neon | amber-crt | crimson-forge | cobalt-matrix
  diff_mode: unified             # unified | split
  auto_expand_drawer: true
  mouse: true                    # true = in-TUI drag highlight & scroll; toggle via F2 or /mouse

vision:
  enabled: true
  clipboard_enabled: true

web:
  enabled: true
  free_only: true
  firecrawl_url: ""                # optional, e.g. http://127.0.0.1:3002
  timeout_ms: 20000

lsp:
  enabled: true
  diagnostic_wait_ms: 400
  servers: {}

mcp:
  servers: {}

sessions:
  encryption:
    enabled: true                # AES-256-GCM at-rest encryption (default true)
    key_file: ""                 # defaults to ~/.config/lostra/session.key

model_stores:
  ninfer:                        # external directories scanned for drop-in .ninfer artifacts
    - ~/.local/share/models/ninfer
```

---

## 3. Environment Variables

| Variable | Effect |
| :--- | :--- |
| `LOSTRA_FPS` | Override `ui.fps` (`30..60`) |
| `LOSTRA_MAX_TOOL_STEPS` | Override `max_tool_steps` (`0` = unlimited with automatic loop guard) |
| `LOSTRA_PROFILE` | Select active YAML profile (or auto-discovered NInfer artifact name) |
| `LOSTRA_NINFER_MODELS_DIR` | Override `model_stores.ninfer` scan directories (`:`-separated list) |
| `LOSTRA_SESSION_ENCRYPTION` | Enable/disable session encryption (`true`/`1`/`on` or `false`/`0`/`off`) |
| `LOSTRA_SESSION_KEY` | Explicit key material (64-char hex, base64, raw 32 bytes, or passphrase hashed with SHA-256) |
| `LOSTRA_SESSION_KEY_FILE` | Override keyfile path (defaults to `~/.config/lostra/session.key`) |
| `LOSTRA_FIRECRAWL_URL`, `FIRECRAWL_LOCAL_URL` | Override Firecrawl Local base URL |
| `LOSTRA_FIRECRAWL_TOKEN`, `FIRECRAWL_LOCAL_TOKEN` | Override Firecrawl Local bearer token (also read from `~/.config/lostra/firecrawl.env`) |

---

## 4. Wiring Local Engines & Models

`lostra`'s TUI and `Runtime` stay decoupled from specific inference binaries by communicating over local HTTP (`/v1/chat/completions`, `/v1/models`, `/health`, plus optional `/props` and `/tokenize`) and a `Driver` layer (`internal/engine/drivers.go`).

### 4.1 Choose & Wire an Engine Backend (`engine.kind`)

| Backend (`kind`) | Mode & Binary Resolution | Relevant `engine.*` Fields | KV Types (`kv_type`) | Log / PID Location |
| :--- | :--- | :--- | :--- | :--- |
| `llama_cpp` | **Managed** `llama-server`. Checks explicit `engine_bin`, `$PATH` (`llama-server`), `~/.local/bin/llama-server`, and `/usr/local/bin/llama-server`. | `engine_bin`, `model_store_dir`, `lib_dir`, `host`, `port`, `vision`, `extra_server_args`, `extra_engine_args`, `extra_env` | `q8_0`, `q4_0`, `f16` (maps `int8`/`fp8`/`rk8v4`/empty to `q8_0`) | `~/.cache/lostra/engines/llama_cpp.{log,pid}` |
| `ninfer` | **Managed** `ninfer-serve` (standalone or `ninfer-multicall` symlink). Checks explicit `engine_bin`, `$PATH` (`ninfer-serve`), `~/.local/bin/ninfer-serve`, and `~/.local/ninfer/ninfer-serve`. | `engine_bin`, `model_store_dir` or `config_file` (`*.ini`), `lib_dir`, `host`, `port`, `vision`, `extra_server_args`, `extra_engine_args`, `extra_env` | `auto`, `rk8v4`, `rk4v4`, `mxfp8`, `int8`, `fp8`, `bf16`, `f16` (`auto` omits `--kv-dtype`) | `~/.cache/lostra/engines/ninfer.{log,pid}` |
| `unbiased_strata` | **Managed** `unbiased-strata` HTTP frontend + `strata` or `strata-ik2` engine (`frontend_bin` and `engine_bin` must exist at configured paths; see `scripts/install-unbiased-strata.sh`). | `frontend_bin`, `engine_bin`, `lib_dir`, `model_store_dir`, `expert_profile`, `host`, `port`, `vision`, `control_vector_scale`, `control_layer_start`, `control_layer_end`, `extra_server_args`, `extra_engine_args`, `extra_env` | `int8`, `f16`, `fp8` (`strata-ik2` sets `IK2_KV=fp8` or `f16`) | `~/.cache/lostra/engines/unbiased-strata.{log,pid}` (or `engine/unbiased-strata.{log,pid}` if local `engine/` layout is used) |
| `local_openai` | **Attach-only** (`Managed() == false`) for external servers such as Ollama, vLLM, SGLang, or TabbyAPI. Probes `/v1/models` and `/health` without spawning or killing external processes. | `base_url` (default port `8080`), `model` (served model ID), `timeout_ms`, `context_window` | Managed by external server | External (not managed by `lostra`) |

Notes on backend wiring:
- **Dynamic library paths (`lib_dir`):** For `llama_cpp` and `ninfer`, `lostra` prepends `lib_dir`, the resolved binary directory, and `/opt/cuda/lib64` to `LD_LIBRARY_PATH`. For `unbiased_strata`, it prepends `lib_dir`.
- **Extra engine flags & env:** Use `extra_engine_args` / `extra_server_args` for backend-specific flags (for example `--spec dflash2` or `--vision-max-merged` on `ninfer`) and `extra_env` for environment overrides (for example `IK2_DRAFT_CTX` on `strata-ik2`).
- **Vision flags:** When `engine.vision: true`:
  - `llama_cpp` passes `--mmproj <file>` (and `--no-mmproj-offload` when `limits.vision_on_gpu: false`).
  - `ninfer` passes `--vision --vision-residency overlay` when `limits.vision_on_gpu: false`, or `--vision-residency resident` when `limits.vision_on_gpu: true`.
  - `unbiased_strata` passes `--mmproj <file> --threads 4` (plus `--mmproj-gpu` when `limits.vision_on_gpu: true`).

### 4.2 Wire Model Files & Directories (`model_store_dir`, `config_file`, `model_stores`)

For managed backends, `internal/engine/modelstore.go` (`DiscoverModelBundle`) scans `model_store_dir` (which can be either a directory or a direct file path) and discovers:

- **`llama_cpp`:**
  - Set `model_store_dir` to a single `.gguf` file or a directory containing `.gguf` shard(s) (`*00001-of-*.gguf`, etc.).
  - Optional multimodal projector: any `*mmproj*.gguf` file in the directory is wired automatically.
- **`ninfer`:**
  - Set `model_store_dir` to a `.ninfer` file (or a directory containing one), **or** set `config_file` to a `*.ini` config file.
  - **Optional auto-discovery (`model_stores.ninfer`):** Any `*.ninfer` file placed under `~/.local/share/models/ninfer` (or any `:`-separated path in `LOSTRA_NINFER_MODELS_DIR` / `model_stores.ninfer` in `config.yaml`) that is not already referenced by an explicit YAML profile is automatically surfaced as `ninfer-<slug>` with `64K` context, `kv_type: auto`, `vision_on_gpu: false` (`overlay`), `spec_window: 0` (`--spec none`), and no `systemd_memory_max_gib` cap (`0`). If a small vision `.ninfer` model needs `resident` vision or custom speculative decoding flags, create an explicit YAML profile for it.
- **`unbiased_strata`:**
  - Set `model_store_dir` to a directory containing primary `.gguf` shard(s) (`00001-of-`, optional `00002-of-` PLE shard).
  - Optional native expert pack: `pack-*/dense.bin` (`--pack` on `strata`).
  - Optional speculative drafter: `mtp/mtp/*/mtp-manifest.json` (`--mtp` on `strata`, with relative `mtp-rt` symlink repaired automatically) or top-level `*mtp*.safetensors` / `*draft*.safetensors` (`--draft` on `strata-ik2`).
  - Optional vision projector (`*mmproj*.gguf`) and control vector (`*refusal-direction*.gguf` or `*cvec*.gguf`).
- **`local_openai`:**
  - No `model_store_dir` is needed; set `base_url` and `model` to match the running server.

---

## 5. Creating & Setting a Profile for Your Specification

A profile YAML file bundles engine wiring, hardware limits, generation defaults, optional custom prompts/rules, and UI overrides into a single switchable unit.

### 5.1 Where Profiles Live & Discovery Precedence

Profiles are discovered from lowest to highest precedence (`internal/config/profile.go`):
1. Executable-adjacent `profiles/*.yaml` (if present next to the installed binary)
2. **User-global profiles:** `~/.config/lostra/profiles/*.yaml` *(default destination of `/profile save`)*
3. **Workspace-local profiles:** `<cwd>/.lostra/profiles/*.yaml` *(highest precedence for project-specific tuning)*
4. **Auto-discovered external NInfer artifacts:** `*.ninfer` files under `model_stores.ninfer` not already covered by an explicit YAML profile

### 5.2 Sizing `limits.*` & `generation.*` to Your Specification

`ValidateResourceLimits` (`internal/config/config.go`) enforces the hard bounds below. Tune the values to match your GPU VRAM, system RAM, CPU thread count, and latency/headroom targets:

| Key | Valid Range / Values | How to Size for Your Specification |
| :--- | :--- | :--- |
| `vram_reserve_mib` | `>= 256` | VRAM kept unallocated for display server / desktop apps (`512–832` for dedicated headless runs; `1024–2048` when sharing GPU with a desktop or other tools). |
| `vram_min_free_floor_mib` | `>= 256` | Minimum free VRAM required by the pre-spawn handshake (`384–512` tight; `1024–1536` conservative). |
| `vram_max_budget_gb` / `vram_max_budget_mib` | `>= 0` (`0` = full GPU) | Optional hard VRAM cap (supports fractional GiB like `21.5` or `22.9`) to prevent spilling into shared system memory or starving concurrent GPU workloads. |
| `auto_negotiate_headroom` | `true` \| `false` | When `true`, `PreSpawnHandshake` scales down `kv_resident`, `max_context`, or `spec_window` instead of failing if current free VRAM/RAM is tighter than requested. |
| `ram_reserve_mib` | `>= 1024` | Host RAM left free for the OS and build/test subprocesses (`4096` minimum on dedicated hosts; `12288–16384` on 64 GiB workstations running IDEs/browsers). |
| `systemd_memory_max_gib` | `>= 0` (`0` = no cgroup cap) | Sets `systemd-run --user --scope -p MemoryMax=... -p MemorySwapMax=0` (supports decimals like `48.9`). Set to ~75% of physical RAM on workstations to prevent OOM lockups during model loads. |
| `max_context` | `>= 4096` | Target context window tokens (`32768`, `65536`, `131072`, `196608`). Larger contexts increase KV-cache VRAM/RAM usage. |
| `kv_resident` | `>= 1024` | GPU-resident KV tokens (`<= max_context`). Lowering `kv_resident` (e.g., `32768` at `131072` `max_context`) saves VRAM on long sessions. |
| `kv_type` | `auto`, `int8`, `f16`, `fp8`, `q8_0`, `q4_0`, `rk8v4`, `rk4v4`, `mxfp8`, `bf16` | Pick a KV quantization supported by your engine (`q8_0`/`q4_0`/`f16` for `llama_cpp`; `auto`/`rk8v4`/`mxfp8` for `ninfer`; `int8`/`fp8`/`f16` for `unbiased_strata`). Lower-precision KV (`q4_0`, `fp8`, `rk4v4`) fits more context in the same VRAM. |
| `spec_window` | `0..6` | Speculative draft token window (`0` disables speculation to save VRAM/avoid unsupported drafters; `3–5` enables draft/MTP/DFlash2/DSpark when supported). |
| `pool_workers` | `>= 1` | CPU threads for prompt/expert/CPU offload work. Set to ~75% of physical/logical cores for desktop responsiveness, or full core count for maximum throughput. |
| `prompt_cache_slots` | `>= 0` | Concurrent prompt cache slots (`1–4` for single-user `llama_cpp`/`ninfer`; `8–12` for `unbiased_strata`). |
| `vision_on_gpu` | `true` \| `false` | `false` keeps vision encoders on CPU (`llama_cpp`) or overlay (`ninfer`) to preserve VRAM for KV/weights; set `true` if VRAM is plentiful or a small vision `.ninfer` requires `resident`. |

Generation and prompt settings in the profile let you match the model's recommended sampling and your workflow:
- `generation.default_mode`: `build`, `plan`, or `yeet`
- `generation.effort`: `off`, `low`, `medium`, `high`, or `xhigh`
- `generation.max_tokens`, `generation.temperature`, `generation.max_tool_steps` (and optional `generation.roles.<role>.*` per-role overrides)
- `prompts.mode`: `append` (adds profile rules/prompts on top of workspace `AGENTS.md`) or `replace` (substitutes workspace rule pills with the profile's `system_prompt` / `rules`)

### 5.3 Starter Profile Templates

Create `~/.config/lostra/profiles/<name>.yaml` (user-wide) or `<repo>/.lostra/profiles/<name>.yaml` (project-only) using the template matching your backend:

#### A. `llama.cpp` (`llama-server` + GGUF)
```yaml
name: local-llamacpp
description: "llama-server with GGUF model, q8_0 KV, and workstation VRAM/RAM headroom"

engine:
  provider: local-llama
  kind: llama_cpp
  base_url: http://127.0.0.1:18090/v1
  model: my-gguf-model
  engine_bin: llama-server                   # or absolute path e.g. ~/.local/bin/llama-server
  model_store_dir: ~/.local/share/models/my-gguf-model
  host: 127.0.0.1
  port: 18090
  vision: true

limits:
  vram_reserve_mib: 1536
  vram_min_free_floor_mib: 768
  vram_max_budget_gb: 0                      # 0 = auto; set e.g. 21.5 to cap VRAM
  auto_negotiate_headroom: true
  ram_reserve_mib: 12288
  systemd_memory_max_gib: 48                 # 0 = no cgroup limit
  max_context: 65536
  kv_resident: 65536
  kv_type: q8_0                              # q8_0 | q4_0 | f16
  spec_window: 0                             # set 3..4 if model includes built-in MTP
  pool_workers: 12
  prompt_cache_slots: 4
  vision_on_gpu: false

generation:
  default_mode: build
  effort: medium
  max_tokens: 16384
  temperature: 0.6

prompts:
  mode: append
```

#### B. `NInfer` (`ninfer-serve` + `.ninfer` artifact)
```yaml
name: local-ninfer
description: "ninfer-serve with .ninfer artifact, auto KV, overlay vision, and 128K context"

engine:
  provider: local-ninfer
  kind: ninfer
  base_url: http://127.0.0.1:18090/v1
  model: my-ninfer-model
  engine_bin: ninfer-serve
  model_store_dir: ~/.local/share/models/ninfer/my-model.ninfer
  host: 127.0.0.1
  port: 18090
  vision: true
  # extra_engine_args: [--spec, dflash2, --gdn-state-fp16]

limits:
  vram_reserve_mib: 1024
  vram_min_free_floor_mib: 512
  vram_max_budget_gb: 0
  auto_negotiate_headroom: true
  ram_reserve_mib: 12288
  systemd_memory_max_gib: 48
  max_context: 131072
  kv_resident: 131072
  kv_type: auto                              # auto | rk8v4 | rk4v4 | mxfp8 | fp8 | bf16
  spec_window: 0                             # 0 = --spec none; set 3..4 when speculative drafter is present
  pool_workers: 12
  prompt_cache_slots: 4
  vision_on_gpu: false                       # false = overlay, true = resident

generation:
  default_mode: build
  effort: medium
  max_tokens: 16384
  temperature: 0.6
```

#### C. `UnbiasedStrata` (`unbiased-strata` + `strata` / `strata-ik2`)
```yaml
name: local-strata
description: "UnbiasedStrata managed frontend + engine with VRAM/RAM handshake"

engine:
  provider: local-strata
  kind: unbiased_strata
  base_url: http://127.0.0.1:18090/v1
  model: my-strata-model
  frontend_bin: /usr/local/bin/unbiased-strata
  engine_bin: /usr/local/bin/strata          # or strata-ik2
  lib_dir: /usr/local/lib/unbiased-strata
  model_store_dir: ~/.local/share/models/my-strata-model
  expert_profile: /usr/local/share/unbiased-strata/expert-profile.bin
  host: 127.0.0.1
  port: 18090
  vision: true

limits:
  vram_reserve_mib: 1536
  vram_min_free_floor_mib: 768
  vram_max_budget_gb: 0
  auto_negotiate_headroom: true
  ram_reserve_mib: 12288
  systemd_memory_max_gib: 48
  max_context: 131072
  kv_resident: 32768
  kv_type: int8                              # int8 | fp8 | f16
  spec_window: 4
  pool_workers: 12
  prompt_cache_slots: 12
  vision_on_gpu: false

generation:
  default_mode: build
  effort: medium
  max_tokens: 16384
  temperature: 0.2
```

#### D. Attach-Only External Server (`local_openai`: Ollama, vLLM, SGLang, TabbyAPI)
```yaml
name: local-external
description: "Attach to an already-running local OpenAI-compatible inference server"

engine:
  provider: local-external
  kind: local_openai
  base_url: http://127.0.0.1:8080/v1
  model: my-served-model-id
  context_window: 65536
  timeout_ms: 180000

generation:
  default_mode: build
  effort: medium
  max_tokens: 8192
  temperature: 0.2
```

### 5.4 Setting, Verifying & Switching Profiles

1. **Discover available profiles:**
   ```bash
   ./bin/lostra --list-profiles
   ```
2. **Validate wiring and hardware headroom before launching:**
   ```bash
   ./bin/lostra --profile <name> --check-config
   ```
3. **Start or attach the engine and inspect live status:**
   ```bash
   ./bin/lostra --profile <name> --start-engine
   ./bin/lostra --profile <name> --engine-status
   ```
4. **Set the default active profile persistently:**
   Add `active_profile: <name>` to `~/.config/lostra/config.yaml` (user-global) or `<cwd>/.lostra/config.yaml` (project-scoped), or override per session via `LOSTRA_PROFILE=<name>` or `--profile <name>`.
5. **Switch or save profiles interactively inside the TUI:**
   - Press `Ctrl+L` (or run `/profile`) to list profiles tagged by backend (`[llama.cpp]`, `[strata-ik2]`, `[strata]`, `[ninfer]`, `[external]`).
   - Press `Enter` to attach if the matching engine is already running, or `s` / `r` to stop any conflicting managed GPU engine and start the selected profile.
   - Run `/profile save <name>` to snapshot the current live engine, model, limits, prompts, and theme into `~/.config/lostra/profiles/<name>.yaml`.
   - Press `Ctrl+V` (`/vram`) to adjust `limits.*` interactively and persist them to `~/.config/lostra/config.yaml`.

---

## 6. Two-Phase VRAM/RAM Handshake & Process Supervision (`internal/engine`)

1. **Pre-Spawn Handshake (`PreSpawnHandshake`):**
   - Queries `nvidia-smi` (`GPUInfo`) and `/proc/meminfo` (`RAMInfo`).
   - Enforces `vram_reserve_mib`, `vram_min_free_floor_mib`, optional `vram_max_budget_mib` / `vram_max_budget_gb`, and `ram_reserve_mib`.
   - When `auto_negotiate_headroom: true`, dynamically scales down `kv_resident`, `max_context`, or `spec_window` if free VRAM/RAM is tight, or fails fast if the minimum launch floor (`minLaunchVRAMMiB = 4096`) cannot be met.
2. **Process Supervision & GPU Handoff (`supervisor.go`):**
   - Automatically attaches if the requested model/backend is already loaded on the target endpoint; otherwise calls `StopAllEngines` to release GPU VRAM cleanly before starting a different managed engine/model.
   - Wraps managed spawns in `systemd-run --user --scope -p MemoryMax=... -p MemorySwapMax=0` when `systemd_memory_max_gib > 0`, polls `ProbeHealth` until ready, then runs `PostLoadHandshake` and `PreTurnHandshake` (`minTurnVRAMMiB = 384`).
   - Managed engines keep running detached on TUI exit when `keep_alive_on_exit: true`; run `./bin/lostra --stop-engine` or `/engine stop` to free VRAM.
