# Architecture

```
cmd/lostra ─ flags ─► app.Setup ─► app.Boot ─► tui.Run | app.Headless | app.Replay
                          │
   engine.Supervisor ◄────┤ (probe → attach | pack check → launch → wait loaded)
   basalt.Client          │
                          ▼
            agent.Agent ──emit──► bus.Bus ──► event.Store (persisted types only)
               ▲   │                 └──────► subscribers (TUI, headless): coalescing, never block
   commands ───┘   ├─ history.Project(events) → []basalt.Message
   tui.Model ──────┤  tools.Registry  (read edit write bash glob grep explore skill
                   │                   view_media web_* ast_search mcp__*)
                   ├─ gate.Gate       (deny > ask/review > allow > session grants > read-only > default)
                   ├─ checkpoint.Shadow (shadow git per workspace, ref per session)
                   └─ compact          (LLM summary; deterministic handoff fallback)
```

## Principles

1. **The event log is the only record.** Nothing about a conversation lives
   outside `events.ndjson`. Resume, fork, undo and replay all go through
   `history.Project`, so they cannot disagree.
2. **One goroutine owns a session.** The agent worker runs turns serially; the
   TUI talks to it through methods (`Submit`, `Cancel`, `Resolve`, …) and hears
   back only through bus events.
3. **The bus never blocks the agent.** Each subscriber has an unbounded queue
   that merges consecutive deltas of the same kind. Persisted events are
   written under the bus lock before fan-out, so order on disk = order seen.
4. **Engine specifics stay in `basalt/` and `engine/`.** A build (`sm86`,
   `sm120`) is a descriptor: required/refused pack sections; the 50-series
   build differs only in `engine/build.go`.

## Turn loop (`agent/turn.go`)

`TurnStarted` → `UserMessage` → loop up to `max_steps`:
prune, then compact if still needed, when over `compact_at` → build request
(system prompt + projection, tools for the role, effort, `session_id`) →
stream. Read-only tool calls start as soon as their arguments are complete.
On `ErrContextOverflow`: prune, then compact (keep turns, then none) and
retry. After the stream: `AssistantMessage`,
checkpoint before the first mutating tool, run tools (read-only in parallel,
mutating serially through the gate), emit `ToolResult`s. Loop guard: identical
calls warn at 3, stop at 5. `TurnDone{status}` ends the turn.

## Undo

Each turn records its start seq. `/undo` restores the shadow ref recorded
before the turn's first mutation (files added since are deleted), then emits
`Undone{ToSeq}`; projection drops everything after `ToSeq`. Undo past a
compaction is refused.

## Pruning

The first answer to a full window. `compact.StepBoundary` keeps the newest
four assistant steps verbatim; `Pruned{ThroughSeq}` makes projection pass
every older message through `history.Prune`: tool outputs over 600 bytes
become a one-line stub (what it was, how big, how it began), file contents in
`write`/`edit` arguments and very long bash commands likewise, and reasoning
is dropped. `todo` results and small `explore` reports are kept. Nothing is
removed, so the user's request and the sequence of steps stay exact. It is
done only if it frees 5% of the window, and it is enough only if it gets
under `compact_at` by a tenth of the window.

## Compaction

`compact.Boundary` keeps the last `keep_turns` user turns; inside one long
turn, `compact.StepBoundary` keeps its newest two steps instead. The older
part is summarised by the model (`effort: none`, ≤8192 tokens) into
Goal/Done/Open/Key details, or by `compact.Handoff` if that fails. When the
cut swallows the request still being worked on, the summary starts with that
request verbatim, and an unfinished `todo` plan is appended as is.
`Compacted{Summary, ThroughSeq}` makes projection replace those events with
one `<session_handoff>` message.
