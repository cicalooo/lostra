# `lostra` — Foundational Architecture Specification (`SPEC.md`)

> For detailed operational guides, CLI/slash command references, package inventory, and encryption instructions, see [docs/README.md](docs/README.md).

`lostra` is a clean-room, ground-up, strictly local-inference TUI coding agent harness fusing **OpenCode** (client/server event split, semantic card layout, multi-provider/role routing, diff review, permissions, session continuity) and **Oh My Pi (`omp`)** (high-density terminal ergonomics, local-first inference telemetry, hash-anchored edits, shadow checkpoints, surgical compaction, plan checklist formatting).

---

## 1. Goals & Tech Stack Rationale

* **Language & TUI Stack:** Go (`1.27+`) using `charm.land/bubbletea/v2`, `charm.land/lipgloss/v2`, `github.com/charmbracelet/x/ansi`, `github.com/charmbracelet/x/term`, `github.com/alecthomas/chroma/v2`, and `gopkg.in/yaml.v3`.
* **Performance & Memory Footprint:** Native single-binary distribution with `<15ms` cold startup, low RSS (~12–25 MB vs. 150–250+ MB for JS/Node runtimes), zero garbage-collection stalls during fast local token streaming, and differential cell rendering via Ultraviolet (`bubbletea/v2`).
* **Clean-Room Isolation:** Built from the ground up for strictly local inference, targeting local engines (`UnbiasedStrata`, `llama.cpp`, `NInfer`, and local OpenAI-compatible servers).

---

## 2. Core Architectural Split (UI vs. Agent Runtime)

`lostra` strictly decouples the **reactive TUI client** from the **agent state machine & tool runtime**:

1. **Hard Package Boundary:**
   * Core & runtime packages (`internal/event`, `internal/bus`, `internal/state`, `internal/config`, `internal/hashline`, `internal/checkpoint`, `internal/runtime`, `internal/sessioncrypto`, etc.) **MUST NEVER** import `internal/tui`, `charm.land/bubbletea/v2`, or `charm.land/lipgloss/v2`.
   * The TUI (`internal/tui`) is a pure reactive observer and command dispatcher over the typed event bus (`internal/bus`).
2. **Append-Only Event Store + Typed Pub/Sub Bus:**
   * Every state transition is persisted as a single-line NDJSON `event.Envelope` (encrypted at rest via `internal/sessioncrypto` when enabled) in an append-only session log before fan-out to bus subscribers (`defaultBufferSize = 4096`).
   * `Bus.SwapStore` supports live session transitions (`/new`) in the active directory without restarting the TUI or inference engine.
   * This enables deterministic `--replay <session.ndjson>`, `--headless` execution, time-travel `/undo`, and conversation `/fork` without duplicating logic.
3. **Fixed-Tick Non-Blocking Rendering (30–60 FPS) + Activity Ticker:**
   * Bubble Tea v2 runs with `tea.WithFPS(cfg.UI.FPS)` (clamped `30..60`, default `60`).
   * High-frequency `thought_delta`, `text_delta`, and `tool_output_delta` chunks accumulate in `state.SessionState` and flush on frame ticks, paired with a `150ms` activity spinner/elapsed/stall-detector tick.
4. **Transport Contract (In-Process & Forward-Declared UDS):**
   * **In-Process (Default):** `internal/bus.Bus` delivers `event.Envelope` values over Go channels backed by `internal/event.Store`.
   * **Out-of-Process Wire Contract (Forward-Declared):** `$XDG_RUNTIME_DIR/lostra/<session_id>.sock` (Unix domain socket) using identical newline-delimited JSON frames.

---

## 3. Theme, Card Layout & Ergonomics

* **Layout Modes:**
  * Default: **Single-column focus mode** maximizing transcript width and low visual chrome.
  * Toggleable **Scrollable Session Drawer (`Ctrl+B`)**: responsive right rail (`clamp(width/3, 32, 42)`) with fixed header + scroll `%`, mouse-wheel and `Alt+PgUp`/`Alt+PgDn` scrolling, live status, Engine & VRAM usage bar, Context budget bar + badged pills, Explore sub-agents, and Checkpoints; auto-expands on diffs or parallel sub-agents (configurable).
* **Semantic 24-Bit Truecolor Themes:**
  * Default: **`high-contrast`** (OLED dark `#07090D` canvas, `#0E131D` surface, `#141B29` card, `#38BDF8` primary, `#FFB000` plan, `#00E676` build, `#FF2E63` yeet, `#00F0FF` explore).
  * Built-in cycle via `/theme`: `high-contrast`, `cyber-neon`, `amber-crt`, `crimson-forge`, `cobalt-matrix`.
