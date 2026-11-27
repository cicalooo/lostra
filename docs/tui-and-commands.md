# CLI, Slash Commands & TUI Guide

---

## 1. CLI Flags (`cmd/lostra`)

| Flag | Description |
| :--- | :--- |
| `--version` | Print version (`lostra 0.5.0-local`) and exit |
| `--config <path>` | Load an explicit YAML config file over built-in defaults |
| `--check-config` | Validate config, print `sessions_encryption` & key path, and probe GPU/RAM hardware |
| `--profile <name>` | Apply a YAML profile preset from `~/.config/lostra/profiles/`, `.lostra/profiles/`, or auto-discovered `model_stores.ninfer` artifacts |
| `--list-profiles` | List discovered YAML & external model-store profiles with backend badge, model, VRAM/RAM limits, and path |
| `--fps <30..60>` | Override UI frame rate (`30..60`, default `60`) |
| `--headless` | Run without launching the interactive TUI |
| `--prompt <text>` | Single-shot prompt for `--headless` execution |
| `-c`, `--continue` | Continue the most recent non-empty session in the current workspace |
| `--session <id\|slug\|title>` | Resume a specific session by ID, slug, or title match in the current workspace |
| `--replay <path>` | Replay an `events.ndjson` session log (transparently decrypts if key exists) |
| `--replay-json` | Print deterministic `SessionState` JSON when using `--replay` |
| `--install-engine` | Run cleanroom `scripts/install-unbiased-strata.sh` installer |
| `--engine-status` | Print JSON active backend (`strata`/`strata-ik2`/`llama.cpp`/`ninfer`/`external`) health, GPU VRAM, host RAM, model bundle, and handshake plan |
| `--start-engine` | Run VRAM/RAM handshake and launch/attach the active profile's local inference backend |
| `--stop-engine` | Stop all running local LLM engine scopes/PIDs and free VRAM |
| `--vram-reserve <MiB>` | Override VRAM reserve headroom (`>= 256`) |
| `--vram-max-budget <MiB>` | Override max GPU VRAM budget (`0 = auto`) |
| `--ram-reserve <MiB>` | Override host RAM reserve headroom (`>= 1024`) |
| `--max-context <tokens>` | Override `UnbiasedStrata` max context window (`>= 4096`) |
| `--kv-resident <tokens>` | Override `UnbiasedStrata` GPU-resident KV cache tokens (`>= 1024`) |
| `--max-tool-steps <n>` | Override max tool steps per turn (`0` = unlimited with automatic loop guard) |
| `--encrypt-sessions` | Idempotently encrypt existing plaintext session logs, `index.json`, and clipboard images in place |
| `--encrypt-dir <path>` | Target `.lostra` directory for `--encrypt-sessions` (defaults to `./.lostra`) |

---

## 2. Interactive Slash Commands

Typing `/` opens the live filtered command palette (`↑`/`↓` navigate, `Tab`/`Enter` complete or execute, `Esc` dismiss).

| Command | Action |
| :--- | :--- |
| `/new` | Clear conversation/context pills and start a brand-new persisted session in the same active working directory (`CWD`), keeping the running engine and encryption codec intact |
| `/rename <title>` | Display or set a custom persistent session title (`/title <title>`) without losing auto-generated history |
| `/compact [keep]` | Surgically compact older turns into a `<session_handoff>` pill while preserving the most recent `keep` turns (default `2`) |
| `/clear` | Clear visible transcript items in the current viewport without ending the session |
| `/sessions` | Open the 2-pane `/sessions` loader (title/slug search, 2-line session cards, scrollable semantic preview, `Ctrl+E` empty toggle, `Ctrl+D` delete, live `Enter` session switch) (`Ctrl+R`) |
| `/fork [seq]` | Branch the current session log and shadow checkpoint tree (optionally at `seq`) into a new sibling session |
| `/undo` | Revert the most recent shadow checkpoint batch on disk |
| `/explore <task>` | Spawn a read-only background `Explore` sub-agent rendered in docked progress strips |
| `/role` | Cycle active mode (`default/BUILD` → `PLAN` → `YEET`) |
| `/model` | Open the `Provider × Model × Effort` hot-swap selector (`Ctrl+M`) |
| `/profile [list\|show\|save <name>\|<name>]` | List, inspect, save, or apply YAML model/engine/VRAM presets; shows backend tags (`llama.cpp`, `strata-ik2`, `strata`, `ninfer`, `external`) with `Enter` (attach) & `s`/`r` (start/switch) (`Ctrl+L`) |
| `/vram`, `/limits` | Open the interactive VRAM & RAM Handshake limits modal (`Ctrl+V`) |
| `/engine [status\|start\|stop\|restart]` | Probe, start, stop, or restart the active local inference engine backend (`UnbiasedStrata`, `llama.cpp`, `ninfer`, or attach-only `external`) |
| `/skills [list\|drop <name>\|@name]` | List available skills, deactivate a skill pill, or activate a skill persistently |
| `/theme [name]` | Cycle or switch between the 5 built-in high-contrast themes (persisted to user config) |
| `/paste` | Paste clipboard image (saved encrypted under `.lostra/clipboard/` with thumbnail preview) or text (`Alt+V`) |
| `/firecrawl [status\|set <url> [token]]` | Check or configure a self-hosted Firecrawl Local instance |
| `/copy` | Copy the highlighted selection, or the last fenced code block / assistant reply (`Ctrl+Shift+C` / `Ctrl+Y`) |
| `/mouse` | Toggle in-TUI mouse capture (`MouseModeCellMotion`) vs native terminal selection (`F2`) |
| `/stop` | Stop the active agent turn (streaming or tool execution), clear queued prompts & approvals, and cancel Explore sub-agents (`Esc`) |
| `/help` | Toggle the keybinding & command cheat-sheet overlay (`F1`) |

