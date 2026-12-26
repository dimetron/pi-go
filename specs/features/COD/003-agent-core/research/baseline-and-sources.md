# Research: pi-go baseline and borrowed ideas

Read on 2026-12-26 at pi-go `6e87bc8`, ADK `v2.11.0`, references in `tmp/`
(see `specs/research/010-upstream-refresh-202612/plan.md` for their revisions).
Nothing was run. Line numbers drift; search for the symbol.

## pi-go today

| Area | State | Where |
|---|---|---|
| Loop driver | ADK `llminternal.Flow.Run`; pi-go wraps `runner.Run` | `internal/agent/agent.go` |
| Turn loops | five: TUI, print, JSON, ACP/A2A, pirpc + jsonrpc | `tui/agent_loop.go`, `cli/cli.go`, `acp/server/runtime.go`, `pirpc/rpc.go`, `jsonrpc/rpc.go` |
| Wiring | three composition roots, already diverged: ACP/A2A has no dedup, compactor, tracing or memory callback | `cli/cli.go`, `cli/interactive.go`, `acp/server/runtime.go` |
| Step limit | none set; ADK default 500 model calls, its error unhandled | ADK `agent/run_config.go` |
| Loop detection | TUI only (`stuckDetector`, 2 recoveries) | `tui/agent_loop.go` |
| Steering | cancels the running turn, then starts the new prompt; pirpc steering commands do nothing | `tui/agent_loop.go`, `pirpc/rpc.go` |
| Compaction | pre-turn hook only, never during a long tool loop | `internal/autocompact` |
| Tool dispatch | every call of a message runs concurrently | ADK `base_flow.go` `executeFunctionCalls` |
| Approval | none; user `before_tool` hooks cannot block | `extension/hooks.go` |
| Subagents | child `pi --mode json` (or ACP/codex); blocking, one-shot, text result; usage emitted by the child and dropped by the parent; no depth limit | `internal/subagent`, `tools/subagent.go`, `cli/cli.go` `jsonEvent` |
| Subagent tool lists | unenforced on `main`; **fixed in PR #512** | `subagent/spawner.go` |
| Undo / todo tool | neither exists | |
| Full output of truncated results | discarded inside the tools before any callback sees it; `bash` keeps a ring buffer | `tools/truncate.go`, `tools/bash_stream.go` |
| Retry | `agent.WithRetryContext`, used by TUI, print, JSON and others | `agent/retry.go` |
| Daily usage file | each process rewrites it from its own totals, so concurrent `pi` processes lose updates | `guardrail/guardrail.go` |

## ADK seams the design relies on (read in source)

| Seam | Behaviour |
|---|---|
| `platform.WithTaskRunner(ctx, r)` | replaces the goroutine-per-call fan-out. The runner receives opaque closures in call order, with no tool names. |
| `BeforeModelCallback(ctx, *model.LLMRequest)` | may mutate the request (contents, tools); returning a response ends the step without calling the model. |
| `actions.SkipSummarization` | makes the tool-response event final, ending the run. Merged parallel events take it if **any** call set it. |
| `BeforeToolCallback` | returning a result skips execution. |
| `OnToolErrorCallback` | available, unused by pi-go. |
| `Flow.Run` | rebuilds the request from the session on every step. No entry point for user input mid-run. |

## Ideas taken, and from where

| Idea | Source |
|---|---|
| Retry, overflow and compaction outside the loop; one overflow recovery per user message | pi `coding-agent/src/core/agent-session.ts`; opencode `session/runner/step.ts` |
| Separate steer and follow-up queues | pi `agent/src/agent.ts`; PiG `agent/queue.go`; opencode `specs/v2/session.md` |
| Fail all tool calls of a length-truncated message | pi `agent-loop.ts` `failToolCallsFromTruncatedMessage` |
| Per-run step allowance | opencode `agent.steps`; PiG `MaxTurns` |
| Sequential execution for mutating batches | pi `executionMode`, `file-mutation-queue.ts` |
| Ordered allow/ask/deny rules, last match wins | opencode `permission/policy.ts` |
| Headless default is deny | pi `examples/extensions/permission-gate.ts` |
| Truncated output kept in a file, path returned | opencode `tool-output.ts`; pi `OutputAccumulator` |
| Deferred tools behind a `tool_search` tool | pi `extensions/types.ts` |
| Subagent: background, follow-up by id, depth limit, tree cancel | opencode `tool/plugin/subagent.ts`, `subagent-depth.ts`, `stop-tree.ts` |
| Three-state result, optional schema-checked reply | PiG `apps/pig-roam/internal/subagents/` |
| Snapshots in a separate git directory | opencode `snapshot.ts` |
| Todo list replaced whole on every call | opencode `tool/plugin/todo.ts` |

Neither pi nor opencode showed a doom-loop detector; pi-go's own is kept.

## Rejected

| Idea | Why |
|---|---|
| Code mode (model writes scripts that call tools) | needs a JS VM; large surface |
| Event-sourced session store, durable inbox (opencode v2) | replaces persistence; queues in memory are enough to start |
| In-process subagents as ADK child runners | loses process-level env filtering, sandbox root and tool enforcement |
| Single-file session tree (pi) | pi-go has its own branch and ATIF formats |
| TypeScript-style extension loader and event catalogue | not a Go need |