* **Borderless Left-Accent-Bar (`┃`) Card Anatomy:**
  * **Empty-Chat & Live Processing Status Card:** Displays real-time engine state (`online`, `loading`, `busy`, `warning`, `offline`), spinner, elapsed timer, active tool status (`Running <tool>`), prefill progress bar, stall warning (`>= 15s` silent), `[Esc to stop]` / `● running · Esc:stop` controls, and latest errors.
  * **User Prompt Card:** `┃` left bar in `AccentPrimary`, `CardBg`, wrapped prompt body.
  * **Collapsible Thinking Card:** `┃` left bar in `TextDim`; rolling viewport (`16` lines while streaming) auto-collapsing to 1 line (`▸ Thought for 1.8s (142 tokens)`) on `thought_done`; toggleable via `Ctrl+T`.
  * **OMP-Inspired Plan Checklists & Markdown:** Task lists (`- [ ]`, `- [x]`, `- [/]`, `- [-]`) render inside a framed `Plan Checklist <done>/<total>` progress box with `☑`/`◐`/`☐`/`⊘` glyphs, nested `↳` sub-items, top-level item spacing, and hanging indents.
  * **Collapsible Tool Card:** `┃` left bar colored by status (`StatusWarn`/`StatusOK`/`StatusErr`), 3-line rolling viewport collapsing to 1 line; toggleable via `Ctrl+O`.
  * **Inline Diff Review Card:** Unified/split diff with `DiffAddBg`/`DiffDelBg` tinting and 1-key inline controls (`y` accept, `n` reject, `h` hunk review, `s` split/unified toggle).
  * **Staged Image Thumbnail Preview:** Sub-cell Unicode sextant/half-block 24-bit color preview above the prompt box for `@image` and pasted clipboard images.
  * **Docked Sub-Agent Strips, Interactive Context Pill Bar (`Ctrl+P`), & Bottom Status Strip.**

---

## 4. Configuration Schema (`config.yaml`)

### 4.1 Precedence Order
1. Built-in defaults (`config.DefaultConfig()`)
2. User global config: `$XDG_CONFIG_HOME/lostra/config.yaml` (`~/.config/lostra/config.yaml`)
3. Project config: `<repo>/.lostra/config.yaml`
4. Active YAML profile (`active_profile`, `LOSTRA_PROFILE`, `--profile`)
5. Environment overrides (`LOSTRA_FPS`, `LOSTRA_MAX_TOOL_STEPS`, `LOSTRA_NINFER_MODELS_DIR`, `LOSTRA_SESSION_ENCRYPTION`, `LOSTRA_SESSION_KEY`, `LOSTRA_SESSION_KEY_FILE`, `LOSTRA_FIRECRAWL_URL`, `LOSTRA_FIRECRAWL_TOKEN`)
6. CLI flags (`--config`, `--fps`, `--profile`, `--max-tool-steps`, `--vram-*`, `--ram-reserve`, `--max-context`, `--kv-resident`)

### 4.2 Schema Sections (Strictly Local Providers)