---

## 3. Keybindings

| Keybinding | Action |
| :--- | :--- |
| `Enter` | Send prompt, or queue prompt if currently streaming |
| `Ctrl+Enter` | Immediate steering interrupt (`prompt_steered`): cancels active generation and prioritizes the new prompt |
| `Shift+Enter` / `Alt+Enter` | Insert newline in the prompt editor |
| `Esc` | Clear active text highlight or close active modal/palette; otherwise stop the running agent (LLM streaming, tool execution, pending permission/diff review, queued prompts, and Explore sub-agents) |
| `Tab` | Cycle active role (`default/BUILD` → `PLAN` → `YEET`), or accept completion when picker/palette is open |
| `Ctrl+M` | Open Model & Effort hot-swap modal |
| `Ctrl+L` | Open YAML Profile selector / save modal |
| `Ctrl+V` | Paste clipboard image if present on clipboard; otherwise toggle VRAM & RAM Limits modal |
| `Alt+V` | Paste clipboard image or text |
| `Ctrl+B` | Toggle the scrollable **Session Drawer** (right rail) |
| `Alt+PgUp` / `Alt+PgDn` (or `Shift+PgUp/Dn`) | Scroll the Session Drawer up/down (mouse wheel over the drawer also scrolls it independently) |
| `Ctrl+P` | Focus the Context Pill Bar (`←`/`→` select pill, `r` refresh file/rule, `d` drop pill, `Esc` unfocus) |
| `Ctrl+R` | Open the `/sessions` loader (`↑`/`↓` navigate, `Enter` switch live, `PgUp`/`PgDn` scroll preview, `Ctrl+E` toggle empty, `Ctrl+D` × 2 delete) |
| `Ctrl+T` / `Ctrl+O` | Collapse/expand the focused Thinking card (`Ctrl+T`) or Tool card (`Ctrl+O`) |
| `Alt+Up` / `Alt+Down` | Cycle focus across Thinking/Tool cards |
| `PgUp`/`Ctrl+U`, `PgDn`/`Ctrl+D`, `End`/`Ctrl+G` | Scroll main transcript viewport and toggle auto-follow |
| Mouse Drag / `2x`/`3x` Click | Highlight transcript or drawer text (copies on release via Linux `wl-copy`/`xclip`/`xsel` + OSC 52) |
| `Ctrl+Shift+C` / `Ctrl+Y` | Copy active highlight (or last code block / assistant reply) to Linux clipboard + OSC 52 |
| `F2` / `/mouse` | Toggle TUI mouse capture off/on for native terminal selection (`select-mode`) |
| `Ctrl+X` | Cancel all running background `Explore` sub-agents |
| `F1` | Toggle help overlay |
| `Ctrl+C` | Copy active selection if highlighted; otherwise exit `lostra` cleanly (restores terminal via `termguard`) |

---

## 4. TUI Ergonomics & Visual Features

