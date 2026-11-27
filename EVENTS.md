# `lostra` — NDJSON Event Bus & Replay Schema (`EVENTS.md`)

All runtime-to-UI communication and session persistence flow through an **append-only NDJSON event stream** of `Envelope` records (`SchemaVersion = 1`). Every event is committed to the session log and assigned a strictly monotonic sequence number (`seq`) **before** being fanned out to in-process bus subscribers or Unix socket clients.

---

## 1. Envelope Schema (`v = 1`)

In memory and in unencrypted mode, every line in `events.ndjson` is a single compact JSON object followed by `\n`:

```json
{
  "v": 1,
  "seq": 14,
  "id": "evt_1763802900123456_a1b2c3d4",
  "session_id": "ses_1763802899000000_0f1e2d3c",
  "turn_id": "trn_1763802900000000_11223344",
  "parent_id": "evt_1763802900100000_99887766",
  "ts": "2026-11-22T09:15:00.123456Z",
  "type": "thought_delta",
  "payload": {}
}
```

### On-Disk Encrypted Record Format (Default)

When `sessions.encryption.enabled` is `true` (default), `event.Store` encrypts each serialized JSON envelope line with **AES-256-GCM** (AAD `lostra:event:v1`) before writing to `events.ndjson` (`0600`):

```text
lostra:enc:v1:<base64(12-byte nonce || ciphertext || 16-byte tag)>
```

`event.ReplayWithCodec` transparently handles both `lostra:enc:v1:` lines and legacy plaintext JSON lines.

### Envelope Fields

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `v` | `int` | Yes | Schema version. Currently `1`. |
| `seq` | `uint64` | Yes | Strictly monotonic 1-based sequence number assigned by the commit store/bus. |
| `id` | `string` | Yes | Unique event ID (`evt_...`). |
| `session_id` | `string` | Yes | Owning session identifier (`ses_...`). |
| `turn_id` | `string` | No | Turn identifier (`trn_...`) grouping a user prompt and resulting model/tool loop. |
| `parent_id` | `string` | No | Optional causal parent event ID (e.g., `tool_call` ID for a `tool_result`). |
| `ts` | `string` | Yes | RFC3339Nano UTC timestamp assigned at commit time if unset. |
| `type` | `string` | Yes | Canonical event type discriminator (Section 2). |
| `payload` | `object` | Yes | Type-specific JSON payload object. |

---

## 2. Canonical Event Types & Payloads

### 2.1 Session Lifecycle

* **`session_started`**
  ```json
  {"cwd":"/path/to/workspace","role":"build","provider":"local","model":"local-model","effort":"medium","headless":false,"resumed":false}
  ```
* **`session_titled`**
  ```json
  {"title":"Fix Full Context Stall on UnbiasedStrata","source":"refined"}
  ```
  *Allowed `source` values:* `auto`, `refined`, `user` (from `/rename`).
* **`session_forked`**
  ```json
  {"parent_session_id":"ses_old","forked_at_seq":42,"checkpoint_id":"chk_01J"}
  ```
* **`session_ended`**
  ```json
  {"reason":"exit","total_turns":4}
  ```
  *Common reasons:* `exit`, `new_session` (emitted on `/new` before `Bus.SwapStore`), `switched` (emitted on live `SwitchSession`).

### 2.2 Conversation, Queueing, Streaming & Engine Telemetry

* **`user_msg`**
  ```json
  {"text":"Refactor bus.go","role":"build","pinned_files":["internal/bus/bus.go"]}
  ```
* **`prompt_queued`**
  ```json
  {"queue_id":"que_1","text":"Run go test -race next","steered":false}
  ```
* **`prompt_steered`**
  ```json
  {"queue_id":"que_2","text":"Stop and check SPEC.md first","interrupted_turn_id":"trn_1"}
  ```
* **`thought_delta`**
  ```json
  {"block_id":"thk_1","delta":"Checking lock ordering in Bus.Publish..."}
  ```
* **`thought_done`**
  ```json
  {"block_id":"thk_1","duration_ms":1420,"token_count":118}
  ```
* **`text_delta`**
  ```json
  {"block_id":"txt_1","delta":"I updated `Bus.Publish` to commit before fan-out."}
  ```
* **`turn_done`**
  ```json
  {"finish_reason":"stop","duration_ms":2340}
  ```
  *Allowed `finish_reason` values:* `stop`, `tool_calls` (intermediate handoff to tool execution; `SessionState.Apply` keeps `Streaming = true`), `cancelled` (clears `Streaming`, `PendingPermission`, `PendingDiff`, `QueuedPrompts`, and marks unfinished turn items `Done = true`), `error`.
* **`telemetry`**
  ```json
  {"ttft_ms":184,"tokens_per_sec":78.4,"prompt_tokens_per_sec":640.2,"prompt_tokens":3420,"completion_tokens":412,"cached_tokens":2800,"draft_offered":120,"draft_accepted":92,"prefill_processed":3420,"prefill_total":3420,"vram_free_mib":14200,"context_window":65536,"context_percent":5.8,"provider":"local","model":"local-model"}
  ```
* **`engine_status`**
  ```json
  {"state":"online","endpoint":"http://127.0.0.1:8080/v1","model":"local-model","max_context":65536,"vram_free_mib":14200,"vram_total_mib":24576,"vram_reserve_mib":1024,"ram_avail_mib":49152,"adjustments":[],"message":"model=local-model ctx=65536 busy=false"}
  ```
  *Allowed states:* `online`, `loading`, `busy`, `offline`, `warning`.

