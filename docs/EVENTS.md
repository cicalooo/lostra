# Events

Every line of `events.ndjson` is an envelope:

```json
{"v":1,"seq":12,"session":"ses_…","turn":"t3","ts":"…","type":"tool_result","payload":{…}}
```

With encryption on, lines are `enc1:<base64 AES-256-GCM>`. A torn last line is
ignored on read.

## Persisted

| type | payload |
|---|---|
| session_started | workspace, engine, model, role, effort, parent_id, fork_seq |
| turn_started | — |
| user_message | text, display, attachments[] (media stored by sha in the session dir) |
| assistant_message | text, reasoning, tool_calls, finish, usage, timings, ttft_ms, partial |
| tool_result | call_id, name, args, output, is_error, diff, paths, media, meta, ms |
| turn_done | status: ok · cancelled · error · limit · loop; error; steps |
| compacted | summary, through_seq, method (llm · handoff), tokens_before/after |
| pruned | through_seq, outputs, tokens_before/after: tool outputs and file contents up to through_seq stubbed, reasoning dropped |
| checkpointed | ref, at_seq, reason |
| undone | to_seq, ref, prompt, restored |
| setting_changed | key (role · effort · …), value |
| title_set | title |
| pills_changed | pills[] |
| notice | level, text |

## Ephemeral (bus only)

`delta` (kind content|reasoning, coalesced), `tool_started`, `tool_output`,
`prompt_progress`, `engine_status`, `telemetry`, `approval_request`,
`approval_cleared`, `queue_changed`, `session_switched`.

`lostra --headless --json` streams both kinds as NDJSON.
`lostra --replay <id> --replay-mode messages` prints the exact message list
the model would receive next.
