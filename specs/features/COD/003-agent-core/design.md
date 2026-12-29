# Design: agent core

Status: revised after review (`review.md`). Baseline and sources:
`research/baseline-and-sources.md`.

## Shape

```
 TUI   print/JSON   ACP/A2A   pirpc/jsonrpc     adapters: subscribe and render,
   \        |          |          /             submit input, answer "ask"
    +-------+----------+---------+
                   |
           internal/run.Session                 queues, step budget, loop
                   |                            guard, retry, overflow
           internal/appinit.Build               one tool list, one callback
                   |                            chain, one permission policy
           ADK runner + Flow                    model ↔ tool cycle
```

ADK keeps the inner cycle. pi-go acts on it only through the seams listed in the
research file. The run session owns everything that happens between ADK runs.

**Shared state.** One agent can serve several sessions (ACP does today), so
queues, counters and per-response flags are keyed by session or invocation ID,
never captured in the `Build` closures.

## 1. Run session (`internal/run`)

A session owns its own goroutine, so work can start when nobody is iterating
(a background subagent finishing, for example).

```go
type Delivery int
const (
    Steer    Delivery = iota // next step of the running run
    FollowUp                 // when the run would end
)

type Session interface {
    Submit(in Input, d Delivery) error      // never starts a second writer
    Subscribe() (<-chan Event, func())      // events are buffered while detached
    Stop(reason StopReason)                 // user or shutdown
    Idle() <-chan struct{}
}
```

A prompt that arrives while the session is busy becomes a follow-up. There is
exactly one writer per session.

`Event` wraps `*session.Event` and adds notices: `Retrying`, `Recovering`,
`Steered`, `Compacted`, `BudgetExhausted`, and a `Boundary` mark on events that
end an ADK run without being an answer.

Request-scoped protocols (ACP `session/prompt`, an A2A task) have no channel for
a turn that starts after their response. For them, a background result that
arrives while no prompt is open is held and delivered with the next one.

Each pass calls `agent.RunStreaming` once and classifies how it ended:

| Outcome | Action |
|---|---|
| final answer | deliver the next follow-up, else go idle |
| transient error, no output yet | retry (reuse `agent.WithRetryContext`) |
| context overflow | compact, resume; once per user input |
| loop verdict | recovery prompt; at most twice |
| truncated or empty reply | report; one automatic "continue" |
| budget exhausted | report; stop |

Overflow handling *ends the ADK run before rewriting history*, keeping the rule
that history changes only between runs. It uses the `internal/autocompact`
summarize path, not ADK's post-invocation compaction. The "continue" message is
marked synthetic so it is not shown or summarized as user input. This is the
recovery step named in `specs/research/009-upstream-pi-context-management/`.

The loop detector moves out of the TUI unchanged; it already works on events.

### Step budget

The budget is per *user input*, and one input can take several ADK runs
(retry, recovery, overflow). So the counter lives in the session, not the run:

- `RunStreaming` gains a `RunConfig` parameter (today it hard-codes an empty
  one) and each pass gets `MaxLLMCalls = remaining + 1`;
  `adkagent.ErrLLMCallsLimitExceeded` maps to `BudgetExhausted`.
- On the last step `BeforeModelCallback` asks for a report, and
  `AfterModelCallback` strips any function call from the reply. Removing the
  declarations alone is not enough: ADK still resolves a hallucinated call.

Default 100 model calls; configurable.

### Steering

`BeforeModelCallback` drains the steer queue at each step. ADK has already built
the request contents from the session by then, so the callback does both:

1. appends the text to `req.Contents` for this step, and
2. appends a user event through the session service (the file service returns
   the live session, so later steps see it).

The callback runs at the start of a step, so the event can never land between a
function call and its response. A steer that arrives while the model is writing
its final answer has no next step and becomes a follow-up.

**Spike K2** confirms this. Fallback if it fails: set `SkipSummarization` in the
after-tool chain so the run ends after the current batch, mark that event
`Boundary`, and start a new run with the steer text.