### 2.3 Tools & Scoped Permissions

* **`tool_call`**
  ```json
  {"call_id":"call_1","name":"read","args":{"path":"internal/bus/bus.go"},"read_only":true}
  ```
* **`permission_request`**
  ```json
  {"request_id":"prm_1","call_id":"call_2","tool":"bash","command":"git push origin main","reason":"Confirm remote git push"}
  ```
* **`permission_decision`**
  ```json
  {"request_id":"prm_1","call_id":"call_2","decision":"allow_always","rule_pattern":"git push*"}
  ```
  *Allowed decisions:* `allow_once`, `allow_always`, `deny`.
* **`tool_output_delta`**
  ```json
  {"call_id":"call_2","stream":"stdout","delta":"=== RUN   TestBusRoundTrip\n"}
  ```
* **`tool_result`**
  ```json
  {"call_id":"call_1","name":"read","ok":true,"summary":"Read internal/bus/bus.go (180 lines)","output":"1:a3f| package bus...","duration_ms":4,"truncated":false}
  ```

### 2.4 Inline Diffs & Shadow Checkpoints

* **`file_diff`**
  ```json
  {"diff_id":"dif_1","path":"internal/bus/bus.go","unified":"@@ -10,3 +10,4 @@...","hunks":1,"additions":4,"deletions":1,"status":"pending"}
  ```
* **`diff_decision`**
  ```json
  {"diff_id":"dif_1","path":"internal/bus/bus.go","decision":"accepted","accepted_hunks":[0],"rejected_hunks":[]}
  ```
  *Allowed decisions:* `accepted`, `rejected`, `partial`.
* **`checkpoint`**
  ```json
  {"checkpoint_id":"chk_1","parent_checkpoint_id":"","event_seq":19,"batch_label":"edit internal/bus/bus.go","files":["internal/bus/bus.go"]}
  ```
* **`checkpoint_restored`**
  ```json
  {"checkpoint_id":"chk_1","restored_files":["internal/bus/bus.go"],"removed_files":[]}
  ```

### 2.5 Roles, Models, Context Pills & Compaction

* **`role_switch`**
  ```json
  {"from_role":"plan","to_role":"build","provider":"local","model":"local-model","effort":"medium","read_only":false}
  ```
* **`model_switch`**
  ```json
  {"role":"build","from_provider":"local","from_model":"local-model","from_effort":"medium","to_provider":"local-strata","to_model":"local-model","to_effort":"high"}
  ```
* **`context_pill_updated`**
  ```json
  {"action":"upsert","pill":{"id":"pill_agents","kind":"rule","label":"AGENTS.md","path":"AGENTS.md","tokens":640,"pinned":true}}
  ```
  *Allowed actions:* `upsert`, `remove`, `refresh`. *Allowed kinds:* `rule`, `file`, `skill`, `profile`, `handoff`.
* **`compaction`**
  ```json
  {"compaction_id":"cmp_1","summary":"<session_handoff>...</session_handoff>","dropped_before_seq":45,"kept_turns":2,"tokens_before":28400,"tokens_after":6100}
  ```

### 2.6 Background Sub-Agents, LSP Diagnostics & Errors

* **`subagent_started`**
  ```json
  {"agent_id":"sub_1","role":"explore","task":"Find all references to Store.Append"}
  ```
* **`subagent_progress`**
  ```json
  {"agent_id":"sub_1","status":"searching","detail":"rg Store.Append internal/","completed_steps":2,"total_steps":6}
  ```
* **`subagent_done`**
  ```json
  {"agent_id":"sub_1","ok":true,"summary":"Found 6 call sites across 3 packages","duration_ms":910}
  ```
* **`lsp_diagnostics`**
  ```json
  {"path":"internal/bus/bus.go","server":"gopls","errors":0,"warnings":1,"diagnostics":[{"line":42,"col":8,"severity":"warning","message":"unused variable"}]}
  ```
* **`error`**
  ```json
  {"code":"stream_error","message":"llm: stream stalled (no engine data or keepalive for 3m0s)","fatal":false}
  ```

---

## 3. Ordering, Backpressure & Deterministic Replay Contract

1. **Commit-Before-Broadcast:** `Bus.Publish` serializes commits through `Store.Append` (assigning `seq`, `id`, `ts`, `v=1`) *before* dispatching to subscribers. All subscribers observe identical `seq` order, and on-disk NDJSON matches delivered events 1:1.
2. **Large Payload Safety:** Readers and replay loops MUST use `bufio.Reader` (arbitrary line length) rather than fixed-buffer `bufio.Scanner` (64 KB default limit) so large `file_diff` and `tool_result` records never fail to parse.
3. **Pure Reducer (`state.SessionState.Apply`):** Replaying any valid `events.ndjson` file from `seq = 1` through `seq = N` via `SessionState.Apply(env)` MUST produce the exact same `SessionState` as live execution.
4. **Slow Consumer Policy:**
   * Default bus subscribers use bounded channels (`buffer = 4096`) and wait for delivery unless the publish context cancels or the subscription closes, ensuring zero silent event loss for UI state reducers.
   * Telemetry/observer subscribers may opt into `NonBlocking()` mode, incrementing an atomic `Dropped()` counter rather than blocking the runtime loop.
