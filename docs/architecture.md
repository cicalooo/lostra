# Architecture & Package Inventory

`lostra` strictly separates the **reactive TUI client** (`internal/tui`) from the **agent loop, tool execution, and local inference runtime** (`internal/runtime` and supporting core packages).

---

## Core Architectural Principles

1. **Hard Package Boundary:**
   - Core and runtime packages (`internal/event`, `internal/bus`, `internal/state`, `internal/config`, `internal/runtime`, `internal/tools`, `internal/checkpoint`, `internal/hashline`, `internal/sessioncrypto`, etc.) **never** import `internal/tui`, `charm.land/bubbletea/v2`, or `charm.land/lipgloss/v2`.
   - All UI updates flow over `internal/bus.Bus` as typed `event.Envelope` records.
2. **Commit-Before-Broadcast Event Log:**
   - `Bus.Publish` assigns monotonic `Seq`, `ID`, `TS`, and `Version = 1`, commits (and optionally encrypts) the `Envelope` to `event.Store` (`events.ndjson`) before fanning out to subscribers.
   - `state.SessionState.Apply(env)` is a pure deterministic reducer: live execution and `--replay` produce identical state.
3. **Single-Slot Inference Serialization:**
   - Local engines like `UnbiasedStrata` run single-slot decoding. `Runtime.streamSingleSlot` serializes requests with `slotMu`, executes `PreTurnHandshake`, and polls `Supervisor.WaitSlotIdle` before calling `StreamChat`.
4. **Non-Blocking Fixed-Tick UI (30–60 FPS):**
   - High-frequency token/tool deltas accumulate in `SessionState` and flush to the Bubble Tea viewport on frame ticks (`cfg.UI.FPS`, default `60`) alongside an independent `150ms` activity spinner tick.
5. **Terminal Safety (`internal/termguard`):**
   - Captures `termios` state and wraps execution with `SIGINT`/`SIGTERM` handlers and a `defer recover()` panic guard that restores raw mode, alt-screen, mouse tracking, and cursor state before writing errors.

---

## Runtime & Event Dataflow

```mermaid
flowchart LR
    TUI["internal/tui\n(Bubble Tea v2)"] -->|"SubmitPrompt / SteerPrompt / StopAgent / Decisions"| RT["internal/runtime\n(Agent Loop & Queue)"]
    RT -->|"Publish Envelope"| BUS["internal/bus\n(Pub/Sub, SwapStore)"]
    BUS -->|"Commit & Seal (AES-256-GCM)"| STORE["internal/event.Store\n(events.ndjson)"]
    STORE <-->|"SealLine / OpenLine"| CRYPTO["internal/sessioncrypto"]
    BUS -->|"Committed Envelopes"| TUI
    RT --> CTX["internal/contextmgr\n(Rules, Skills, Budget, /compact)"]
    RT --> CHK["internal/checkpoint\n(Shadow Blobs, /undo, /fork)"]
    RT --> TOOLS["internal/tools\n(read, edit, rg, bash, web, vision)"]
    RT --> LLM["internal/llm\n(OpenAIClient SSE + Idle Watchdog)"]
    RT --> ENG["internal/engine\n(Multi-Engine Drivers & VRAM/RAM)"]
    RT --> LSP["internal/lsp"]
    RT --> MCP["internal/mcp"]
```

---

## Complete Package Inventory

### Binary Entrypoint
* **`cmd/lostra`** — CLI flag parser, config/profile loader, `--check-config`, `--install-engine` / `--engine-status` / `--start-engine` / `--stop-engine`, `--encrypt-sessions` migration runner, `--replay` / `--replay-json`, `--headless` runner, and TUI launcher (`main.go`).

