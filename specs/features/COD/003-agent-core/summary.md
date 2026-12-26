# Implementation status, 2026-12-26

Plan steps 0–13 are implemented on `feat/agent-core`, stacked on PR #512,
together with items 1.1–1.6 of
`specs/research/010-upstream-refresh-202612/plan.md`.

## Verified

`make build vet lint` (0 issues) and `make test` pass; e2e-tagged tests pass for
tui, agent, acp and cli. An independent audit drove the built binary against a
scripted fake model server; its findings (child processes surviving stop,
background subagents missing in print/JSON, a permission bypass through
subagent batches, a dead empty-turn retry) are fixed with regression tests.

Second pass (2026-12-26), with the built binary, an isolated `HOME` and a
scripted fake OpenAI-compatible server:

- Regression tests with real processes: no orphan on rpc stdin EOF
  (`TestRPCStdinEOFLeavesNoDescendants`) and on TUI Stop, which is Esc twice
  (`TestTUIStopLeavesNoDescendants`, through a pty). Each fails when its cleanup
  is removed (`KillAll` in `nonInteractiveRuntime.close`; the `terminate` on
  `ctx.Done` in the bash supervisor).
- The ACP path that puts held background results in front of the next prompt is
  tested (`TestPromptPrependsHeldBackgroundResult`; fails without the
  `DrainHeld` prepend).
- ACP over stdio: initialize, session/new, prompt with tool calls, cancel
  (stop reason `cancelled`, tool killed), a permission ask answered allow
  (command ran) and reject (command did not run).
- A2A over HTTP (`SendMessage`): normal completed, refusal `REJECTED`, step
  budget `FAILED`, provider 500 `FAILED`.
- Live TUI in tmux: steering during a slow tool (the tool finished and the next
  model request held the steer), a second prompt mid-turn, `/goal` (completes
  through `goal_complete`; stops after 8 cycles otherwise), Ctrl+R after a
  failed turn, permission y / n / Esc, `/undo` and `/undo redo` (files restored
  and brought back).
- Real model `ollama/qwen3.5:0.8b` in print/json mode: read, edit, permission
  deny (no file written). The sandbox also stopped the model's paths outside
  the project.

## Not verified

- `todo` with the real model: the 0.8B model never called it (it printed a
  pseudo-call). The tool itself was driven over json mode with the scripted
  model.
- A mid-turn Enter in the TUI steers; there is no separate "queue" gesture to
  test. "Always allow" (`a`) in the permission prompt was not driven.
- The TUI was driven with tmux key strokes: typing right after `/` is dropped
  by the command palette, so those steps needed pauses. Not a pi-go finding.
- Anything on Windows beyond `go vet` cross-compilation. A Windows test run was attempted (2026-12-26) on the Lima `windows` VM but it would not start: `limactl start windows` failed with `failed to download ~/Downloads/Win11_25H2_English_Arm64_v2.iso: clonefile failed: no such file or directory` (the instance has no disk yet and the install ISO is missing). No Windows `go vet` or `go test` ran.

## Observed, not changed

- Ctrl+R after a failed turn leaves the failed user message in the history, so
  the model sees the prompt twice.
- ACP reports a permission-denied tool call as `completed` (the error is in its
  content), not `failed`.

## Known limits

- Checkpoints and `/undo` are TUI only.
- A2A, jsonrpc, pirpc and headless modes answer a permission `ask` with deny.
- Permission rules and usage accounting do not cover ACP or codex subagents.
- A background result finishing as a TUI turn ends may render with the next
  turn; jsonrpc delivers background results to the most recent session only.
- Background mode is single-subagent only.
- A parent killed with SIGKILL can still leave child processes.
