# `lostra` Documentation

**`lostra`** (`0.5.0-local`) is a clean-room, strictly local-inference TUI coding agent harness written in Go (`1.27`), built with **Bubble Tea v2** (`charm.land/bubbletea/v2`) and **Lip Gloss v2** (`charm.land/lipgloss/v2`). It combines an OpenCode-inspired reactive event-driven UI with Oh My Pi (`omp`)-inspired terminal ergonomics, local engine telemetry, hash-anchored edits, shadow checkpoints, surgical context compaction, and transparent at-rest session encryption.

---

## Documentation Index

| Document | Contents |
| :--- | :--- |
| [architecture.md](architecture.md) | Core UI/runtime split, event bus dataflow, complete `cmd/` + 22 `internal/*` package inventory, and huge-context hang protections |
| [tui-and-commands.md](tui-and-commands.md) | CLI flags, interactive slash commands (`/new`, `/rename`, `/compact`, `/undo`, `/fork`, `/sessions`, `/stop`, `/mouse`, etc.), keybindings (`Esc` stop, `Ctrl+R` upgraded session loader), text highlighting & `Ctrl+Shift+C` copy, OMP checklists, empty-chat live status, scrollable drawer, and themes |
| [configuration-and-engine.md](configuration-and-engine.md) | Config precedence, `config.yaml` schema, wiring local engines (`llama.cpp`, `ninfer`, `unbiased_strata`, `local_openai`) & models, sizing YAML profiles to your hardware spec, and two-phase VRAM/RAM handshake |
| [sessions-and-security.md](sessions-and-security.md) | Session layout (`meta.json` sidecar + `ses_YYYYMMDD_HHMMSS_<hex>` IDs), smart multi-turn naming + `/rename`, empty pruning, live switching, AES-256-GCM encryption (`events.ndjson`, `index.json`, `meta.json`, clipboard), key management, `/undo`, `/fork`, and `termguard` |
| [tools-skills-extensions.md](tools-skills-extensions.md) | Built-in tools, hash-anchored `edit`, `@skill` discovery & `@skill-creator`, zero-cost web reader / Firecrawl Local, LSP diagnostics, and MCP bridge |
| [SPEC.md](../SPEC.md) | Foundational architecture specification |
| [EVENTS.md](../EVENTS.md) | Canonical NDJSON event envelope, payload schemas, and replay contract |

---

## Quick Start

### Build & Test

```bash
# Run the full test suite with Go race detector
go test -race ./...

# Build the local binary
go build -o bin/lostra ./cmd/lostra
```

### Common Invocations

```bash
# Validate config, limits, encryption key path, and probe local GPU/RAM
./bin/lostra --check-config

# Launch interactive TUI in the current directory
./bin/lostra

# Continue the most recent workspace session, or resume a specific ID
./bin/lostra -c
./bin/lostra --session ses_...

# List and launch with a configured YAML profile
./bin/lostra --list-profiles
./bin/lostra --profile <profile-name>

# Single-shot headless execution
./bin/lostra --headless --prompt "Summarize internal/bus/bus.go"

# Deterministic replay of a session log (transparently decrypts if key exists)
./bin/lostra --replay .lostra/sessions/<session_id>/events.ndjson --replay-json
```

---

## Repository Layout

| Path | Purpose |
| :--- | :--- |
| `cmd/lostra/` | CLI entrypoint (`--headless`, `--replay`, `--check-config`, `--profile`, `--install-engine`, `--start-engine`, `--stop-engine`, `--encrypt-sessions`) |
| `internal/` | 22 modular Go packages implementing the event store/bus, runtime, tools, TUI, local engine supervisor, crypto, LSP/MCP, skills, and web reader |
| `docs/` | User and developer documentation |
| `scripts/` | Setup scripts (`install-unbiased-strata.sh`) |
| `.lostra/` | Workspace-local config, profiles (`profiles/`), encrypted session logs (`sessions/`), and encrypted clipboard images (`clipboard/`) |
| `SPEC.md`, `EVENTS.md` | Canonical architecture and NDJSON event contracts |