### Eventing, State & Persistence
* **`internal/event`** — Canonical `Envelope` (`SchemaVersion = 1`), 31 event `Type` constants (including `session_titled`) and payload structs, and append-only NDJSON `Store` with `WithCodec` encryption support and large-line `bufio.Reader` `Replay` (`types.go`, `store.go`).
* **`internal/bus`** — Ordered commit-before-broadcast pub/sub `Bus` (`defaultBufferSize = 4096`), blocking & `NonBlocking()` subscriptions, and `HasStore` / `SwapStore` / `CloseStore` for live `/new` and `/sessions` switching (`bus.go`).
* **`internal/state`** — Pure deterministic `SessionState` projection (`Apply`, `Clone`), session `Title` / `TitleSource`, `TranscriptItem` timeline cards, `TelemetrySnapshot`, `EngineStatusPayload`, `CheckpointRef`, and `SubagentStatus` (`state.go`).
* **`internal/sessioncrypto`** — Stdlib AES-256-GCM codec (`Codec`) for per-line NDJSON encryption (`lostra:enc:v1:`) and binary blobs (`LOSTRAENC1\x00\x01`), domain-separated AADs (`AADEvent`, `AADIndex`, `AADMeta`, `AADClipboard`), and Linux key management (`~/.config/lostra/session.key` at `0600`) (`crypto.go`).
* **`internal/sessions`** — Smart multi-turn session title & slug generator (`namer.go`), `NewSessionID` (`ses_YYYYMMDD_HHMMSS_<hex>`), encrypted per-session `meta.json` sidecars (`meta.go`), persistent `Indexer` (`index.json` + title/slug search + `Delete`), `LoadTranscriptWithCodec`, and `MigrateLostraDir` (`index.go`, `migrate.go`).
* **`internal/checkpoint`** — Content-addressed shadow workspace snapshot `Manager` outside `.git` (`blobs/<sha256>` + `<chk_id>.json`) powering `/undo` and `ForkSession` / `ForkSessionWithCodec` (`/fork`) (`store.go`, `types.go`).

### Agent Runtime, Context & Inference
* **`internal/runtime`** — Async prompt queue & worker loop (`Runtime`), immediate steering interrupts (`SteerPrompt`), unified interruption (`StopAgent` / `IsBusy` / `/stop`), session auto-titling & `/rename`, `/new` (`NewSession`), live session switching (`SwitchSession`) + empty 0-turn session pruning, `/undo`, `/fork`, 4-stage `CompactToTarget` + HTTP 400 overflow retry, permission/diff gates, profile/model hot-swapping, `toolLoopGuard` doom-loop protection, and background `Explore` sub-agents (`runtime.go`, `roles.go`, `subagent.go`, `loop_guard.go`).
* **`internal/contextmgr`** — Workspace rule auto-discovery (`AGENTS.md`, `CLAUDE.md`, `.lostra/RULES.md`, `.cursorrules`), pinned `@file` / `@skill` / profile prompt pills, token budgeting (`Budget`), and surgical `/compact` `<session_handoff>` summarization (`manager.go`).
* **`internal/llm`** — Streaming OpenAI-compatible HTTP/SSE client (`OpenAIClient`), `<think>...</think>` tag splitter, XML `<tool_call>` fallback parser, `ParseSSEWithHeartbeat`, and per-stream idle stall watchdog (`openai.go`, `sse.go`, `types.go`).
* **`internal/engine`** — Pluggable backend `Driver` layer (`drivers.go`: `unbiased_strata` [`strata` / `strata-ik2`], `llama_cpp` [`llama-server`], `ninfer` [`ninfer-serve` with `auto`/`mxfp8`/`rk8v4` KV, `--kv-headroom-mib`, `--vision-residency overlay`/`resident`, and `--spec`/`--draft-tokens`], and attach-only `local_openai` [`external`]), decoupled `Supervisor` (`supervisor.go`), `nvidia-smi` GPU & `/proc/meminfo` RAM `HardwareProber` (`vram.go`), two-phase VRAM/RAM headroom handshake (`PreSpawnHandshake`, `PostLoadHandshake`, `PreTurnHandshake`), exclusive GPU handoff on profile switch, `systemd-run` memory cap launcher, model bundle discovery (GGUF shards, `.ninfer` artifacts, `mmproj`, `mtp.safetensors` `DraftFile` in `modelstore.go`), `extra_env` (`IK2_*`), `/tokenize` + `WaitSlotIdle`.

