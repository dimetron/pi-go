# Step 0 spikes: results

Run on 2026-12-26 against ADK `v2.11.0`, git 2.56.1, macOS. K1, K2 and two
more seams are permanent tests in `internal/run/seams_test.go` (real ADK
`runner` + `llmagent`, a scripted `model.LLM`, pi-go's `internal/session`
`FileService`, no network). K3 is measured only; the commands are below.

## Summary

| Spike | Result |
|---|---|
| K1 task runner | **pass**, two corrections to the design wording (below) |
| K2 steer from `BeforeModelCallback` | **pass**, with one API correction and one ordering fact |
| After-model truncation replacement | **pass** |
| `MaxLLMCalls` | **pass**, one budget off-by-one to note |
| K3 checkpoint cost | fine on a normal repo; **large untracked files are the cost** |

## K1: `platform.WithTaskRunner`

Tests: `TestSeamK1_TaskRunnerExecutesBatchInOrder`, `TestSeamK1_TaskRunnerSurvivesCancel`.

- A runner installed on the context passed to `runner.Run` receives the whole
  3-call batch in **one** call, tasks in call order. Running them in a loop
  executes the tools as `a,b,c`.
- Cancel: the runner cancels the context after the first task and still invokes
  the rest with the cancelled context. All three tools ran exactly once and the
  run ended with `context canceled` after **1** model call. ADK does not skip
  tasks itself, so "invoke every task exactly once" is the runner's job, as the
  design says. The tool bodies run to completion with a cancelled context
  (functiontool does not check it), so a slow tool must watch `ctx` itself.

Deviation: the design says the runner "reads the record" of whether the batch
mutates. The runner is per `runner.Run` context, not per batch, so the record
has to be keyed so a runner invoked for batch N sees the flag set by the
`AfterModelCallback` of the response that produced batch N. Nothing in the
runner call identifies the batch. Since the model response and its tool batch
are strictly sequential within one invocation, a per-invocation "last reply
mutates" cell works, but it must be per invocation (the ctx is the only key,
so install the runner per `Run` call with the cell closed over). This
confirms the "shared state keyed by invocation, not in `Build` closures" rule;
the fix is to say in design section 3 that the runner is built per run.

## K2: steer from `BeforeModelCallback`

Test: `TestSeamK2_SteerFromBeforeModelCallback` (script: call a, call b, text;
steer injected before the second model call).

Result: **works**. The steer text appears **once** in the request of the step
that injected it (the `req.Contents` append), **once** in the next step's
request (rebuilt from the session), is persisted **once**, and a new
`FileService` on the same directory reads it back.

Contradictions with design.md, with fixes:

1. **`ctx.Session()` is not available in a model callback.** It logs
   `Session() is not supported for callback context` and returns nil, so
   `AppendEvent(ctx, ctx.Session(), ev)` fails with `session is nil`. The
   design's "appends a user event through the session service" needs the
   session fetched with `svc.Get(AppName(), UserID(), SessionID())` from the
   callback context. For `FileService` that returns the live session (no filter
   fields set). Fix: say so in design section 1 Steering; the run session should
   hold the session service and identifiers instead of relying on the context.
2. **Event position.** The steer lands **after** the tool-response event of the
   batch and **before** the next model reply: `user, call a, resp a, STEER,
   call b, resp b, answer`. That is the position the design wants. It needs
   `session.NewEvent(ctx, invocationID)` (two arguments in v2.11.0) with
   `Author = "user"`; the invocation ID of the running run is used, so the steer
   shares the invocation of the run it interrupts.
3. **branches.json.** `AppendEvent` re-reads `branches.json` and sets the active
   branch `Head` to `len(events)-1`; after the steer the head equals the last
   persisted event. A steer from a callback therefore keeps branch bookkeeping
   consistent on the active branch. Not tested: steering while a branch fork is
   being created concurrently (a different writer), which the "one writer per
   session" rule excludes.
4. The `req.Contents` append is required: the request for the current step is
   already built, so appending only to the session is seen one step late. The
   test asserts the count is 1 in both steps, so doing both is safe and does
   not duplicate.

