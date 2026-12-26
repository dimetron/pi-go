# Review of the first draft, 2026-12-26

An independent agent checked the draft against pi-go `main`, PR #512 and ADK
v2.11.0, with one git experiment for checkpoints. Spikes K1–K3 were not run.

| # | Finding | Disposition |
|---|---|---|
| Blocker 1 | Truncation happens inside tools, so an after-tool "spill" stage sees only cut text | fixed: write at the truncation sites (confirmed in code) |
| Blocker 2 | Approvals and checkpoint store sit in model-writable `~/.pi-go` | fixed: both added to `PiHomeProtected` |
| Blocker 3 | Nothing starts a run when nobody is iterating | fixed: session goroutine with subscribers; request-scoped protocols hold results |
| M1 | Daily usage double-counted or lost | fixed: child records, parent records per session only; merge-on-write (confirmed in code) |
| M2 | Checkpoints miss nested repos and `info/exclude`; restore deletes files | fixed: handling and limits written down |
| M3, M4 | Steering details; `SkipSummarization` fallback ends on a non-answer | fixed: both specified |
| M5 | `reply` tool gaps | feature moved to "Later" |
| M6 | Step budget is per input, not per run; stripping declarations is not enough | fixed |
| M7 | Callback state shared across sessions | fixed: keyed by session/invocation |
| M8 | Permission rules by tool name are bypassable; layering undefined | fixed: effect classes, subjects, layer order |
| M9 | Task runner must run every task; partial responses | fixed |
| Plan | Step 2 too big, tool ordering needlessly blocked, several sizes low | fixed |
| Cuts | deferred tools, reply schema, subagent follow-up | moved to "Later" |

## Second pass

Blockers and majors closed in the text. It also found: replacing a truncated
reply must keep streamed text and the finish reason; the budget check must
re-read the usage file; ACP and codex subagents fall outside rules and
accounting; two missing plan dependencies. All written into the design and plan.

## Still unproven

- K1 (task runner through `runner.Run`) and K2 (mid-run steer event) rest on
  reading ADK source.
- K3: checkpoint cost on large repositories.
- Restore semantics of `/undo`, and checkpoints on Windows.