### Tools, Editing & Workspace Services
* **`internal/tools`** — `Registry`, `SessionAllowList`, workspace path sandboxing, and built-in tools (`read`, `glob`, `rg`, `ast_search`, `edit`, `write`, `bash`, `explore`, `view_image`, `web_fetch`, `web_search`).
* **`internal/hashline`** — Canonical 12-bit (`SHA-256`) 3-hex line anchor formatter (`42:a3f| ...`) and atomic conflict-detecting `edit` engine (`replace`, `insert_after`, `delete`) (`hashline.go`, `edit.go`).
* **`internal/diff`** — Unified & split diff computation (`Compute`, hunk parsing) and selective hunk decision application (`diff.go`).
* **`internal/files`** — `.gitignore`-aware workspace file `Indexer` (excluding `.git`, `node_modules`, `.lostra/sessions`, `.lostra/clipboard`) and `@` fuzzy path matcher (`indexer.go`).
* **`internal/skills`** — Embedded (`@skill-creator`), user-global, and workspace `SKILL.md` parser and precedence-ordered `Discover` / `Match` / `Find` registry (`skills.go`).
* **`internal/web`** — Zero-cost (`$0`) web `Reader` supporting self-hosted Firecrawl Local (optional), direct `Accept: text/markdown` negotiation, pure-Go HTML extraction, keyless `r.jina.ai`, and DuckDuckGo HTML search (`reader.go`).
* **`internal/lsp`** — Post-edit JSON-RPC LSP client & `Manager` (`WaitForDiagnostics`) for feeding compiler/linter diagnostics back to the model (`client.go`, `manager.go`).
* **`internal/mcp`** — External MCP server `Manager` (`stdio` & HTTP/SSE transports) dynamically registering `mcp:<server>:<tool>` entries into `tools.Registry` (`client.go`, `manager.go`).

### Terminal & TUI Client
* **`internal/config`** — Layered YAML + environment configuration loader (`Load`, `Validate`), configurable external `model_stores.ninfer` (`LOSTRA_NINFER_MODELS_DIR`), strictly-local provider enforcement (`unbiased_strata`, `llama_cpp`, `ninfer`, `local_openai`), role bindings, scoped permission rules, and YAML + auto-discovered `Profile` selection (`config.go`, `profile.go`).
* **`internal/clipboard`** — Linux Wayland (`wl-paste`/`wl-copy`) and X11 (`xclip`/`xsel`) clipboard image & text reader/writer with encrypted `WriteImageBytes` / `ReadImageFile` (`clipboard.go`).
* **`internal/termguard`** — `termios` state preservation, ANSI alt-screen/mouse/bracketed-paste/focus enter/restore sequences, signal trapping (`SIGINT`/`SIGTERM`), and panic recovery (`guard.go`).
* **`internal/tui`** — Reactive Bubble Tea v2 `Model` (`app.go`), pane-aware text highlighting & Linux clipboard copy (`selection.go`), semantic card renderer & live activity status (`cards.go`), scrollable `Ctrl+B` Session Drawer (`drawer.go`), OMP-inspired markdown & `Plan Checklist` renderer (`markdown.go`), inline diff viewer (`diffview.go`), context pill bar (`pills.go`), modals for model/VRAM/profile/sessions (`selector.go`, `vram_modal.go`, `profile_modal.go`, `sessions.go`), sub-cell sextant image thumbnail previewer (`image_preview.go`), slash palette/help (`slash.go`), and 5 high-contrast 24-bit truecolor themes (`theme.go`).

---

## Huge-Context Reliability & Anti-Hang Protections

Large codebase analysis jobs can trigger multi-step tool loops and long prompt prefills. `lostra` enforces several layered safeguards:

1. **SSE Idle Watchdog & Keepalive Progress Cap (`internal/llm`):**
   - `ParseSSEWithHeartbeat` separates real SSE `data:` engine progress from comment keepalives (`: ping` from `unbiased-strata --sse-ping-interval 10`).
   - Idle timeout cancels the HTTP request and returns `"llm: stream stalled (no engine data or keepalive for ...)"` if `Provider.TimeoutMs` (default `180s`) elapses with zero traffic.
   - Keepalive-only streams (when `: ping` arrives while the engine is wedged at full context) cannot extend waiting forever: a hard no-progress timer (`3 × idleTimeout`, capped at `5m` for normal timeouts) aborts with `"llm: stream stalled (no engine progress for ...; only keepalives received)"`, and keepalives do not emit fake telemetry resets so the TUI stall warning triggers accurately.
