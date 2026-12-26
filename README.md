# Lostra

An encrypted terminal chat for local LLMs on Arch Linux, written in Rust. It runs the model on your own GPU, searches and
reads the web without API keys, works with files through a sandbox, and keeps every chat encrypted on disk.

- **Four engines.** Lostra starts, watches and unloads [NInfer-all](https://github.com/iamwavecut/ninfer-all),
  [llama.cpp](https://github.com/ggml-org/llama.cpp), [UnbiasedStrata](https://github.com/robertkarl/UnbiasedStrata) or
  [Basalt](https://github.com/jesdga95/basalt). Closing the last window frees the memory.
- **Three modes.** Ask before every change, plan without changing anything, or full access.
- **A chat you can read.** Thinking and tool calls sit in cards that fold, apart from the answer. Select text with the
  mouse to copy it, and edit, regenerate or branch any message.
- **Profiles in the app.** Pick model files, context, sampling and system prompt with `Ctrl+P`.
- **Files and the web.** Images, PDFs, video, search, page reading, shell commands and MCP servers.
- **Long chats.** Older turns are summarised for the model when the context fills up. You keep all of them.
- **Six themes**, and your own from a few colors or a Base16 scheme.

## What you need

- Arch Linux on x86_64. Other distributions are untested.
- An NVIDIA GPU. The default model needs 24 GB of VRAM and about 18 GiB of free RAM; smaller models need less.
- At least one engine, from the packages below or already in your `$PATH`.

## Install

```sh
git clone https://github.com/cicalooo/lostra
cd lostra/packaging/aur/lostra
makepkg -si
```

The other folders in `packaging/aur/` are optional and build the same way. They are not in the AUR.

| Package | Brings |
| --- | --- |
| `lostra-ninfer-cuda` | NInfer-all 2026-12-18.13, the engine of the default profile |
| `lostra-llama-cuda` | llama-server, for GGUF models |
| `lostra-unbiasedstrata` | UnbiasedStrata |
| `lostra-search` | SearXNG on 127.0.0.1:8888 |
| `lostra-firecrawl` | Firecrawl Local on 127.0.0.1:3002 |
| `lostra-meta` | Nothing itself: it depends on all of the above, so build it last |

Lostra uses the engines from these packages first and looks in `$PATH` if they are not installed. The engine packages are
built for the RTX 30 series: for another card, change `86` in their `PKGBUILD` to its compute capability. Basalt has no
package here and is used from `$PATH`. It has only been tested in its scripted mode, not yet with a real model.

To build without a package, run `cargo build --release` and put `lostra` and `lostrad` from `target/release` in your
`$PATH`. You also need `bubblewrap` for the shell tool.

## First run

```sh
lostra setup                       # or: lostra setup --models /folder/with/the/model/files
systemctl --user enable --now lostra-searxng lostra-firecrawl   # if you installed them
lostra
```

Setup looks at your GPU and RAM, decides where the model's parts go, downloads what is missing with checksums, and creates
the vault. It prints a recovery code once. Without the passphrase and that code, your chats cannot be recovered.

The default model is WaveCut's NInfer-all pack of DealignAI's Qwen4-35B-A3B. It has no refusals, and its licence covers
personal and internal use only: do not serve it to other people. With 48 GB of RAM its Q8_0 n-gram table fits too.

## Use

`F1` lists every key. Type `/` to see every command with an explanation, or press `Ctrl+K` to search them. The basics:

| Key | Does |
| --- | --- |
| `Enter`, `Alt+Enter` | Send, new line |
| `Esc` | Stop the reply |
| `Shift+Tab` | Switch between default, plan and yeet mode |
| `Ctrl+P` | Edit profiles: model files, context, sampling, prompts |
| `Ctrl+V` or `Ctrl+Shift+V`, `Ctrl+O`, `/screenshot` | Attach an image, text or file (PDF and video too) |
| Drag with the mouse | Select and copy text. Double-click takes a word, triple-click a line |
| `Ctrl+Shift+C` | Copy what is selected |
| Click, or `t` while reading | Open or close thinking and tool calls |
| `Tab` | Move between the message box, the chat and the chat list |
| `e`, `r`, `[`, `]`, `B` | While reading: edit, regenerate, switch versions, show the tree |
| `y`, or a number then `y` | While reading: copy the message, or that code block |
| `Ctrl+C` | Close Lostra and unload the model |
| `Ctrl+Q` | Close the window, keep the model and a running reply |
| `Ctrl+L` twice | Lock |

Closing the terminal unloads the model too. With several windows open, the last one to close does it. Some terminals send
`Ctrl+Shift+C` as `Ctrl+C`; in those, `Ctrl+C` copies while text is selected.

### Modes

| Mode | Start with | The model can |
| --- | --- | --- |
| default | `lostra` | Use its open folders, and ask before it changes anything or reaches outside them |
| plan | `lostra plan`, `Shift+Tab` | Read, search and run read-only commands. It ends with a plan; `/go` carries it out |
| yeet | `lostra yeet`, `/yeet`, `Shift+Tab` | Do anything you can do, without a sandbox and without asking |

The mode belongs to the window, so a new window is always in default mode. In plan mode an MCP tool always asks, because
Lostra cannot know what it changes.

The folder you start Lostra in is open to the tools, unless it is your home folder or above it. When the model needs
another folder, a card asks: `y` allows it once, `a` opens the folder for this chat. `/allow FOLDER` opens one beforehand,
`/allow FOLDER always` adds it for every chat, and `/cd FOLDER` moves the window there.

From scripts: `lostra ask "question"`, `lostra ask -c "follow-up"`, `lostra ask -f photo.png "what is this"`. Calls that
need permission are refused when there is no terminal to ask in.

Also: `lostra doctor`, `lostra bench`, `lostra models list|pull|verify|rm`, `lostra sessions`, `lostra export`,
`lostra import`, `lostra config show|check|default`, `lostra passwd`, `lostra keyring`, `lostra lock`, `lostra stop`.

## Settings

`lostra config default` prints every setting with comments. Put the ones you change in `~/.config/lostra/config.toml`.

- `Ctrl+P` edits profiles and the shared settings, and explains each one. The files below are what it writes.
- `profiles/NAME.toml` adds a model or overrides a built-in profile (`qwen4-dealign`, `qwen4-dealign-llama`, `qwen36-strata`).
- `themes/NAME.toml` adds a theme, with Lostra's named colors or a Base16 scheme (`base00` to `base0F`).
- `keymap.toml` remaps keys by action name under `[global]`, `[transcript]` and `[sidebar]`.
- `system_prompt` or `system_prompt_file`, in a profile or under `[session]`, replaces the system prompt. A profile wins over
  the shared one, and a file over a text.
- `RULES.md` is added to the system prompt.
- `[mcp.NAME]` starts an MCP server over stdio and offers its tools to the model.

## Safety

The model will try whatever it is asked, so the limits are in Lostra:

- File tools stay inside the open folders (`tools.roots`, the folder you started in, and those you allowed), never follow
  links out of them, and refuse names in `tools.deny` (`.env`, keys).
- Writing, editing and shell commands ask first and show the exact change or command.
- Shell commands run in bubblewrap. They see only the open folders and have no network unless the request says so.
- Yeet mode drops all of the above except tools you set to `"deny"`. It never becomes root: `sudo` does not work in it.
- Web tools refuse addresses on your machine and local network.

Reading files and fetching pages are allowed without asking. A web page with hidden instructions could therefore make the
model send text from your roots to another site. Set `read_file` or `web_fetch` to `"ask"` if your roots hold anything private.

## Encryption

A random master key encrypts the database (SQLCipher) and each media file (XChaCha20-Poly1305). The key is stored only
wrapped, by your passphrase and recovery code through Argon2id, and by the desktop keyring if you choose that. Only `lostrad`
holds it, in locked memory, and drops it after 30 idle minutes.

This protects a stolen disk, backups and other users on the machine. It does not protect against root or malware while
Lostra is unlocked, or hide what the terminal and clipboard show. `lostra doctor` warns about unencrypted swap.

## Development

`lostra` draws and sends requests over a Unix socket. `lostrad` holds the keys, writes the store, runs the tools and starts
the engine, so a long reply continues after `Ctrl+Q`.

| File | Job |
| --- | --- |
| `daemon.rs` | Requests, turns, approvals, compaction |
| `context.rs` | What the model sees |
| `engine.rs` | Starting engines, streaming replies |
| `store.rs`, `vault.rs` | Encrypted storage |
| `tools.rs`, `web.rs`, `media.rs`, `mcp.rs` | Tools and attachments |
| `tui/` | The interface |

`cargo test` runs everything against a scripted engine; it needs no GPU and no model. What it cannot cover is in
[docs/testing-checklist.md](docs/testing-checklist.md).

## Licence

Apache-2.0. SearXNG and Firecrawl Local are AGPL-3.0 and run as separate programs.

## Previous version

Lostra 1 was a coding agent for Basalt, written in Go. Version 2 does not read its sessions or settings.