Esc keeps today's meaning: cancel now.

### Truncated replies

`AfterModelCallback`, on a non-partial response with a length stop, returns a
replacement. It **keeps the original text parts**, removes the function calls,
appends a note, and **keeps `FinishReason = MaxTokens`**. Nothing is executed
and no per-call state is needed. A reply without calls ends the ADK run, and the
session reads the finish reason from that event and continues once.

Streamed partials have already reached the UI and protocol clients by then.
Adapters must render only the appended note, not the text again (test this
against `StreamDedup`), and close any tool call they announced from a partial as
"not executed".

The step-budget strip works the same way; a reply that held only calls gets a
fallback text, never an empty message. Detection depends on providers reporting
the length stop and JSON parse errors (item 1.1 of the research/010 plan).

## 2. Composition root (`internal/appinit`)

One `Build(Options) (*Runtime, error)` returns tools, toolsets, callbacks and
the permission policy. Front ends pass only what really differs: the approver,
the event sink, and the tool-stream proxy (ACP).

```
before-tool: tracing → user hooks → permission
after-tool:  hooks → tracing → LSP → dedup → compactor → memory
```

Tracing is first so a refused call still opens and closes a span. ADK stops the
before-tool list at the first callback that returns a result, so permission is
last. Consequences: user hooks still run for a call that permission then
refuses, and arguments changed by an earlier callback are what permission sees.

## 3. Tool calls

### Ordering

Each tool declares `Effects`: `ReadOnly` or `Mutates`. Unknown tools are
`Mutates`; an MCP server's read-only hint is believed only for servers the user
marked trusted. `AfterModelCallback` records, **from non-partial responses
only**, whether the reply holds a mutating call. A task runner installed with
`platform.WithTaskRunner` reads that record (it gets no tool names) and runs the
batch sequentially, or else in parallel with a limit of 8. It must invoke every
task exactly once: after a cancel it runs the rest with the cancelled context.
This does not need the run session, so it ships early.

`subagent` counts as read-only when the named agent has no write tools or uses a
worktree.

### Permissions (`internal/permission`)

```jsonc
"permissions": [
  {"effect_class": "exec",     "match": "git push*", "action": "ask"},
  {"effect_class": "fs-write", "match": "**/.env*",  "action": "deny"}
]
```

- Rules name an effect class (`fs-read`, `fs-write`, `exec`, `net`,
  `subagent`) or a tool. A path rule on `fs-write` covers `write` and `edit`
  alike. Each tool supplies the string that is matched (its *subject*); paths
  are made absolute and symlinks resolved first.