```yaml
active_profile: ""
default_role: build
max_tool_steps: 0                # 0 = unlimited with automatic toolLoopGuard

providers:
  local-strata:
    kind: unbiased_strata        # unbiased_strata | llama_cpp | ninfer | local_openai
    base_url: http://127.0.0.1:18090/v1
    headers: {}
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
      model_store_dir: ~/.local/share/models/default
      expert_profile: /usr/local/share/unbiased-strata/expert-profile.bin
      host: 127.0.0.1
      port: 18090
      alias: my-local-model
      vision: true
      extra_env: {}              # optional engine env overrides (e.g. IK2_* for strata-ik2)
      limits:
        vram_reserve_mib: 1024
        vram_min_free_floor_mib: 512
        vram_max_budget_mib: 0
        auto_negotiate_headroom: true
        ram_reserve_mib: 4096
        systemd_memory_max_gib: 0
        max_context: 65536
        kv_resident: 32768
        kv_type: int8            # auto | int8 | f16 | fp8 | q8_0 | q4_0 | rk8v4 | rk4v4 | mxfp8 | bf16
        spec_window: 0
        pool_workers: 8
        prompt_cache_slots: 4
        vision_on_gpu: false

  local:
    kind: llama_cpp
    base_url: http://127.0.0.1:8080/v1
    timeout_ms: 120000
    context_window: 65536
    supports_reasoning: true
    reasoning_effort_param: reasoning_effort

roles:
  plan:
    provider: local
    model: local-model
    effort: high                 # off | low | medium | high | xhigh
    max_tokens: 16384
    temperature: 0.2
    read_only: true
    allowed_tools: [read, glob, rg, ast_search, explore, view_image, web_fetch, web_search]
  build:
    provider: local
    model: local-model
    effort: medium
    max_tokens: 32768
    temperature: 0.1
    read_only: false
    allowed_tools: [read, glob, rg, ast_search, edit, write, bash, explore, view_image, web_fetch, web_search]
  yeet:
    provider: local
    model: local-model
    effort: high
    max_tokens: 32768
    temperature: 0.1
    read_only: false
    allowed_tools: [read, glob, rg, ast_search, edit, write, bash, explore, view_image, web_fetch, web_search]
  explore:
    provider: local
    model: local-model
    effort: low
    max_tokens: 4096
    temperature: 0.0
    read_only: true
    allowed_tools: [read, glob, rg, ast_search, view_image, web_fetch, web_search]

permissions:
  - {tool: read, pattern: "*", action: allow, workspace_only: true}
  - {tool: glob, pattern: "*", action: allow, workspace_only: true}
  - {tool: rg, pattern: "*", action: allow, workspace_only: true}
  - {tool: ast_search, pattern: "*", action: allow, workspace_only: true}
  - {tool: view_image, pattern: "*", action: allow}
  - {tool: web_fetch, pattern: "*", action: allow}
  - {tool: web_search, pattern: "*", action: allow}
  - {tool: bash, pattern: "go test*", action: allow, workspace_only: true}
  - {tool: bash, pattern: "git status*", action: allow, workspace_only: true}
  - {tool: bash, pattern: "rm -rf /*", action: deny, reason: "Blocked destructive root deletion"}
  - {tool: bash, pattern: "git push*", action: ask, reason: "Confirm remote git push"}
  - {tool: bash, pattern: "*", action: ask, workspace_only: true}

ui:
  fps: 60                        # 30..60
  theme: high-contrast
  diff_mode: unified             # unified | split
  auto_expand_drawer: true
  mouse: true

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
    enabled: true
    key_file: ""                 # defaults to ~/.config/lostra/session.key
```

---

## 5. Hash-Anchored Line Edit Format

To eliminate line-number drift and blind edit hallucinations, file reads emit short content hashes alongside 1-indexed line numbers, and edits validate every target anchor before mutating disk:

* **Canonical Line Hash:**
  1. Strip trailing `\r\n` or `\n` from the line.
  2. Compute `SHA-256` of the resulting UTF-8 line bytes.
  3. Take the top 12 bits (`uint16(sum[0])<<4 | uint16(sum[1])>>4`) encoded as 3 lowercase hex digits (`000`–`fff`).
* **Read Output Format:** `<line_no>:<hash>| <content>` (e.g. `42:a3f| func main() {`).
* **Edit Operations:** `replace`, `insert_after`, `delete`.
* **Conflict Detection (`HashMismatchError`):** Aborts atomically before writing and returns expected hash, actual hash, and `±3` lines of freshly anchored context.

---

## 6. Shadow-Checkpoint Tree Schema (`/undo`, `/fork`)

Checkpoints never run `git add` or mutate `.git/index`, keeping `git status` clean:

* **Storage Location:** `<workspace>/.lostra/sessions/<session_id>/checkpoints/`
  * Content-addressed file store: `blobs/<sha256>`
  * Per-checkpoint manifest: `<checkpoint_id>.json`
* **`/undo` Semantics:** Restores pre-batch file states (bytes/modes or removing newly created files where `existed: false`) and appends `checkpoint_restored`.
* **`/fork` Semantics:** Copies `events.ndjson` (preserving encryption when configured) up through the target `event_seq` into a sibling `session_id` directory, links the checkpoint tree, and emits `session_forked`.

---

## 7. Terminal Lifecycle & Panic/Signal Safety Guard

`internal/termguard` guarantees the user's shell is never left in raw mode, alternate screen, mouse tracking, or broken cursor state:

* Manages raw mode (`termios`), alternate screen (`DECSET 1049`), SGR mouse capture (`DECSET 1002` + `1006`), bracketed paste (`DECSET 2004`), and focus reporting (`DECSET 1004`).
* Captures original `termios` state, handles `SIGINT`/`SIGTERM`, and wraps execution in `defer recover()` so `Restore()` runs before printing any panic trace.

---

## 8. Implementation Status