The fallback (`SkipSummarization` plus a new run) is **not needed**.

## After-model replacement of a length-stopped reply

Test: `TestSeamAfterModelReplacesTruncatedCall`. A reply with text plus a
function call and `FinishReason=MaxTokens` is replaced by the original text,
a note, no call, `FinishReason=MaxTokens`. No tool runs, the model is called
once (the run ends), the last event and the copy reloaded from disk both carry
`FinishReason=MaxTokens`. Matches design section 1 "Truncated replies". Partial
(streamed) responses were not exercised here; the callback must still ignore
`resp.Partial`.

## `RunConfig.MaxLLMCalls`

Test: `TestSeamMaxLLMCalls`. With `MaxLLMCalls=3` and a model that always calls
a tool, the model is called **3** times, the tool runs 3 times, and the error
satisfies `errors.Is(err, adkagent.ErrLLMCallsLimitExceeded)` (design section 1
Step budget). Note that the limit error comes after the third batch has
executed, so the cap bounds model calls, not tool batches. The design's
`MaxLLMCalls = remaining + 1` therefore leaves room for the extra "report"
call; confirm with a test when step 5 is built.

## K3: `git add -A && git write-tree` in a separate git dir

Method: `git init --bare store`; `git --git-dir=store --work-tree=repo -c
core.autocrlf=false add -A && ... write-tree`, run in `$TMPDIR` on a copy of
this repo without its `.git`, and on a synthetic tree. Single run each, on a
laptop SSD, inside the sandbox; treat as order of magnitude.

| Tree | Files | Size | Cold (first snapshot) | Nothing changed | One small file edited |
|---|---|---|---|---|---|
| pi-go copy (tracked + untracked, `.gitignore` honored) | 2,979 | 33 MB | 3.5 s | 0.06 s | 0.06 s |
| Synthetic, `data/` ignored | 20,000 + 10,000 ignored | 80 MB stored | 19.6 s | 0.08 s | not run |
| Synthetic with 3×300 MB random + 1×1 GB zero files untracked | 30,005 | 1.9 GB | **94 s** | 0.13 s | 0.14 s |

On the large tree (store size 1.2 GB afterwards): touching a large file's mtime
only costs **1.7 s** (it is re-hashed), appending one byte to a 300 MB file
costs **11 s** and stores another full compressed copy.

Findings:

- Warm cost is small (≤0.15 s): the index in the separate git dir makes
  unchanged files cheap, so "before each user turn" is fine on repositories
  like pi-go.
- The first snapshot is the cost, and it is dominated by bytes of
  non-ignored files (about 100 MB/s for incompressible data) and by loose-object
  writes for tens of thousands of small files (20k small files: 19.6 s, mostly
  file creation). That is a pause in front of the first user turn.
- Incompressible large untracked files are stored in full, and every edit of one
  stores a new full copy: the store grows by the file size per turn.
- The synthetic tree is a stress case; the 94 s and 11 s figures are not what
  a typical repo sees. No pi-go-specific proof beyond the first row.

Proposed fixes to design section 5:

1. Skip any untracked file above a size cap (suggest 2 MB) rather than only
   capping the store, so a data file or build artifact does not make a snapshot
   slow or large. Do it with a generated exclude file, because `git add` has no
   size filter. Record the skipped paths and tell the user in `/undo`.
2. Make the first snapshot asynchronous or time-boxed (suggest 5 s): if it
   exceeds the limit, disable checkpoints for the session with a notice, instead
   of blocking the turn.
3. Set a file-count threshold near 20,000 files as well as a size threshold; on
   the synthetic tree the count, not the bytes, set the cold time.
4. Run `git gc` never; use `core.compression=1` (or 0) for the store to cut the
   cold cost. Not measured here.
5. Not measured: Windows, `core.fsync`, inherited `GIT_*` variables, and the
   `.git/info/exclude` pass-through (the pi-go copy had no `.git`). Test these
   when step 12 is built.
