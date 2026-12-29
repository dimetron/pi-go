# Plan

Prerequisites: PR #512 merged; the fixes in
`specs/research/010-upstream-refresh-202612/plan.md` (independent).

Each step is one PR (step 3 is several) with its tests, and leaves `main` usable.

## Step 0 — spikes (throwaway tests, write down the answers)

- K1: a task runner set on the context passed to `runner.Run` is used for tool
  calls, and survives cancel.
- K2: a user event appended from `BeforeModelCallback` is persisted, appears
  once, and is in the next step's request, with the file session service.
- K3: time `git add -A && git write-tree` into a separate git dir on this repo
  and on a large one with large untracked files.

If K1 or K2 fails, revise the design before step 4 or step 6.

## Steps

| Step | Delivers | Reqs | Needs | Size |
|---|---|---|---|---|
| 1 | `internal/appinit`: one composition root | T3 | — | M |
| 2 | `internal/run` core: session goroutine, subscribers, retry, follow-ups | L1 | 1 | M |
| 3 | Move print, JSON, jsonrpc, pirpc, ACP/A2A, then TUI onto it, one PR each | L1 | 2 | L |
| 4 | Tool effects; sequential mutating batches | T1 | K1 | S |
| 5 | Step budget and loop detector | L2, L3 | 2 | M |
| 6 | Steer queue | L4 | 2, K2 | M |
| 7 | Truncation guard; overflow compact-and-resume | L5, L6 | 2, research/010 item 1.1 | M |
| 8 | Subagent result, usage (merge-on-write usage file), depth limit, parent link | S1–S3 | #512 | M |
| 9 | Full output written at the truncation sites (read the `tool-compaction` skill first) | T4 | 1 | M |
| 10 | Permission rules; approvers for TUI, ACP, A2A; protected approvals file | T2 | 1, 3, #512 | L |
| 11 | Background subagents, list/stop, tree stop | S4, S5 | 3, 8 | L |
| 12 | Checkpoints and `/undo`; protected checkpoint store | C1 | 3, K3, #512 | M |
| 13 | `todo` tool and sidebar | C2 | 1 | S |

The `PiHomeProtected` additions in steps 10 and 12 are follow-ups on top of
#512, each in its own step.

Steps 4, 8, 9 and 13 do not depend on the run session and can go in parallel.

## Test strategy

- A scripted fake `model.LLM` driving faults: transient error, overflow,
  truncation, refusal, endless tool calls, empty turn. The same script runs
  through every adapter.
- `-race` on tool ordering, queues and the usage file.
- Subagents against a fake child binary emitting JSONL.
- Checkpoints against fixtures with a nested repo, `info/exclude` and an
  untracked file.
- e2e per front end stays green at each migration step.

## Done

Requirements accepted, `make build vet lint test test-e2e` pass, Windows CI
passes, `docs` describe permissions, undo and the new subagent fields.
