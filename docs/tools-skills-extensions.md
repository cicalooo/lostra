# Tools, Skills & Extensions

---

## 1. Built-In Tool Catalog (`internal/tools`)

| Tool | Read-Only | Purpose & Built-In Safeguards |
| :--- | :---: | :--- |
| `read` | Yes | Reads workspace files with 1-indexed `line_no:hash\|` anchors (`hashline`). Skips files `> 8 MiB` and binary files; caps single reads at `48 KiB`. Delegates image extensions to `view_image`. |
| `glob` | Yes | `.gitignore`-aware workspace path globbing (supports `**`, capped at `200` results). |
| `rg` | Yes | Streams `ripgrep` (`--max-columns 400 --max-filesize 2M`, `30s` timeout) with pure-Go regexp fallback. Clips lines at `600` bytes and stops at `max_results` (default `100`) or `32 KiB`. |
| `ast_search` | Yes | Structural Go AST search (`func`, `method`, `struct`, `interface`, `type`, `call`) or `sg` (`ast-grep`) `pattern` search (`30s` timeout, `32 KiB` cap). |
| `edit` | No | Hash-anchored atomic edits (`replace`, `insert_after`, `delete`) validating `SHA-256` 12-bit line hashes before writing; triggers post-edit LSP diagnostics and shadow checkpoints. |
| `write` | No | Atomic file creation/overwrite (`0o644`) within workspace with inline diff review, checkpointing, and post-edit LSP diagnostics. |
| `bash` | No | Scoped shell execution (`bash -lc`) streaming `stdout`/`stderr` via `tool_output_delta`, bounded to `64 KiB` and `timeout_ms` (default `30s`). |
| `explore` | Yes | Spawns an asynchronous read-only `Explore` sub-agent (`defaultMaxSubagentSteps = 16` with loop guard) rendered in docked strips without flooding the main transcript. |
| `view_image` | Yes | Attaches `png`/`jpg`/`webp`/`gif`/`bmp` files (`<= 16 MiB`) or `"clipboard"` as base64 multimodal attachments; transparently decrypts encrypted `.lostra/clipboard/` images. |
| `web_fetch` | Yes | Fetches HTTP/HTTPS URLs as clean Markdown (`<= 32,000` chars) via the zero-cost web pipeline. |
| `web_search` | Yes | Runs zero-key DuckDuckGo HTML web search (`1..10` results). |

> Tool outputs appended into model conversation history are additionally bounded at `24 KiB` (`capToolOutputForHistory`) to keep long multi-step sessions within local context windows.

---

## 2. Hash-Anchored Edits (`internal/hashline`)

To eliminate line-number drift:
1. `read` formats lines as `<line_no>:<3-hex-hash>| <content>` where the hash is the top 12 bits of `SHA-256(line_without_eol)`.
2. `edit` accepts `start_anchor` (and optional `end_anchor` like `"42:a3f"`) with operations `replace`, `insert_after`, or `delete`.
3. If disk contents changed or an anchor is stale, `edit` aborts atomically before writing and returns a `HashMismatchError` showing expected vs. actual hashes and freshly anchored `±3`-line context.

---

## 3. Persistent `@skill` System (`internal/skills`)

* **Discovery Precedence (lowest to highest):**
  1. Embedded built-in **`@skill-creator`**
  2. User-global: `~/.config/opencode/skills/<name>/SKILL.md`, `~/.lostra/skills/<name>/SKILL.md`, `~/.config/lostra/skills/<name>/SKILL.md`
  3. Workspace-local: `<cwd>/skills/<name>/SKILL.md`, `<cwd>/.agents/skills/<name>/SKILL.md`, `<cwd>/.lostra/skills/<name>/SKILL.md`
* **Format:** Markdown with YAML frontmatter (`name`, `description`) plus optional `scripts/`, `references/`, and `assets/` directories.
* **Persistence:** Typing `@<skill-name>` in a prompt (with fuzzy completion) or `/skills @<name>` pins the skill as a context pill (`★ @<name>`), surviving subsequent turns and `/compact` until dropped via `Ctrl+P` → `d` or `/skills drop <name>`.

---

## 4. Zero-Cost Web Access (`internal/web`)

`web_fetch` and `web_search` require no paid API keys (`free_only: true`):
1. **Firecrawl Local (optional):** If `web.firecrawl_url` (or `LOSTRA_FIRECRAWL_URL`) is reachable, tries self-hosted `/v1/scrape` (with optional `LOSTRA_FIRECRAWL_TOKEN` / `~/.config/lostra/firecrawl.env`). Configure interactively via `/firecrawl set <url> [token]`.
2. **Direct Markdown Negotiation:** Requests `Accept: text/markdown, text/plain` directly from the origin.
3. **Local HTML-to-Markdown Extractor:** Pure-Go extractor stripping scripts/styles/nav/footer boilerplate.
4. **Keyless Fallback (`r.jina.ai`):** Used automatically if local extraction yields empty content or JS-shell boilerplate.
5. **Search (`web_search`):** Keyless DuckDuckGo HTML endpoint (`https://html.duckduckgo.com/html/`).

---

## 5. LSP Diagnostics & MCP Bridge

* **LSP (`internal/lsp`):** Lazily starts configured language servers (`lsp.servers.<name>`) by file extension, sends `textDocument/didOpen`/`didChange`, waits up to `diagnostic_wait_ms` (`400ms`), publishes `lsp_diagnostics` events, and appends compiler/linter feedback directly to `edit`/`write` tool results.
* **MCP (`internal/mcp`):** Connects enabled `stdio` or `http` (`SSE`) MCP servers on runtime startup (`mcp.servers.<name>`), discovers tools via `tools/list`, and registers each as `mcp:<server>:<tool>` in `tools.Registry` with full permission gating.