### Empty-Chat & Live Processing Status
When a session starts (or after `/new` / `/clear`), the welcome card displays real-time engine and turn status instead of static text:
- **Live Engine State:** `● Engine online` (with model, context size, free VRAM), `◌ Loading engine`, `◌ Engine busy`, `▲ Engine warning`, or `○ Engine offline`.
- **Active Turn Telemetry:** `150ms` animated braille spinner (`⠋`..`⠏`), elapsed duration, live active tool status (`Running <tool>`), `Prefill <bar> X/Y (Z%)` progress bar during long prefills, live `tok/s` during decode, and always-visible `[Esc to stop]` (active card) + `● running · Esc:stop` (status strip) controls.
- **Reliable Agent Interruption (`Esc` / `/stop`):** Pressing `Esc` (once any active text selection, modal/palette, or per-hunk diff review is dismissed) or running `/stop` cleanly cancels LLM streaming, interrupts in-flight tool execution, clears pending permission/diff prompts and queued prompts, and cancels running `Explore` sub-agents.
- **Stall & Error Visibility:** Displays the most recent runtime error directly in red, and shows an amber warning (`⚠ No engine updates for Xs — prefilling large context or stalled (Esc to cancel)`) if an active turn receives no real engine progress for `>= 15s`.
- While messages are present, an active status card is appended below the transcript whenever streaming, loading, or busy.
- **Session Titles:** Auto-generated or custom session titles appear in the **Session Drawer** (`Ctrl+B`), `/sessions` loader, and terminal window title (`lostra — <title>`).

### OMP-Inspired Plan Checklists & Markdown
`internal/tui/markdown.go` renders prose, chroma-highlighted code fences (including unclosed streaming fences), blockquotes, and lists:
- Consecutive markdown task items (`- [ ]`, `- [x]`, `- [/]`, `- [-]`, `* [...]`) are grouped into a **`Plan Checklist`** box with a `<done>/<total>` progress bar (`renderMiniBar`).
- Status glyphs clearly distinguish task state: `☑` (done), `◐` (in-progress), `☐` (pending), `⊘` (skipped), and `↳` (indented sub-bullets).
- Top-level checklist items are separated by blank spacer lines with exact hanging indents for wrapped multi-line items. Ordered (`1. `) and unordered (`•`, `◦`, `▪`) lists likewise preserve nested indentation and hanging alignment.

### Scrollable Session Drawer (`Ctrl+B`)
- Responsive width (`clamp(terminal_width/3, 32, 42)` when terminal width `>= 88`) with fixed header (showing scroll `%`), section dividers, and scroll hint footer.
- Displays live status, session ID & active directory, Engine & VRAM usage bar, Context budget bar + badged context pills (`[rule]`, `[skill]`, `[file]`, `[handoff]`, `[profile]`), Explore sub-agent progress, and numbered checkpoints.
- Supports independent mouse-wheel scrolling (when cursor `X` is inside the drawer) and `Alt+PgUp` / `Alt+PgDn`.

### High-Contrast Themes (`internal/tui/theme.go`)
5 built-in 24-bit truecolor themes with background-bleed protection (`withBg`):
- `high-contrast` (default)
- `cyber-neon`
- `amber-crt`
- `crimson-forge`
- `cobalt-matrix`

### Multimodal Image Previews & Diff Review
- Referencing an image (`@image.png`, path, or pasting with `Alt+V`/`Ctrl+V`) renders a sub-cell Unicode sextant/half-block 24-bit thumbnail card (`internal/tui/image_preview.go`) above the prompt input.
- Pending file edits display an inline unified/split diff card (`internal/tui/diffview.go`) with `y` (accept file), `n` (reject file), `h` (per-hunk stepping), and `s` (toggle unified/split).

### Text Highlighting & Linux Clipboard Copy
- **Mouse Selection (`internal/tui/selection.go`):** Left-click drag (with automatic edge scrolling), double-click (word), and triple-click (line) highlight text in both the main transcript viewport and the `Ctrl+B` Session Drawer.
- **Clean Extraction:** Decorative left card borders (`┃ `) and trailing card padding whitespace are automatically stripped when copying.
- **Linux-First Copy (`Ctrl+Shift+C`):** Copies the active highlight (or falls back to the last code block / assistant reply) on drag release, `Ctrl+Shift+C`, `Ctrl+Y`, `/copy`, or `Ctrl+C` while highlighted—writing to the Linux clipboard via `wl-copy` / `xclip` / `xsel` alongside OSC 52 (`tea.SetClipboard`).
- **Native Terminal Select (`F2` / `/mouse`):** Toggles TUI mouse capture (`MouseModeCellMotion` ↔ `MouseModeNone`), displaying a `select-mode` badge in the status strip when mouse capture is off.