- Order: user rules, then project rules; last match wins, except that a user
  `deny` is final. No match: allow (today's behaviour).
- Project rules follow PR #512: an unapproved project config applies not at all.
- `ask` goes to the adapter's `Approver`, one question at a time, cancellable.
  No approver means deny. That includes subagents, which load the same rules.
- "Always" answers go to a file in `~/.pi-go` that **must be added to
  `PiHomeProtected`**: the directory is writable by the file tools, so without
  that a prompt-injected `write` could grant itself permission.
- Rules guard against mistakes; they are **not a sandbox**. A `bash` redirect
  writes files that no `fs-write` rule sees, and the docs must say so.

Plan mode and per-agent restrictions become rule sets.

**Not covered:** ACP and codex subagents run their own tools and pi-go
auto-approves their requests today (`acp/permissions.go`). These rules do not
apply to them; applying rules to ACP permission requests is a later step.

### Errors

`OnToolErrorCallback` renders one shape: `{"error", "kind", "retryable"}`.

### Full output of truncated results

Truncation happens **inside the tools** (`truncateOutput` in read, tree,
git-diff, bash, subagent; a ring buffer in `bash_stream.go`), so a callback only
ever sees the cut text. The full output is written at those sites:

- `tools.Spill(ctx, full)` writes `<session>/tool-output/<call-id>` (0600),
  removed with the session, capped in size. `bash_stream` tees to it once the
  buffer overflows.
- Each affected output struct gains `full_output_path`; the compactor must keep
  it. That makes this a `tool-compaction` change.
- Secret redaction applies to the spilled file as it does to the result.

The session directory is under `~/.pi-go`, which `read` can already open.

## 4. Subagents

Process isolation stays. The contract changes.

**Tool.** Single, parallel and chain modes keep working. New: `background`, and
`action`: `spawn` (default), `list`, `stop`.

```go
type Result struct {
    Status       string   // answered | failed | stopped
    Summary      string
    FilesChanged []string
    Usage        Usage
    SessionID    string
    Error        string
}
```

- **Usage.** The child already emits `usage` on `message_end`;
  `subagent.Event` needs a field to parse it. The parent records it against the
  *session* only. The daily file is already written by the child, so the parent
  must not add it again. That file is rewritten from each process's in-memory
  totals today and loses updates; it becomes merge-on-write under a lock, and
  the budget check re-reads it inside that lock before comparing. This covers
  `pi` children only; ACP and codex usage stays uncounted.
- **Depth.** The parent sets `PI_SUBAGENT_DEPTH`; at the limit (default 1) the
  child does not register the tool.
- **Background.** Spawn returns a handle at once. On completion the session
  gets a `FollowUp` marked as subagent output, not user input. The model is told
  not to poll. Print and JSON modes wait for children, bounded by
  `--background-timeout` (default: the subagent absolute timeout), then stop
  them.
- **Stop.** `Stop` and normal exit kill every child's process group. A parent
  killed with SIGKILL can still leave children; that is documented, not solved.
- **Parent link.** `parent_session_id` in the child's `meta.json`.

Child output is another model's text: the parent must treat it as data.

## 5. Coding-agent features

**Checkpoints.** A git directory of pi-go's own, with `--work-tree` at the
project; `git add -A` and `git write-tree` before each user turn. It includes
untracked files, sees changes made by `bash`, and leaves the user's index and
branches alone. Required handling:

- pass the project's `.git/info/exclude` as an exclude file, which a separate
  git directory does not read by itself; set `core.autocrlf=false`; clear
  inherited `GIT_*` variables;
- **nested repositories and submodules are not covered** (they are stored as
  links only); warn when one exists;
- off when the project is `$HOME` or `/`, above a file-count or size threshold,
  or without git;
- store capped, removed with the session, and added to `PiHomeProtected`.

`/undo` snapshots the current tree, shows the files that will change, and asks
before restoring. Restoring **deletes files created since the checkpoint**,
including ones the user made in an editor. History is not rewritten; a notice
tells the model. Cost on a large repository with large untracked files must be
measured before this is on by default (**spike K3**).

**Todo.** `todo` replaces the whole list each call. State is the last `todo`
result on the session branch, so resume and branching need no second store.

## Later, not in this design

| Feature | Note for when it is picked up |
|---|---|
| Schema-checked subagent reply (`reply` tool) | validate in the tool; end the run only when valid, so the model can correct itself |
| Follow-up prompt to a finished subagent | needs a running-check: two writers corrupt the session file |
| Deferred tools behind `tool_search` | changing the tool list breaks the prompt cache; measure first |

## Failure modes

| Risk | Handling |
|---|---|
| ADK upgrade changes a seam | one test per seam in `internal/run` |
| Sequential batches slow work down | only mutating batches; measure |
| Checkpoint stores secrets | ignored files excluded, store 0700; an untracked, un-ignored secret *is* copied, and the docs say so |
| Recovery loops spend money | every pass draws from the same step budget |

## Relationship to other work

- `specs/graph-agents/`: orchestrates `/run` as a graph on top of the spawner.
  Unchanged in purpose; its spawn node should consume `Result`.
- `specs/research/009-…`: compaction policy. This design adds the overflow
  trigger.
- `specs/research/010-…`: small fixes that do not need this design; ship first.
- PR #512: prerequisite for permissions and depth limits (trust gate, enforced
  tool lists, protected paths).
