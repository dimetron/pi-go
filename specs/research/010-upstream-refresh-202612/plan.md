# Upstream refresh, 2026-12-26: what pi-go should improve

Source: the reference checkouts in `tmp/`, updated on 2026-12-26, compared with
pi-go `main` at `6e87bc8`. PR #512 (security hardening) is open and not repeated
here.

| Reference | New head | New commits |
|---|---|---|
| pi | `09062d6db9` | 8627 |
| opencode | `d348fa4018` | 9999 |
| PiG | `origin/main` (working tree not updated, local `go.work.sum` edit) | 10128 |
| anthropic-sdk-go | `19ce2cc` (v2.27.0) | 425 |
| openai-go | `6a45fa42` (v4.16.1) | 190 |
| kagent | `a95a68b7` | 107 |
| agentgateway | `86fef7a4` | 440 |
| substrate, omnigraph, tiramemsu, arkade | | 357, 180, 38, 2 |

The commit ranges are too large to read in full: this is based on changelogs,
commit subjects and targeted reads, so it is not exhaustive.

**Evidence** column: `code` = the gap was checked in pi-go's source;
`log` = from an upstream changelog or commit message, needs a probe first.
Nothing was run against a live API, so no behaviour below is reproduced yet.

## Phase 1 — correctness fixes (small, do first)

One PR each. Write the failing test first.

| # | Change | Where | Evidence | Size |
|---|---|---|---|---|
| 1.1 | Tool-call arguments that are not valid JSON (stream cut off at the output cap) are silently replaced by no arguments and the call is still issued. Return an error to the model that names the truncation instead. | `provider/anthropic.go:559`, `openai_completions.go:357,559`, `openai_responses.go:756`; check the other sites and Ollama | code | S–M |
| 1.2 | Refusals, `pause_turn` and `schema_enforcement_failed` are all reported as a normal stop. Map them, and show `stop_details` to the user. | `provider/anthropic.go:369,929`; TUI warning beside `tui/agent_loop.go:1268` | code (new reasons: log) | M |
| 1.3 | A turn with no text and no tool calls ends silently. Surface it, and retry once. | `internal/agent` | code | S |
| 1.4 | Add missing transient errors to the retry classifier: connection closed, upstream SSE failure, streamed Anthropic `api_error`, Cloudflare 525, "request rate increased too quickly", OpenRouter empty response. Table test each; terminal patterns must still win. | `retry/retry.go:112-158` | code | S |
| 1.5 | `find` with `./src/*.ts` matches nothing: only `**/` is stripped. | `tools/find.go:173` | code | S |
| 1.6 | Concurrent `pi` processes (including subagents) overwrite each other's daily token totals: the file is rewritten from in-memory counts. Merge on write under a lock. | `guardrail/guardrail.go:252-286` | code | S |

Done when: each has a test that fails on `main`. 1.1 also needs one test per
provider adapter built from a real truncated stream. First confirm what ADK does
today with the empty call: tools with required fields are probably rejected by
schema validation, tools with only optional fields would run with defaults.

## Phase 2 — current models

| # | Change | Where | Evidence | Size |
|---|---|---|---|---|
| 2.1 | Review and merge PR #502 (adds `claude-sonnet-5-5`, `claude-haiku-5-5`; reported mergeable but blocked). Then re-run `model-catalog.yml`: `claude-opus-5-6` and `claude-sonnet-5-6` are in the SDK but in no data file. | `provider/modeldata/` | code | S |
| 2.2 | No context-window entry matches `claude-haiku-5-5`, so it should fall to the default and skew the compaction threshold. | `provider/modeldata/context-windows.json` | code (effect inferred) | S |
| 2.3 | Check prices for the 5-5 and 5-6 models resolve; the Anthropic price file has no entry for several. | `modeldata/llm-prices-anthropic.json` | code (fallback not traced) | S |
| 2.4 | Prune retired aliases (claude-3, opus-4-0/4-1, sonnet-4-x) and the unknown `*-4-7` ones. Opus 4.5 reaches end of life on 2027-01-22. | `provider/model_catalog.go:23-45`, examples in `cli/serve.go:47`, `config.go:30` | code (retirement: log) | S |

2.4 removes names users may have configured: fail with a message naming the
replacement, not a bare 404.

## Phase 3 — kagent

| # | Change | Where | Evidence | Size |
|---|---|---|---|---|
| 3.1 | Implement idle reporting: kagent sets `KAGENT_IDLE_TIMEOUT` and expects `TaskStoreService.ReportIdle`. Without it a woken, idle actor holds worker capacity. Regenerate the vendored protos, arm the timer on `/readyz`, pause it during a turn. | `kagent/runtimev1`, `kagent/taskstore.go`, `a2a/server/server.go:204` | code | M |
| 3.2 | Bump `a2a-go` v2.9.0 to kagent's pin and test a call with no `A2A-Version`, which the gateway now treats as 0.3 and rejects. | `go.mod:9`, `tools/a2a_kagent.go:224` | code (gateway rule: log) | S |
| 3.3 | Check `drain_timeout`: what an in-flight turn does on SIGTERM. | `cli/serve.go` | log | S |
| 3.4 | Validate `hack/agentgateway/config.yaml` against the new schema and refresh the cost catalog. | `hack/agentgateway/` | log | S |

## Phase 4 — SDK major upgrades

pi-go is one major version behind on both. Nothing is broken today, so do this
after Phases 1–3, one SDK per PR.

| # | Change | Notes | Size |
|---|---|---|---|
| 4.1 | `anthropic-sdk-go` v1.84.0 → v2.x | new API version; drop deprecated beta headers (check `fine-grained-tool-streaming-2025-05-14`, `anthropic.go:20`); `stop_details` is now a union | L |
| 4.2 | `openai-go/v3` v3.111.0 → `/v4` | authenticated requests now require HTTPS: check Ollama, local and gateway base URLs before anything else | L |

Done when: `make test`, `make test-e2e` and a live smoke turn per provider pass.

## Phase 5 — probe before building

Each is one short experiment; promote to a task only if it reproduces.

| Probe | Why |
|---|---|
| `bash` output with one 200 KB line, and with an unwritable `TMPDIR` | upstream returned "(no output)" or crashed |
| Quit while an MCP server's launcher has exited but a child holds the pipe; kill `pi` with SIGKILL and look for orphans | hangs and leaked processes upstream and in PiG |
| pprof while streaming into a very long transcript | upstream now paces frames by render cost |
| models.dev returns an empty snapshot: is the good cache overwritten? | fixed in opencode |
| Groq, Cloudflare and other OpenAI-compatible quirks (strict schemas, `null` content, system role) | only matters for providers pi-go serves |
| How the compaction summary is wrapped: can stored text close the wrapper? | prompt-structure injection fixed in opencode |

## Already owned elsewhere

- Context-overflow recovery (compact once, retry) belongs to
  `specs/research/009-upstream-pi-context-management/` and the unmerged branch
  `feat/compaction-upstream-pi`. Decide whether to finish or drop that branch.

## Not doing

- tiramemsu checkpoints, fork/merge and peer sync: large, and no user need
  identified. Palace checkpoint/revert could be a separate idea.
- omnigraph and substrate changes: no pi-go code path found that depends on them.
- MCP URL elicitation through kagent: optional; only if MCP OAuth there becomes a goal.

## Suggested order

2.1 (unblock PR #502) → 1.1 → 1.2 → 1.4 + 1.5 → 2.2–2.4 → 3.1 + 3.2 → Phase 4.
Run the Phase 5 probes whenever convenient; they block nothing.
