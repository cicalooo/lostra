# Lostra

An encrypted terminal chat for local LLMs on Arch Linux. It manages your local inference engine, works with files in a sandbox, searches the web without API keys, and keeps every chat encrypted on disk.

- **Four engines.** Starts, monitors, and unloads [NInfer-all](https://github.com/iamwavecut/ninfer-all), [llama.cpp](https://github.com/ggml-org/llama.cpp), [UnbiasedStrata](https://github.com/robertkarl/UnbiasedStrata), and [Basalt](https://github.com/jesdga95/basalt). Closing the last window frees GPU memory.
- **Auto-configured profiles.** Point Lostra at a `.ninfer`, `.gguf`, or `.basalt` file and it detects the engine, dense/MoE layout, vision support, speculative decoding, and context size automatically. Your active model choice persists across restarts and chat switches.
- **Full Settings page.** Configure appearance, chats, compaction, prompts, security, tool permissions, web/media services, engines, and MCP servers directly in the app (`/settings` or `Ctrl+P`).
- **Three modes.** `default` (ask before changes), `plan` (read-only planning), and `yeet` (full access).
- **Rich chat workflow.** Foldable thinking and tool cards, entry history (`↑`/`↓`), bulk session cleanup in Settings, branching and side-by-side model comparison, file-edit undo, in-chat and cross-chat search, `@file` mentions, reusable prompt templates, and mouse selection/copying in both the transcript and message box.
- **Skills and personalities.** Folders with a `SKILL.md` teach the model special tasks when it needs them, and saved personalities decide who answers and how much of the character shows, while code and tool calls stay plain.
- **Files, web, media, and MCP.** Images, PDFs, video frames (plus optional Whisper transcripts), local web search/scraping, sandboxed shell commands, stdio MCP servers, and native [REA](https://github.com/morluto/rea) reverse-engineering support.
- **Long chats.** Automatic compaction summarises older turns when context fills up while keeping full history on disk.
- **Themes & transparency.** Fifteen built-in themes plus `terminal` and custom TOML or Base16 schemes, previewed live, with configurable transparency per surface (`canvas`, `sidebar`, `status`, `cards`, `popups`) and surface tint opacity.

## Install

Requires Arch Linux (`x86_64`), a GPU, `bubblewrap` (for the shell sandbox), and at least one supported engine (`ninfer`, `llama-server`, `strata`, or `basalt`).

```sh
git clone https://github.com/cicalooo/lostra
cd lostra/packaging/aur/lostra
makepkg -si
```

Optional packages live in `packaging/aur/` and build the same way:

| Package | Provides |
| --- | --- |
| `lostra-ninfer-cuda` | NInfer-all engine (`.ninfer` models) |
| `lostra-llama-cuda` | `llama-server` (`.gguf` models) |
| `lostra-unbiasedstrata` | UnbiasedStrata engine (`.gguf` models) |
| `lostra-search` | SearXNG on `127.0.0.1:8888` |
| `lostra-firecrawl` | Firecrawl Local on `127.0.0.1:3002` |
| `lostra-rea` | Native REA MCP server (`rea-agents`) |
| `lostra-meta` | Meta package depending on all of the above |

Engine packages are built for RTX 30 series (`sm_86`); for another GPU, update `86` in the package `PKGBUILD`. Lostra checks these packages first, then `$PATH`. Basalt is loaded from `$PATH` (tested in scripted mode only).

To build from source without a package, run `cargo build --release` and install `target/release/{lostra,lostrad}` onto your `$PATH`. `cargo test` runs against a scripted engine and needs no GPU.

## Quick start

```sh
lostra setup                                                      # or: --models /path/to/models
systemctl --user enable --now lostra-searxng lostra-firecrawl     # optional web tools
lostra
```

`lostra setup` saves model folders and creates the encrypted vault — press Enter once to unlock automatically via your desktop keyring (or enter an optional passphrase), and write down the recovery code printed once. Without access and that code, stored chats cannot be recovered.

To add your first model profile, start `lostra`, press `Ctrl+P`, press `n`, and pick **From a model file…** (or paste/drag a file path directly onto the editor — desktop file pickers via `kdialog`/`zenity`, an in-terminal folder browser, and `file://` URLs are supported). The first profile becomes your default automatically.

## Use

Press `F1` for all keys, type `/` for command hints, or press `Ctrl+K` to search commands.

### Keys

| Key | Action |
| --- | --- |
| `Enter`, `Alt+Enter` | Send message, insert new line (configurable via `ui.send_key`) |
| `↑`, `↓` | Cycle previous messages and commands in the input box (`Esc` restores draft) |
| `Esc` | Stop current reply |
| `Shift+Tab` | Cycle `default`, `plan`, and `yeet` mode |
| `Ctrl+P` | Open Profiles and Settings |
| `Ctrl+K` | Command palette |
| `Ctrl+F`, `Ctrl+G` | Search all chats, find in current chat |
| `Ctrl+E` | Edit message in an external editor (desktop editor or `nano` by default) |
| `Ctrl+O`, `Ctrl+V` / `Ctrl+Shift+V`, `/screenshot` | Attach file, attach copied file/image (`Ctrl+V`) or paste file location (`Ctrl+Shift+V`), capture screen region |
| `Alt+P`, `Ctrl+Backspace` / `Ctrl+Delete` | Open full media preview (with frame scrubbing & playback for video), delete word backward/forward |
| Mouse drag, `Ctrl+Shift+C` | Select and copy text in transcript or message box |
| `Tab` | Switch focus between message box, chat, and sidebar |
| `t`, `e`, `r`, `R`, `[` / `]`, `B`, `y`, `u` | In chat: fold cards, edit, regenerate, compare profile, switch branch, tree, copy, undo tool edit |
| `Ctrl+C`, `Ctrl+Q` | Quit and unload model, or detach and keep model/reply running |
| `Ctrl+L` twice | Lock immediately |

### Modes

| Mode | Start with | Access |
| --- | --- | --- |
| `default` | `lostra` | Reads inside open folders; asks before writes, shell changes, or leaving open folders |
| `plan` | `lostra plan`, `Shift+Tab` | Read-only exploration and planning; `/go` carries out the plan (MCP tools still ask) |
| `yeet` | `lostra yeet`, `/yeet`, `Shift+Tab` | Full access with no sandbox or prompts, except tools explicitly set to `deny` |

The folder where you start `lostra` is open for that window (unless it is `$HOME` or above). Use `/allow FOLDER` (append `always` to persist) or `/cd FOLDER` to adjust access.

### Notable commands

- `/settings [appearance|chats|cleanup|security|tools|web|rea|engines|mcp]` — jump straight to a Settings category (including transparency in `appearance`, native REA options in `rea`, and bulk/all session deletion in `cleanup`).
- `/rea [on|off|pack|hot-cold|full]` — toggle native REA reverse-engineering tools, pick a tool pack (`all`, `native`, `web`, `android`, `dotnet`, `firmware`, `files`, `evidence`), or switch between `hot-cold` and `full` catalogs.
- `/model [profile]` — switch model; persists across restarts and chat switches.
- `/prompt`, `/notes`, `/template` — edit chat/profile/shared prompts or `RULES.md` (inline or external editor), scratchpad notes, and reusable templates.
- `/personality [name|new|edit|import|export|delete|default|off]`, `/verbosity [low|medium|high]` — choose who answers, edit fields in the Studio (`Ctrl+P`), or import/export SillyTavern/RisuAI V1/V2/V3 Character Cards (`.png` / `.json`).
- `/skill <name> [message]`, `/skills` — send a skill's instructions with a message, or choose which skills the model may load by itself.
- `/extensions` — browse the store for bundles of skills, personalities, templates and themes ([how it works](docs/extension-store.md)).
- `/context` — inspect token usage across prompts, rules, tools, summaries, images, and messages.
- `/compare [profile]`, `/undo`, `/find [words]` — generate a sibling reply with another model, revert the last `write_file`/`edit_file` change, or search inside the chat.
- `/compact [on|off]`, `/summary` — manage or view history compaction.
- `/export <file>`, `/import <file>` — export/import chats (`.age` encrypted, or readable `.md`/`.json`).
- Type `@` in the message box to fuzzy-attach project files. `.lostra.md` and `AGENTS.md` in open folders are loaded as project rules automatically.

### CLI

- `lostra ask [-c] [-f FILE] [--think high|low|off] "prompt"` — one-shot query (reads stdin too; denies actions requiring approval when non-interactive).
- `lostra doctor`, `lostra bench [--tokens N]`, `lostra models list|pull|verify|rm [profile]`
- `lostra ext list|add|remove|pack [id or folder]`
- `lostra sessions`, `lostra export <id> <path> [--plain] [--branch]`, `lostra import <path>`
- `lostra config show|check|default`, `lostra passwd`, `lostra keyring`, `lostra reset [--keep-all-profiles] [-y]`, `lostra lock`, `lostra stop`

## Settings & files

Use `/settings` or `Ctrl+P` to edit every setting with inline explanations; theme and reduced-motion changes apply live. `lostra config default` prints all defaults with comments.

Files under `~/.config/lostra/`:

- `config.toml` — settings overrides (`[ui]`, `[session]`, `[security]`, `[tools]`, `[tools.permissions]`, `[skills]`, `[extensions]`, `[web]`, `[media]`, `[models]`, `[engines]`, `[rea]`, `[mcp.NAME]`).
- `profiles/NAME.toml` — model profiles created via `Ctrl+P` or by hand.
- `prompts/NAME.md` — reusable prompt templates.
- `personalities/NAME.toml` — saved personalities (`prompt` and `verbosity`).
- `skills/NAME/SKILL.md` — [Agent Skills](https://agentskills.io). Skills in `~/.agents/skills` and in `.agents/skills` of an open working folder are found too; the first of a name wins, in that order.
- `extensions/ID.toml` — which files an installed extension added.
- `themes/NAME.toml` — custom themes (Lostra roles or Base16 `base00`–`base0F`).
- `keymap.toml` — key overrides under `[global]`, `[transcript]`, and `[sidebar]`.
- `RULES.md` — standing instructions appended to the system prompt.

## Security & encryption

- **Sandboxing.** File tools stay within open folders, never follow symlinks outside them, and block `tools.deny` globs (`.env`, private keys). Shell commands run in `bubblewrap` with no network unless requested. Web tools block localhost and private LAN addresses.
- **Prompt-injection note.** `read_file` and `web_fetch` default to `allow`; set them to `ask` in `/settings tools` if your open folders contain sensitive data. Skills and project rules are instructions the model follows, so only open projects and add skills you trust. `yeet` mode disables sandboxing (though `sudo` is still blocked and `deny` rules still apply).
- **Encryption.** Chats are stored in SQLCipher and attachments in XChaCha20-Poly1305 under a random master key wrapped by a recovery code (Argon2id), your desktop keyring (for automatic 1-Enter setup and unlock), and an optional passphrase. Only `lostrad` holds the key in locked memory and auto-locks after `security.idle_lock_minutes` (default 30). Run `lostra doctor` to check for unencrypted swap.

## Licence

Apache-2.0. SearXNG and Firecrawl Local are AGPL-3.0 and run as separate programs.
