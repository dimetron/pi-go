# Requirements

## Goals

1. Every front end behaves the same on long, failing or looping runs.
2. A tool call cannot silently do the wrong thing: cut-off arguments, racing
   writes, or an action the user forbade.
3. A subagent is something the model can manage: it returns a checkable result,
   can run in the background, can be listed and stopped, and its cost is counted.
4. The user can undo what the agent did to files.

## Non-goals

- Replacing ADK's model/tool loop.
- A new session storage format or crash-proof queues.
- Code mode, in-process subagents, a plugin system.
- Replacing `specs/graph-agents/` (see design, "Relationship to other work").

## Requirements

### Agent loop

| Id | Requirement | Accept when |
|---|---|---|
| L1 | One run controller drives TUI, print, JSON, ACP, A2A and both RPC modes. | one scripted set of fault cases passes through each adapter; a second prompt during a run is queued |
| L2 | A configurable step allowance per user input. On the last step the model is asked to report and any tool call is dropped. | a fake model that always calls a tool stops at N with a final text |
| L3 | Loop detection and recovery work in every front end. | the TUI detector tests pass against `internal/run`; in print mode a fake model repeating one call gets a recovery prompt |
| L4 | *Steer* messages reach the model at the next step without cancelling running tools; *follow-ups* run when the agent would stop. | a steer sent during a slow tool appears in the next model request and the tool finishes |
| L5 | A truncated reply executes no tool call; a refusal or empty turn is reported. | fake stream per provider |
| L6 | A context overflow during a tool loop compacts once and resumes. | fake model returning overflow on step 3 |

### Tool calls

| Id | Requirement | Accept when |
|---|---|---|
| T1 | A batch containing a mutating tool runs sequentially in call order; read-only batches stay parallel. | two `edit`s of one file both apply, 100 runs under `-race` |
| T2 | Ordered `allow` / `ask` / `deny` rules per tool and argument. `ask` without a UI is a denial. A user `deny` is final. An unapproved project config applies not at all. ACP and codex subagents are out of scope. | table tests including `edit` under an `fs-write` rule and a symlinked path; the file tools cannot write the approvals file |
| T3 | All front ends use one tool list and one callback chain. | the only per-front-end differences are approver, event sink and ACP stream proxy |
| T4 | A truncated result says where the full output is. | for read, tree, git-diff, bash and subagent: the file holds text the result dropped, and the path survives compaction |

### Subagents

| Id | Requirement | Accept when |
|---|---|---|
| S1 | Result carries `status` (answered, failed, stopped), `summary`, `files_changed`, `usage`, `session_id`. | each status reproduced with a fake child |
| S2 | Usage of `pi` child processes shows in the parent session and counts once toward the daily budget. | parent and child writing concurrently give the exact daily sum |
| S3 | Nesting is limited by depth (default: a subagent cannot spawn). | a depth-1 child has no `subagent` tool |
| S4 | Background spawn; completion is delivered to the parent as a follow-up; the model can list and stop. | parent keeps working while the child runs |
| S5 | Stopping or exiting the parent stops all its children. | no child process survives Stop, Ctrl-C or normal exit (SIGKILL is out of scope) |

### Coding agent

| Id | Requirement | Accept when |
|---|---|---|
| C1 | Each user turn takes a file checkpoint; `/undo` shows what will change, restores it on confirmation, and can be undone. Ignored files are left alone; nested repositories are not covered. | covers edits made by `bash`, and untracked files |
| C2 | A `todo` tool, shown in the TUI sidebar, that survives resume. | resume shows the same list |

## Constraints

- Go, ADK v2; no Python.
- Nothing writes to stdout or stderr while the TUI is active.
- After-tool callbacks go through `extension.ComposeAfterToolChain`.
- Read `tool-compaction` before changing a tool's output struct.
- Windows CI: close every sandbox; no hard-coded search tool name.