2. **Busy Slot Visibility & Bounded Slot Wait (`internal/engine`, `internal/runtime`):**
   - `Runtime.streamSingleSlot` uses `slotMu.TryLock()` to emit `EngineStatus{State: "busy"}` if another caller (e.g., an `Explore` sub-agent) holds the slot, and `Supervisor.WaitSlotIdle` emits periodic busy progress updates up to a `120s` cap (`slotIdleWaitTimeout`) while respecting `ctx.Done()`.
3. **Bounded Search & Read Tools (`internal/tools`):**
   - `rg`: streams `StdoutPipe`, enables `--max-columns 400 --max-columns-preview --max-filesize 2M`, enforces a `30s` timeout, clips individual lines at `600` bytes, and terminates at `max_results` or `32 KiB` of output.
   - `read`: skips files `> 8 MiB` and binary files (NUL-byte check), and truncates single reads at `48 KiB`.
   - `ast_search`: checks `ctx.Err()` per file in Go AST scans, enforces `30s` timeout on `sg`, and caps output at `32 KiB`.
4. **History Cap, Doom-Loop Guard, Escalating Auto-Compaction & Overflow Retry (`internal/contextmgr`, `internal/runtime`):**
   - Tool outputs appended to `r.history` are capped at `24 KiB` (`capToolOutputForHistory`, retaining 70% head + 25% tail).
   - Before each LLM step, `runTurn` computes projected context against the effective context limit (`min(Provider.ContextWindow, EffectiveLimits.MaxContext)`), accounting for ~3 chars/token history estimation, attached images, serialized tool JSON schemas (`EstimateToolDefsTokens`), engine-reported `Usage.PromptTokens + CompletionTokens` plus incremental message delta, and capped output headroom (`min(MaxTokens, effectiveCtx/4)`).
   - Whenever projected usage reaches `>= 75%` of `effectiveCtx` (or `projected + outputReserve >= effectiveCtx`), `Runtime.compactToTarget` triggers non-canceling 4-stage `ContextMgr.CompactToTarget` down to `55%`: (1) keep 2 turns, (2) keep 1 turn, (3) intra-turn middle-step trim retaining `history[0]` + trailing tool batch, and (4) progressive payload truncation, while capping `<session_handoff>` entries and bounding handoff XML size to `12 KiB`.
   - If the engine still returns a context-overflow HTTP 400 (e.g., `exceeds the available context`), `runTurn` automatically runs `compactToTarget` (to `45%`, then `30%`) and retries the step cleanly (up to 2 attempts).
   - Productive tool loops are **unlimited by default** (`max_tool_steps: 0`), guarded by `toolLoopGuard` (`internal/runtime/loop_guard.go`) which detects identical repeated calls, consecutive tool errors, or 2-step oscillation without state mutations—nudging first and then forcing a clean wrap-up summary step (`Tools: nil`). An explicit positive `max_tool_steps` cap can still be configured via YAML, profile, `LOSTRA_MAX_TOOL_STEPS`, or `--max-tool-steps`.
5. **Deterministic Agent Interruption (`Esc` / `/stop`):**
   - `state.SessionState.Apply` preserves `Streaming = true` and `ActiveTurnID` across intermediate `turn_done` events with `finish_reason: "tool_calls"`, ensuring stop controls stay armed throughout multi-step tool execution and permission/diff approval gates.
   - `Runtime.StopAgent()` atomically clears queued prompts, cancels the active `turnCtx` (interrupting streaming HTTP requests, blocking tool execution, or approval gates), and cancels all running `Explore` sub-agents; `runTurn` guarantees a single terminal `turn_done (finish_reason: "cancelled")` envelope on any canceled exit path so UI state resets cleanly.
