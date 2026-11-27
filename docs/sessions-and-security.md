# Sessions, Encryption & Safety

---

## 1. On-Disk Storage Layout

Inside each workspace `<cwd>/.lostra/`:

```text
.lostra/
├── config.yaml                  # Optional project-local configuration
├── clipboard/                   # Pasted/captured clipboard images (encrypted blobs, 0700/0600)
│   └── clip-<unix_nano>.png
└── sessions/
    ├── index.json               # Encrypted session summary cache (LOSTRAENC1, 0600)
    └── <session_id>/            # Sortable UTC ID ses_YYYYMMDD_HHMMSS_<hex> (0700)
        ├── events.ndjson        # Append-only encrypted NDJSON event log (lostra:enc:v1:, 0600)
        ├── meta.json            # Encrypted session metadata sidecar: title, slug, stats (LOSTRAENC1, 0600)
        └── checkpoints/         # Shadow workspace snapshots for /undo & /fork
            ├── blobs/<sha256>
            └── <checkpoint_id>.json
```

---

## 2. At-Rest Session & Clipboard Encryption (`internal/sessioncrypto`)

Encryption is **enabled by default** (`sessions.encryption.enabled: true`) using Go standard-library **AES-256-GCM**:

### Key Management (Linux)
1. If `LOSTRA_SESSION_KEY` is set, the key is parsed directly (64-char hex, base64, raw 32 bytes) or derived from an arbitrary passphrase via SHA-256 (`lostra-session-key-v1:<passphrase>`).
2. Otherwise `lostra` resolves the key file path from `LOSTRA_SESSION_KEY_FILE`, `sessions.encryption.key_file`, or the default **`~/.config/lostra/session.key`** (`$XDG_CONFIG_HOME/lostra/session.key`).
3. On first write or migration, if the key file does not exist, a 256-bit random key is generated with `crypto/rand` and created atomically (`O_CREATE|O_EXCL`, mode **`0600`** inside a **`0700`** directory). No D-Bus or desktop keyring daemon is required, so it works identically over SSH, headless runs, containers, X11, and Wayland.

### Ciphertext Formats & Domain Separation
- **Event log lines (`events.ndjson`):**
  ```text
  lostra:enc:v1:<base64(12-byte nonce || AES-GCM ciphertext || 16-byte tag)>
  ```
  Authenticated with AAD `lostra:event:v1` so every `Store.Append` remains $O(1)$, append-only, and line-streamable.
- **Binary blobs (`index.json`, `meta.json`, `.lostra/clipboard/*`):**
  ```text
  LOSTRAENC1\x00\x01 || 12-byte nonce || AES-GCM ciphertext || 16-byte tag
  ```
  Authenticated with domain-separated AADs (`lostra:index:v1` for `index.json`, `lostra:meta:v1` for per-session `meta.json`, and `lostra:clipboard:v1` for clipboard images).
- **Backward Compatibility:** Readers accept mixed legacy plaintext and encrypted lines/blobs transparently when the key is loaded; regular unencrypted workspace images remain readable by `LoadStagedImageWithCodec` and `view_image`.

### Migrating Existing Plaintext Data
Run the idempotent in-place migration command (never prints prompt text):

```bash
# Encrypt ./.lostra/{sessions,clipboard}
./bin/lostra --encrypt-sessions

# Encrypt a specific .lostra directory
./bin/lostra --encrypt-sessions --encrypt-dir /path/to/workspace/.lostra
```

> Back up `~/.config/lostra/session.key` if you want to preserve access to encrypted sessions across machine wipes or reinstalls.

---

## 3. Session Lifecycle, Checkpoints & Terminal Safety

### Smart Session Naming & Metadata (`meta.json`)
- **Sortable IDs:** New sessions use UTC timestamped IDs (`ses_YYYYMMDD_HHMMSS_<8-hex>`).
- **Zero-GPU Multi-Turn Name Generator (`internal/sessions/namer.go`):**
  - On Turn 1 submission, `Runtime` deterministically distills a concise title (`<= 48` runes) from the opening prompt—stripping `<pinned_file>` / `<session_handoff>` XML blocks and fenced code, shortening GitHub/HuggingFace URLs and `@paths`, removing conversational filler, and preserving technical casing (`VRAM`, `UnbiasedStrata`, `NInfer`, filenames, quant tags).
  - Across Turns 1–3, vague or generic openings (e.g., `"help please"`, `"check upstream"`) are automatically refined into a `session_titled` (`source: "refined"`) headline using the subsequent clarifying messages without touching the local GPU.
  - **`/rename <title>` (or `/title <title>`):** Sets a custom user title (`source: "user"`) that is never overwritten by auto-refinement and persists in both `events.ndjson` (`session_titled`) and encrypted `meta.json`.
- **Fast Index & Empty Pruning:** Each turn updates `meta.json` (`title`, `slug`, role/model, turn/tool/checkpoint counts, preview lines) so `SessionIndexer` can refresh unchanged sessions without replaying full transcripts, while automatically backfilling smart titles for legacy sessions. Newly started `0`-turn sessions are automatically pruned on exit, `/new`, or switching sessions so `.lostra/sessions/` stays clean.

### Starting, Switching & Resuming Sessions
- **`/new`:** Clears runtime history, tool allow-list, and context pills; emits `session_ended` (`reason: "new_session"`) or prunes if the outgoing session had 0 turns; swaps `Bus` to a fresh `events.ndjson` in the **same active working directory (`CWD`)**; and keeps the running engine and encryption key active.
- **`/sessions` (`Ctrl+R`):** Searches encrypted/cached summaries (`SessionIndexer` boosted on title/slug matches), previews formatted transcripts with `PgUp`/`PgDn` scrolling, switches live via `Runtime.SwitchSession` (restoring history, active `@skills`, and `<session_handoff>` pills and continuing persistence onto the loaded log), toggles hidden empty sessions (`Ctrl+E`), and deletes stale sessions (`Ctrl+D` × 2).
- **`-c` / `--continue` & `--session <id|slug|title>`:** `-c` prefers the most recent non-empty session; `--session` matches exact IDs or searches indexed session IDs/slugs/titles, restoring conversation history, `<session_handoff>`, and activated `@skill` pills.
- **`--replay <path>` (`--replay-json`):** Deterministically replays `events.ndjson` into `state.SessionState`.

### Shadow Checkpoints (`/undo`, `/fork`)
- Before any mutating tool batch (`edit`, `write`), `checkpoint.Manager` snapshots pre-mutation bytes and file modes into content-addressed `blobs/<sha256>` without ever running `git add` or touching `.git/index`.
- `/undo` restores the latest checkpoint batch and removes newly created files (`existed: false`).
- `/fork [seq]` clones events up to `seq` and matching checkpoints into a sibling session directory (preserving encryption).

### Scoped Permissions & Terminal Guard
- **Permissions (`internal/config`, `internal/tools`):** Rules match `(tool, pattern, workspace_only)` with `allow` / `ask` / `deny`. Interactive `ask` prompts support `allow_once`, `allow_always` (cached per session), or `deny`; `YEET` mode (`Tab`) and `--headless` auto-approve.
- **Terminal Guard (`internal/termguard`):** Guarantees `termios` raw mode, alt-screen (`1049`), SGR mouse (`1002`/`1006`), bracketed paste (`2004`), and focus reporting (`1004`) are unconditionally restored on exit, `SIGINT`/`SIGTERM`, or panic.