* **Phase 0 (Implemented):** `SPEC.md`, `EVENTS.md`, Go module bootstrap, `event`/`bus`/`state`/`config`/`hashline`/`checkpoint` contracts, `termguard`, Bubble Tea v2 shell, and round-trip/safety tests.
* **Phase 1 (Implemented):** OpenAI-compatible SSE streaming client (`thought_delta`, `text_delta`, `tool_call`, `TTFT`, `tok/s`), smooth scrollback viewport, incremental Markdown/code highlighting, collapsible thinking cards, `@file` fuzzy picker, prompt queueing (`Enter` / `Ctrl+Enter`).
* **Phase 2 (Implemented):** Tool engine (`read`, `glob`, `rg`, AST search, hash-anchored `edit`, `write`, scoped `bash`), collapsible tool cards, inline hunk diff review (`y`/`n`/`h`/`s`), shadow checkpoints (`/undo`, `/fork`).
* **Phase 3 (Implemented):** `Tab` (`default/BUILD` → `PLAN` → `YEET`) & `Ctrl+M` hot-swap (`Role × Model × Effort`), Interactive Context Pill Bar (`AGENTS.md`, `@file` pins, `/compact` `<session_handoff>`), docked `Explore` sub-agent strips & `Ctrl+B` drawer.
* **Phase 4 (Implemented):** Post-edit LSP diagnostic injection, `stdio` & HTTP/SSE MCP bridge, `/sessions` (`Ctrl+R`) fuzzy switcher, full `--headless` and `--replay` execution.
* **Post-Phase 4 (Implemented):**
  * Cleanroom `UnbiasedStrata` supervisor, two-phase VRAM/RAM headroom handshake, `systemd-run` RAM bounds, and YAML profile configuration (`~/.config/lostra/profiles/`, `.lostra/profiles/`, `Ctrl+L`).
  * Persistent `@skill` discovery & embedded `@skill-creator`, multimodal `view_image` + encrypted clipboard images + sextant thumbnail previews, and zero-cost `web_fetch`/`web_search` (+ Firecrawl Local).
  * AES-256-GCM at-rest encryption (`internal/sessioncrypto`) for `events.ndjson`, `index.json`, and clipboard images + `--encrypt-sessions` in-place migration.
  * `/new` live session reset preserving `CWD`, scrollable `Ctrl+B` drawer, OMP-inspired `Plan Checklist` rendering, live empty-chat/active processing status, SSE idle watchdog + keepalive progress cap, bounded `rg`/`read`/`ast_search` tools, 24 KiB history capping, and 75% escalating auto-compaction + HTTP 400 overflow retry guard.
  * In-TUI mouse drag / double-click / triple-click text highlighting (`internal/tui/selection.go`), Linux `Ctrl+Shift+C` clipboard copy (`wl-copy`/`xclip`/`xsel` + OSC 52), `F2`/`/mouse` native-select toggle, unlimited productive tool loops guarded by `toolLoopGuard` (`internal/runtime/loop_guard.go`), configurable `max_tool_steps` (`config`, env, `--max-tool-steps`, profiles), and non-canceling multi-tool-safe mid-turn compaction.
  * Upstream `UnbiasedStrata` (`strata-ik2`) support (`extra_env` `IK2_*`, `fp8` KV cache, `mtp.safetensors` drafter discovery, `resident=1` + configurable headroom limits), plus unified agent stopping via `Esc` and `/stop` across streaming, tool loops, pending permission/diff approvals, queued prompts, and `Explore` sub-agents.
  * Decoupled multi-engine `Driver` layer (`internal/engine/drivers.go`) supporting `unbiased_strata`, `llama_cpp` (`llama-server`), `ninfer` (`ninfer-serve` with `auto`/`mxfp8`/`rk8v4`/`rk4v4`/`bf16` KV, `--kv-headroom-mib`, `overlay`/`resident` vision, `dspark`/`dflash2`/`mtp`), and attach-only `local_openai` (`external` servers), configurable `model_stores.ninfer` (`LOSTRA_NINFER_MODELS_DIR`) auto-discovery without duplicating YAML presets, warm attach on startup, exclusive GPU handoff on backend switches, and backend-tagged model/profile picker (`Ctrl+L`).
  * Upgraded session persistence (`meta.json` AES-256-GCM sidecar with `AADMeta`, sortable `ses_YYYYMMDD_HHMMSS_<hex>` IDs, 0-turn empty session pruning), deterministic multi-turn smart session name generation (`session_titled` + `/rename`), live `SwitchSession` restoration (history + `@skill` + `<session_handoff>`), and redesigned `/sessions` (`Ctrl+R`) loader + scrollable semantic transcript preview (`Ctrl+E` empty toggle, `Ctrl+D` double-confirm delete).
