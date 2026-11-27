# lostra

A strictly local-inference TUI coding agent harness written in Go (`1.27`), built with **Bubble Tea v2** (`charm.land/bubbletea/v2`) and **Lip Gloss v2** (`charm.land/lipgloss/v2`).

`lostra` separates a reactive 30–60 FPS terminal client from an append-only NDJSON event store and tool runtime, pairing high-density terminal ergonomics with local inference telemetry, hash-anchored edits, shadow checkpoints, surgical context compaction, and optional at-rest session encryption.

## Highlights

- **Reactive Event-Driven Architecture:** Strict package boundary between the Bubble Tea v2 TUI (`internal/tui`) and the runtime/event bus (`internal/bus`, `internal/event`, `internal/runtime`), enabling deterministic `--replay` and `--headless` execution.
- **Multi-Engine Local Driver Layer:** Supports `UnbiasedStrata` (`strata`, `strata-ik2`), `llama.cpp` (`llama-server`), `NInfer` (`ninfer-serve`), and attach-only local OpenAI-compatible servers with a two-phase VRAM/RAM headroom handshake and user-defined YAML profiles.
- **Surgical Tooling & Inline Diff Review:** Hash-anchored `read` and `edit` tools, workspace search, scoped permission gates (`allow`, `ask`, `deny`), inline unified/split diff approval (`y`/`n`/`h`/`s`), and shadow checkpoints (`/undo`, `/fork`).
- **Context & Session Management:** Auto-discovered workspace rules (`AGENTS.md`, `CLAUDE.md`, `.lostra/RULES.md`, `.cursorrules`), interactive context pills (`Ctrl+P`), surgical `/compact` handoffs, fuzzy session switcher (`Ctrl+R`), and AES-256-GCM at-rest encryption for session logs, index cache, and clipboard images.
- **Extensibility:** Built-in `@skill` discovery, zero-cost web reader (with optional Firecrawl Local), LSP post-edit diagnostics, and MCP bridge.

## Requirements

- **Go `1.27+`**
- A local OpenAI-compatible inference engine (`UnbiasedStrata`, `llama-server`, `ninfer-serve`, or another local server)

## Quick Start

### Build & Test

```bash
# Run the full test suite with the Go race detector
go test -race ./...

# Build the local binary
go build -o bin/lostra ./cmd/lostra
```

### Wire an Engine, Model & Profile

No machine-specific profiles are bundled. Point `lostra` at your local engine binary and model files/directory by creating `~/.config/lostra/profiles/<name>.yaml` (or `<repo>/.lostra/profiles/<name>.yaml`), then size `limits.*` to your GPU VRAM, RAM, and CPU specification:

```bash
# 1. Create a profile in ~/.config/lostra/profiles/<name>.yaml (see docs/configuration-and-engine.md)
# 2. Verify discovery and hardware headroom
./bin/lostra --list-profiles
./bin/lostra --profile <name> --check-config

# 3. Start/attach the engine or set active_profile: <name> in ~/.config/lostra/config.yaml
./bin/lostra --profile <name> --start-engine
./bin/lostra --profile <name>
```

See [docs/configuration-and-engine.md](docs/configuration-and-engine.md) for backend wiring (`llama_cpp`, `ninfer`, `unbiased_strata`, `local_openai`), model layouts, and hardware limit sizing templates.

### Common Invocations

```bash
# Validate config, limits, encryption key path, and probe local GPU/RAM
./bin/lostra --check-config

# Launch the interactive TUI in the current directory
./bin/lostra

# Continue the most recent workspace session, or resume a specific ID
./bin/lostra -c
./bin/lostra --session ses_...

# List and launch with a YAML profile preset
./bin/lostra --list-profiles
./bin/lostra --profile <profile-name>

# Single-shot headless execution
./bin/lostra --headless --prompt "Summarize internal/bus/bus.go"

# Deterministic replay of a session log
./bin/lostra --replay .lostra/sessions/<session_id>/events.ndjson --replay-json
```

## Repository Layout

| Path | Purpose |
| :--- | :--- |
| `cmd/lostra/` | CLI entrypoint (`--headless`, `--replay`, `--check-config`, `--profile`, `--install-engine`, `--start-engine`, `--stop-engine`, `--encrypt-sessions`) |
| `internal/` | Modular Go packages implementing the event store/bus, runtime, tools, TUI, local engine supervisor, crypto, LSP/MCP, skills, and web reader |
| `docs/` | Detailed user and developer documentation |
| `scripts/` | Setup scripts (`install-unbiased-strata.sh`) |
| `SPEC.md`, `EVENTS.md` | Foundational architecture specification and canonical NDJSON event contract |

## Documentation

- [Documentation Index](docs/README.md)
- [Architecture & Package Inventory](docs/architecture.md)
- [TUI, Keybindings & Slash Commands](docs/tui-and-commands.md)
- [Configuration, Profiles & Engine Drivers](docs/configuration-and-engine.md)
- [Sessions, Checkpoints & Encryption](docs/sessions-and-security.md)
- [Tools, Skills, Web Reader, LSP & MCP](docs/tools-skills-extensions.md)
- [Architecture Spec (`SPEC.md`)](SPEC.md)
- [Event Contract (`EVENTS.md`)](EVENTS.md)

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
