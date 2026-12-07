# lostra

A terminal coding agent for local inference, built on the
[Basalt](https://github.com/jesdga95/basalt) inference engine. lostra starts or
attaches to a Basalt server on your GPU, then reads, edits and runs code in
your workspace through a fast Bubble Tea TUI or a scriptable headless mode.
Nothing leaves your machine.

- **GPU builds:** Ampere (RTX 30xx, `sm86` via the
  [basalt-3060X2](https://github.com/giocom/basalt-3060X2) port) now; Blackwell
  (RTX 50xx, `sm120`, upstream Basalt) is next.
- **Stack:** Go, Bubble Tea v2, Lip Gloss v2, chroma.

## Highlights

- **Engine lifecycle built in.** lostra probes the server and attaches if the
  model is loaded. Otherwise it validates the `.basalt` pack against your GPU
  build, launches `basalt serve`, shows load progress and waits until the model
  is ready. It stops the server on exit only if you ask it to.
- **Uses the whole engine.** `explore` fans independent questions out to
  sub-agents that run in parallel on Basalt's batch slots. Idle parking moves
  the model to RAM after a quiet spell, freeing VRAM for other work; it starts
  waking when you begin typing (about 3 s on an RTX 3090). A health watchdog
  reports crashes with the log tail and can relaunch the server and retry
  the interrupted turn.
- **Live engine telemetry** from Basalt's state stream: decode and prefill
  tok/s, speculative-draft acceptance, expert-cache hit rate, context use, VRAM,
  GPU load and temperature.
- **Reasoning control.** Six effort levels (`none` … `max`), reasoning shown or
  folded, and *answer now* to cut thinking short and get the answer.
- **Safe edits.** Edits use hash-anchored lines (`12:a3f| code`), so a stale
  edit is rejected instead of corrupting a file; a line that only moved is
  followed when the match is unambiguous. Exact `old_string` replacement works
  too. Every diff can be reviewed unified or split, and accepted whole or hunk
  by hunk.
- **Undo that covers everything.** A shadow git repository snapshots the
  workspace before any batch of changes, including `bash`. `/undo` restores
  both the files and the conversation.
- **Complete, replayable sessions.** Each session is an append-only event log,
  which resume, fork and replay all rebuild from. Logs can be encrypted with
  AES-256-GCM.
- **Context management.** Token counts come from the engine and the context
  window from the model. When the window fills, lostra first prunes: old tool
  output, file contents in old tool calls and earlier thinking become short
  stubs, while every message, the task and the plan stay verbatim. Only if
  that is not enough does it compact into an LLM-written handoff (with a
  deterministic fallback) that carries the open task word for word and keeps
  the newest steps.
- **Built for long tasks on a small model.** A `todo` plan that survives
  pruning and compaction, paged reads that never cut a file in the middle, a
  syntax check after every edit (`node --check`, `gofmt -e`, Python `ast`,
  `bash -n`, JSON, YAML), and a loop guard for repeated calls.
- **Vision.** Paste images from the clipboard, attach images or videos with
  `@path`, or let the agent open them with `view_media`. Previews render at
  full resolution through the Kitty graphics protocol (kwi, Ghostty, kitty),
  with a truecolor half-block fallback everywhere else (`ui.images`).
- **Extensible.** MCP servers, LSP diagnostics after edits, web fetch and search
  (self-hosted Firecrawl or SearXNG), ast-grep structural search, project
  rules, skills and roles.

## Requirements

- Linux with an NVIDIA GPU and a working Basalt install (`bin/basalt`, its
  Python `.venv`, a serve config and a `.basalt` pack)
- Go 1.27+ to build
- Optional: `wl-clipboard` or `xclip` (image paste), `ripgrep` (faster grep and
  glob), `ast-grep`, language servers

## Install

```sh
git clone https://github.com/cicalooo/lostra && cd lostra
make install            # builds with the version stamped, installs to ~/.local/bin
```

Arch Linux: `packaging/aur/lostra-git/PKGBUILD` builds a `lostra-git` package
(`makepkg -si` in that directory).

## Set up an engine

Create an engine profile that points at your Basalt install and serve config:

```sh
lostra --init-engine basalt-3090 --root ~/basalt \
       --serve-config ~/basalt/configs/rtx3090.json --build sm86
lostra --check-config
```

`--check-config` verifies the profile, the launcher, the Python environment and
the pack header (it reads only the first 64 KiB). It also checks that the
server, if one is running, has the model loaded and which inputs the model
accepts.

An engine profile (`~/.config/lostra/v2/engines/<name>.yaml`):

```yaml
kind: basalt
build: sm86             # sm86 (RTX 30xx) | sm120 (RTX 50xx)
root: ~/basalt          # holds bin/basalt and .venv
config: ~/basalt/configs/rtx3090.json
# model: my-alias       # default: the only model in the serve config
launch: auto            # auto: attach or start · attach: wait for a server · never: attach only
stop_on_exit: false     # keep the server warm between runs
startup_timeout: 5m
stall_timeout: 3m       # abort a stream that sends nothing for this long
idle_sleep: 15m         # park the model in RAM when idle (servers lostra started); 0 = off
restart_on_crash: true  # relaunch a crashed server and retry the interrupted turn
```

Engine commands: `lostra --engine-status`, `--start-engine`, `--stop-engine`,
`--prompt-stats` (exact token cost of the system prompt, tools and history);
in the TUI, `/engine status|sleep|wake|restart|stop|log` and `ctrl+e` for the
engine panel with live metrics and the server log.

## Use

```sh
lostra                       # TUI in the current directory
lostra -C ~/src/project      # another workspace
lostra -c                    # continue the latest session here
lostra --session ses_2026    # resume by id prefix
lostra --role plan --effort high

lostra --prompt "run the tests and fix what fails" --yes      # headless
lostra --yeet                                                 # full access: no approval prompts
echo "summarize main.go" | lostra --headless
lostra --prompt "…" --json                                    # NDJSON event stream

lostra --list-sessions
lostra --replay <session-id>                          # readable transcript
lostra --replay <session-id> --replay-mode messages   # exact model input
```

### Keys

| key | action |
|---|---|
| `enter` / `alt+enter`, `ctrl+j` | send / new line |
| `esc` | cancel the turn, close a panel, clear attachments |
| `ctrl+c` | cancel · clear input · press twice to quit |
| `ctrl+g` | answer now: stop thinking and answer (status shows "wrapping up") |
| `ctrl+t` | cycle reasoning effort |
| `shift+tab` | cycle role (build → plan → chat → yeet) |
| `ctrl+r` | sessions (switch, fork, delete) |
| `ctrl+p` | pinned files |
| `ctrl+e` | engine panel |
| `ctrl+o` | expand the last tool output or diff |
| `ctrl+y` | show / hide reasoning |
| `ctrl+v`, paste | attach the clipboard image, or pasted image/video files |
| `@path` | attach an image/video or mention a file (tab completes) |
| `up` / `down` | prompt history |
| `pgup` / `pgdn`, wheel | scroll |
| `?` | help |

**Approvals:** `y` allow · `a` always (adds a rule for the session) · `n` deny
· `e` deny with feedback for the model · `h` choose hunks · `s` split/unified.

### Commands

`/new` `/sessions` `/fork` `/undo` `/retry` `/continue` `/compact` `/context` `/role` `/effort`
`/pin` `/unpin` `/title` `/reload` `/grants` `/tools` `/copy` `/engine`
`/help` `/quit`. The same commands work in headless mode (`--prompt /compact`).

## Tools

| tool | what it does |
|---|---|
| `read` | files with hash anchors, directory listings |
| `edit` | anchored replace / insert / delete, applied atomically (anchors that moved are followed when unambiguous), or exact `old_string` → `new_string` |
| `write` | create or overwrite a file, or `append` to it to build a large file in parts (diff reviewed) |
| `todo` | the plan for a multi-step task, kept through pruning and compaction |
| `bash` | run a command in the workspace, streaming output, with a timeout |
| `glob`, `grep` | find files and text (ripgrep when available) |
| `explore` | read-only sub-agents for broad searches; several tasks run in parallel |
| `skill` | load a skill's instructions |
| `view_media` | look at an image or video file |
| `ast_search` | ast-grep structural search (if installed) |
| `web_fetch`, `web_search` | read pages and search (when `web.enabled`) |
| `mcp__<server>__<tool>` | tools from configured MCP servers |

Read-only tools run in parallel and start while the model is still
streaming; changes run in order through the permission gate. File-viewing
shell commands (`cat`, `head`, `tail`, `sed -n`, also after `cd dir &&`) are
served by `read`, so the model always gets line anchors it can edit with.
Reads are paged by size: whole lines, with the offset to continue from.
Every `edit` and `write` reports a syntax check of the file, and so does
`bash` for files a command names and changes (heredocs, `sed -i`);
`agent.disable_syntax_check: true` turns it off.

## Configuration

`~/.config/lostra/v2/config.yaml`, overridden per project by
`<workspace>/.lostra/config.yaml`. Every key is optional; see
[`examples/config.yaml`](examples/config.yaml).

```yaml
engine: basalt-3090
agent:   {role: build, compact_at: 0.75, keep_turns: 2, bash_timeout: 2m}
ui:      {theme: dark, show_reasoning: true, diff_style: unified, images: auto}
permissions:
  default: ask                 # ask | allow | deny
  review_edits: true
  allow: ["bash(go test *)", "edit(internal/**)"]
  deny:  ["bash(git push*)"]
sessions: {encrypt: false}     # lostra --gen-key, then true
mcp:
  servers:
    fs: {command: npx, args: ["-y", "@modelcontextprotocol/server-filesystem", "."]}
lsp:
  enabled: true
  servers: {gopls: {command: gopls, extensions: [".go"]}}
web: {enabled: true, firecrawl_url: "http://127.0.0.1:3002"}
roles:
  review: {description: "code review", read_only: true, effort: high}
```

**Rules and skills.** lostra loads project rules from `AGENTS.md`, `CLAUDE.md`,
`.lostra/RULES.md` and `.cursorrules`, plus your own
`~/.config/lostra/v2/RULES.md`. It loads skills (`SKILL.md` with front matter)
from `.agents/skills/`, `.lostra/skills/` and `~/.config/lostra/v2/skills/`.

**Roles.** `build` (all tools), `plan` (read-only, high effort), `explore`
(fast read-only search), `chat` (no tools), `yeet` (full access), plus any
you define.

**Yeet mode.** `yeet` is full access: every tool call runs without asking.
Ask rules, the default policy and edit review are skipped; only `deny` rules
still apply, so keep your hard stops there. The status bar shows a red
`YEET · full access` badge while it is on. Enter it with `shift+tab`,
`/role yeet` or `lostra --yeet`. A resumed session never comes back in yeet
unless lostra was started with `--yeet`. Any role can be made full access
with `full_access: true` in its config.

**State.** Sessions, checkpoints and engine logs live under
`~/.local/state/lostra/`, never inside your repository.

## Architecture

```
cmd/lostra          flags → setup → TUI | headless | replay
internal/basalt     typed Basalt client: SSE chat, tokenize, answer-now, telemetry, pack headers
internal/engine     supervisor (probe, attach, launch, readiness, stop) and GPU build descriptors
internal/agent      turn loop, tools, compaction, undo, fork, sub-agents
internal/event      event envelope, payloads, NDJSON store (optionally encrypted)
internal/bus        non-blocking pub/sub with delta coalescing
internal/history    events → model messages (the single projection)
internal/tui        transcript, markdown + syntax highlighting, diff review, panels
internal/…          gate, hashline, checkpoint, session, prompt, compact, mcp, lsp, crypto
```

More detail in [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) and
[`docs/EVENTS.md`](docs/EVENTS.md).

## Development

```sh
make test                              # vet + race tests
BASALT_ROOT=~/basalt make test-basalt  # real server, mock engine, no GPU
make fuzz                              # SSE parser and hashline edits
```

Unit tests run against a scripted fake Basalt server. The `basalt` tag starts
the real Basalt server in mock-engine mode to test launch, streaming and
shutdown end to end.

## License

Apache-2.0, see [LICENSE](LICENSE).
