# Lostra

An encrypted terminal chat for local LLMs on Arch Linux. It runs the model on your own GPU, searches and reads the web
without API keys, works with files through a sandbox, and keeps every chat encrypted on disk.

Version 2 is a rewrite in Rust. The Go version (a coding agent for Basalt) is in the history up to `a9f0852`.
Version 2 does not read its sessions or settings.

## Install

```sh
cd packaging/aur/lostra && makepkg -si     # the chat itself
```

The other folders in `packaging/aur/` are optional, one package each:

| Package | Brings |
| --- | --- |
| `lostra-ninfer-cuda` | NInfer-all 2026-12-18.13, the engine of the default profile |
| `lostra-llama-cuda` | llama-server, for GGUF models |
| `lostra-unbiasedstrata` | UnbiasedStrata |
| `lostra-search` | SearXNG on 127.0.0.1:8888 |
| `lostra-firecrawl` | Firecrawl Local on 127.0.0.1:3002 |
| `lostra-meta` | All of the above |

Lostra uses the engines from these packages first and looks in `$PATH` if they are not installed. The engine packages are
built for the RTX 30 series (compute capability 86).

## First run

```sh
lostra setup                       # or: lostra setup --models /folder/with/the/model/files
systemctl --user enable --now lostra-searxng lostra-firecrawl   # if you installed them
lostra
```

Setup looks at your GPU and RAM, decides where the model's parts go, downloads what is missing with checksums, and creates
the vault. It prints a recovery code once. Without the passphrase and that code, your chats cannot be recovered.

The default model is WaveCut's NInfer-all pack of DealignAI's Qwen4-35B-A3B. It has no refusals, and its licence covers
personal and internal use only: do not serve it to other people. It needs a 24 GB GPU and about 18 GiB of free RAM for its
experts; 48 GB of RAM also fits the Q8_0 n-gram table.

## Use

`F1` lists every key and `Ctrl+K` finds every command. The basics:

| Key | Does |
| --- | --- |
| `Enter`, `Alt+Enter` | Send, new line |
| `Ctrl+V`, `Ctrl+O`, `/screenshot` | Attach an image, text or file (PDF and video too) |
| `Tab` | Move between the input, the transcript and the chat list |
| `e`, `r`, `[`, `]`, `B` | Edit, regenerate, switch versions, show the tree |
| `y`, or a number then `y` | Copy the message, or that code block |
| `Ctrl+C` | Stop the reply |
| `Ctrl+L` twice | Lock |

From scripts: `lostra ask "question"`, `lostra ask -c "follow-up"`, `lostra ask -f photo.png "what is this"`. Calls that
need permission are refused when there is no terminal to ask in.

Also: `lostra doctor`, `lostra bench`, `lostra models list|pull|verify|rm`, `lostra sessions`, `lostra export`,
`lostra import`, `lostra config show|check|default`, `lostra passwd`, `lostra keyring`, `lostra lock`, `lostra stop`.

## Settings

`lostra config default` prints every setting with comments. Put the ones you change in `~/.config/lostra/config.toml`.

- `profiles/NAME.toml` adds a model or overrides a built-in profile (`qwen4-dealign`, `qwen4-dealign-llama`, `qwen36-strata`).
- `themes/NAME.toml` adds a theme, with Lostra's named colors or a Base16 scheme (`base00` to `base0F`).
- `keymap.toml` remaps keys by action name under `[global]`, `[transcript]` and `[sidebar]`.
- `RULES.md` is added to the system prompt.
- `[mcp.NAME]` starts an MCP server over stdio and offers its tools to the model.

## Safety

The model will try whatever it is asked, so the limits are in Lostra:

- File tools stay inside `tools.roots`, never follow links out of them, and refuse names in `tools.deny` (`.env`, keys).
- Writing, editing and shell commands ask first and show the exact change or command.
- Shell commands run in bubblewrap. They see only the roots and have no network unless the request says so.
- Web tools refuse addresses on your machine and local network.

Reading files and fetching pages are allowed without asking. A web page with hidden instructions could therefore make the
model send text from your roots to another site. Set `read_file` or `web_fetch` to `"ask"` if your roots hold anything private.

## Encryption

A random master key encrypts the database (SQLCipher) and each media file (XChaCha20-Poly1305). The key is stored only
wrapped, by your passphrase and recovery code through Argon2id, and by the desktop keyring if you choose that. Only `lostrad`
holds it, in locked memory, and drops it after 30 idle minutes.

This protects a stolen disk, backups and other users on the machine. It does not protect against root or malware while
Lostra is unlocked, or hide what the terminal and clipboard show. `lostra doctor` warns about unencrypted swap.

## How it fits together

`lostra` draws and sends requests over a Unix socket. `lostrad` holds the keys, writes the store, runs the tools and starts
the engine, so a long reply continues after the terminal closes.

| File | Job |
| --- | --- |
| `daemon.rs` | Requests, turns, approvals, compaction |
| `context.rs` | What the model sees |
| `engine.rs` | Starting engines, streaming replies |
| `store.rs`, `vault.rs` | Encrypted storage |
| `tools.rs`, `web.rs`, `media.rs`, `mcp.rs` | Tools and attachments |
| `tui/` | The interface |

`cargo test` runs everything against a scripted engine; it needs no GPU and no model.

Licence: Apache-2.0. SearXNG and Firecrawl Local are AGPL-3.0 and run as separate programs.
