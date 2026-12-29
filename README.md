# pi-go

[![CI](https://github.com/dimetron/pi-go/actions/workflows/ci.yml/badge.svg)](https://github.com/dimetron/pi-go/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/dimetron/pi-go.svg)](https://pkg.go.dev/github.com/dimetron/pi-go)
[![Go Version](https://img.shields.io/github/go-mod/go-version/dimetron/pi-go)](go.mod)
[![License](https://img.shields.io/github/license/dimetron/pi-go)](LICENSE)
[![Release](https://img.shields.io/github/v/release/dimetron/pi-go?logo=github&label=latest)](https://github.com/dimetron/pi-go/releases)
[![codecov](https://codecov.io/gh/dimetron/pi-go/graph/badge.svg)](https://codecov.io/gh/dimetron/pi-go)
[![GitHub stars](https://img.shields.io/github/stars/dimetron/pi-go?style=social)](https://github.com/dimetron/pi-go)
[![GitHub issues](https://img.shields.io/github/issues/dimetron/pi-go)](https://github.com/dimetron/pi-go/issues)

A terminal-based coding agent built on [Google ADK Go](https://adk.dev/). It connects to multiple LLM providers, runs
sandboxed tools, integrates LSP, and ships with a process-based subagent system.

![pi-go TUI](docs/screen/pi-go.gif)

## Features

- **Multi-provider LLM** — Claude (Anthropic), GPT/O-series (OpenAI), Gemini (Google), Mistral, Grok (xAI), Azure OpenAI, OpenRouter, OpenCode, and Ollama (local or cloud) for models
- **Sandboxed tools** — read, write, edit, shell, grep, find, tree, and git operations. All tools are restricted to the project directory via `os.Root`.
- **Interactive TUI** — Bubble Tea v2 with Markdown rendering (Glamour), slash commands, and theming
- **Session persistence** — JSONL append-only event logs with branching, compaction, and resume
- **Model roles** — Named configurations (default, smol, slow, plan, commit) selectable via CLI flags
- **Subagents** — Process-based multi-agent system with types: explore, plan, designer, reviewer, task, quick_task
- **LSP** — JSON-RPC client for Go, TypeScript/JS, Python, Rust, and Java, with auto-format and diagnostics hooks
- **AI Git tools** — Repository overview, file diffs, hunk parsing, and LLM-generated conventional commits (`/commit`)
- **RPC server** — Unix socket JSON-RPC 2.0 for IDE/editor integration
- **Memory Palace** — 4-layer contextual memory with SQLite storage, keyword search (SQLite FTS5, BM25), optional semantic search through Ollama, temporal knowledge graph, and project/conversation miners
- **Extensions** — Hooks (shell callbacks), skills (`.SKILL.md` instructions), and Model Context Protocol (MCP) servers
- **Plugin marketplaces** — Install skill bundles from any Claude Code-compatible plugin marketplace, with version tracking and updates (`pi plugin`)
- **Skills audit** — Security scanning for hidden Unicode characters, BiDi attacks, and supply-chain threats in skill files (`pi audit`)

## Architecture

```
cmd/pi/             Entry point — CLI parsing, output mode selection
internal/
├── agent/          ADK agent setup, retry logic, runner
├── cli/            Cobra CLI flags, output modes (interactive, print, json, rpc)
├── config/         Global and project config (roles, hooks, MCP, themes)
├── audit/          Security scanner for skills (hidden Unicode, supply-chain threats)
├── extension/      Hooks, skills, MCP server integration
├── plugin/         Plugin marketplaces — manifests, registry, install/update
├── lsp/            LSP JSON-RPC client, language registry, manager, hooks
├── palace/         Memory Palace — drawers, layers, KG, miners, embedder, search
├── provider/       LLM providers implementing genai model interface
├── rpc/            Unix socket JSON-RPC 2.0 server
├── session/        JSONL persistence, branching, compaction
├── subagent/       Process spawner, orchestrator, concurrency pool
├── tools/          Sandboxed tools (read, write, edit, bash, grep, find, git, lsp)
└── tui/            Bubble Tea v2 UI, slash commands, commit workflow
```

### Request flow

```
User input → CLI → Agent → LLM provider → Tool calls → Sandbox → Response → TUI
                     ↕           ↕            ↕
              Session store   Palace       LSP servers
              (JSONL events)  (memory,   (format, diagnostics)
                              KG, search)
```

See [ARCHITECTURE.md](ARCHITECTURE.md) for detailed documentation.

## Installation

### Quick install (recommended)

**macOS / Linux**

```bash
curl -fsSL https://raw.githubusercontent.com/dimetron/pi-go/main/scripts/install.sh | bash
```

This script detects your OS/arch, downloads the latest release binary, checks it against the release's `checksums.txt`, and installs it to `~/.local/bin` (override with `INSTALL_DIR`).

**Alpine Linux (musl)**

```sh
wget -qO- https://raw.githubusercontent.com/dimetron/pi-go/main/scripts/install.sh | sh
```

The same script, without needing `bash` or `curl`. Run as root it installs the
release's `.apk` package, which also pulls in `bash` and `git`; as another user,
or with `INSTALL_DIR` set, it installs the plain binary. The Linux binaries are
statically linked, so the regular `linux` archives run on musl too. Releases up
to v0.5.0 have no `.apk` and need glibc.

To install a downloaded package by hand (it is not signed with an apk key, hence
the flag):

```sh
apk add --allow-untrusted ./pi-go_<version>_linux_amd64.apk
```

**Windows**

```powershell
powershell -NoProfile -Command "iwr https://raw.githubusercontent.com/dimetron/pi-go/main/scripts/install.ps1 -UseBasicParsing | iex"
```

Or, from a checkout:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/install.ps1
```

Installs `pi.exe` to `%LOCALAPPDATA%\Programs` and adds that directory to your
user `PATH`. Restart the terminal afterwards so the new `PATH` is picked up.
Runs on Windows PowerShell 5.1 (built into Windows 10/11) and PowerShell 7+;
`windows/amd64` only. Set `GITHUB_TOKEN` if you hit the GitHub API rate limit
while it resolves the latest release.

The installer checks the download against the release's `checksums.txt` and
refuses to install on a mismatch. That catches a corrupted or swapped archive,
but not a substituted release — `checksums.txt` travels the same path as the
archive. Run `pi verify` afterwards for the provenance check that does answer
that question — see [Verifying a release](#verifying-a-release).

Windows machines without `bash.exe` on `PATH` — a stock Windows install has
none — run agent commands through `powershell.exe` instead, so write PowerShell
syntax in prompts: `;` or a newline rather than `&&`. Installing
[Git for Windows](https://git-scm.com/download/win) puts a `bash` on `PATH` and
restores the bash behaviour.

### NixOS / Nix

The repository includes a flake that builds `pi-go` reproducibly and exposes a
NixOS module. To install it in a NixOS configuration, add the repository as an
input:

```nix
# flake.nix
{
  inputs.pi-go.url = "github:dimetron/pi-go";

  outputs = { self, nixpkgs, pi-go, ... }: {
    nixosConfigurations.my-host = nixpkgs.lib.nixosSystem {
      system = "x86_64-linux";
      modules = [
        ./configuration.nix
        pi-go.nixosModules.default
      ];
    };
  };
}
```

Enable it in `configuration.nix`:

```nix
{ programs.pi-go.enable = true; }
```

Then rebuild with `sudo nixos-rebuild switch --flake .`. For a one-off use,
run `nix run github:dimetron/pi-go` or install it into a profile with
`nix profile install github:dimetron/pi-go`.

### go install

```bash
go install github.com/dimetron/pi-go/cmd/pi@latest
```

Make sure your `GOPATH/bin` is in your `PATH`. The binary will be installed as `pi`.

### Build from source

```bash
git clone https://github.com/dimetron/pi-go.git
cd pi-go
go install ./cmd/pi
```

### Pre-built binaries

Download the latest release for your platform from the [Releases page](https://github.com/dimetron/pi-go/releases).

### Verifying a release

`pi verify` checks the running binary against the attestations published for
it, with no other tooling required:

```bash
pi verify                                     # the running binary
pi verify ./pi                                # a specific file
pi verify pi-go_1.2.3_linux_amd64.tar.gz      # a downloaded archive, before extracting
pi verify --json                              # machine-readable
pi verify --sbom > sbom.spdx.json             # print the attested SBOM document
```

```
/usr/local/bin/pi
  sha256:abd70659b49183320320426af4abf34555b031e432aff27afbdbf1be39e1ecff

  ✓ build provenance
      repository  github.com/dimetron/pi-go
      workflow    .github/workflows/release.yml@refs/tags/v1.2.3
      commit      4086645aa1f2c3d4e5f60718293a4b5c6d7e8f90
      run         https://github.com/dimetron/pi-go/actions/runs/1234/attempts/1
      signer      https://github.com/dimetron/pi-go/.github/workflows/release.yml@refs/tags/v1.2.3
      signed      2026-08-21T12:00:00Z

  ✓ SBOM
      format      SPDX 2.3
      packages    192
      ecosystems  golang 180, github 12
      signer      https://github.com/dimetron/pi-go/.github/workflows/release.yml@refs/tags/v1.2.3
      signed      2026-08-21T12:00:00Z
```

The check starts from the file's SHA-256 and nothing else — the version
compiled into the binary, the name it was installed under and the URL it came
from are all attacker-controlled. That digest is looked up in GitHub's
attestations API and the returned [Sigstore](https://www.sigstore.dev/) bundles
are verified against the public-good Sigstore trust root: certificate chain,
Rekor transparency-log inclusion, signed certificate timestamp, and a
certificate identity that must name **this repository's release workflow,
running on a tag**. A signature from any other workflow, branch or repository
is rejected.

A binary you built yourself has no attestation and reports as unverified. That
is the expected answer, not a failure.

Verification needs network access. The Sigstore trust root is cached in
`~/.pi-go/sigstore` after the first run.

#### Verifying with the GitHub CLI

The same attestations are readable by `gh`, if you would rather not trust the
binary to vouch for itself:

```bash
gh attestation verify ./pi --repo dimetron/pi-go

# SBOM attestation. The predicate type carries the SPDX version syft emitted.
gh attestation verify ./pi --repo dimetron/pi-go \
  --predicate-type https://spdx.dev/Document/v2.3
```

#### What is attested, and what is published

The release archives, the `.apk` packages **and the raw binaries inside them** are
attestation subjects. `scripts/install.sh` extracts the binary and puts it on your PATH, so
the archive digest is not the digest you end up running; attesting only the
archive would leave the installed binary unverifiable. The binaries themselves
are not published as release assets — the digest is all verification needs.

Each release publishes SBOMs as assets, in SPDX JSON:

- `pi-go_<version>_<os>_<arch>.tar.gz.sbom.json` — cataloged by syft from the
  contents of that specific archive.
- `pi-go_<version>_sbom.spdx.json` — the aggregate SBOM cataloged from the
  source tree, and the one the SBOM attestation binds to. It covers the Go
  module graph, which is the same across every platform in the build matrix,
  plus the pinned GitHub Actions the release itself was built with.

Regenerate the aggregate SBOM locally with `make sbom` (requires
[syft](https://github.com/anchore/syft)).

## Requirements

- Go 1.27+
- At least one LLM provider API key or a running Ollama instance

## API keys

Set the API key for your provider as an environment variable. The provider is inferred from the model name, so `--model` is usually the only routing you need.

| Provider | Model prefix | API key env var | Base URL env var |
|---|---|---|---|
| Anthropic | `claude-*` | `ANTHROPIC_API_KEY` (or `ANTHROPIC_AUTH_TOKEN`) | `ANTHROPIC_BASE_URL` |
| OpenAI | `gpt-*` | `OPENAI_API_KEY` | `OPENAI_BASE_URL` |
| Google Gemini | `gemini-*` | `GEMINI_API_KEY` (or `GOOGLE_API_KEY`) | `GEMINI_BASE_URL` |
| Mistral | `mistral-*`, `magistral-*` | `MISTRAL_API_KEY` | `MISTRAL_BASE_URL` |
| xAI (Grok) | `grok-*` | `XAI_API_KEY` | `XAI_BASE_URL` |
| OpenRouter | `openrouter/<model>` | `OPENROUTER_API_KEY` | `OPENROUTER_BASE_URL` |
| agentgateway | `agentgateway/<model>` | none (optional `AGENTGATEWAY_API_KEY`) | `AGENTGATEWAY_BASE_URL` (default `http://localhost:4000`) |
| Azure OpenAI | `azure/<deployment>` | `AZUREOPENAI_API_KEY` | — |
| OpenCode | `opencode/<model>` | `OPENCODE_API_KEY` | `OPENCODE_BASE_URL` |
| Ollama (local) | `ollama/<model>` | none | `OLLAMA_HOST` (default `http://localhost:11434`) |
| Ollama Cloud | `<model>:cloud` | `OLLAMA_API_KEY` | `https://api.ollama.com`, or the local daemon when no key is set |

```bash
export ANTHROPIC_API_KEY="sk-ant-..."
export OPENAI_API_KEY="sk-..."
export GEMINI_API_KEY="..."
export MISTRAL_API_KEY="..."     # optional — only if you use Mistral models
export XAI_API_KEY="..."         # optional — only if you use Grok models
export OPENROUTER_API_KEY="..."  # optional — only if you use OpenRouter models
export OPENCODE_API_KEY="..."
export OLLAMA_API_KEY="..."   # optional — only to reach Ollama Cloud directly
```

A name with no recognized prefix is rejected rather than guessed at — reach for the `ollama/` prefix or the `:cloud` suffix to name an Ollama model explicitly.

To configure a provider interactively instead of exporting the variable yourself:

```bash
pi setup
```

The wizard asks which provider to use, for its API key, and which model should
be the default. It writes the key to `~/.pi-go/.env` and the provider and model
to the `default` role in `~/.pi-go/config.json` — the same places a hand-exported
variable and a hand-edited config land. Providers that need no credential
(Ollama, agentgateway) skip the key step; providers pi-go has no offline catalog
for (Ollama, agentgateway, Azure, OpenCode) have their model typed in, since only
you know what your daemon or deployment serves.

A `:cloud` tag names a model, not a destination. With `OLLAMA_API_KEY` set the
request goes straight to `api.ollama.com`; without one it goes to the local
daemon, which has served cloud models on your `ollama signin` identity since
Ollama 0.12 — so `pi --model deepseek-v3.1:671b-cloud` works with no key at all.
The `ollama/` prefix always means the local daemon, tag notwithstanding, and an
explicit `OLLAMA_HOST` overrides both.

## Build

```bash
make build      # build the pi binary
make test       # run unit tests
make lint       # golangci-lint (vet, staticcheck, errcheck, …)
make e2e        # run E2E integration tests
make clean      # remove binary
```

## Usage

```bash
# Default interactive mode
pi

# Select a model by prefix
pi --model claude:sonnet
pi --model openai:gpt-4o
pi --model gemini:gemini-2.5-pro
pi --model mistral-large-latest
pi --model grok-4.6
pi --model azure/my-gpt5-deployment
pi --model openrouter/google/gemini-3.7-flash
pi --model ollama/gemma4:12b-mlx
pi --model opencode/kimi-k3
pi --model agentgateway/deepseek-v4-flash:0731-cloud
pi --model minimax-m3:cloud # automatically detect ollama if :cloud

# Use model roles
pi --smol          # fast, cheap model
pi --slow          # most capable model
pi --plan          # planning-oriented model

# Additional options
pi --continue      # continue last session
pi --session <id>  # resume specific session
pi --system "..." # custom system instructions
pi --url "..."    # custom API endpoint URL

# Bound a run
pi --max-steps 40  # model calls one prompt may use (default 500; negative: unlimited)
pi --background-timeout 5m  # print/JSON: how long to wait for background subagents (default 20m)

# Non-interactive modes
pi --mode print "explain this codebase"
pi --mode json "list all TODO comments"
pi --mode json --json-deltas full "..."      # one event per model chunk, not per sentence
pi --mode socket --socket /tmp/pi-go.sock  # JSON-RPC 2.0 over a Unix socket
pi --mode rpc                              # pi-compatible NDJSON over stdio (for pi-acp)
```

### JSON mode

`--mode json` writes one JSON object per line to stdout. Streamed assistant text
is grouped by sentence, so one `text_delta` carries a whole sentence rather than
a single SSE chunk — a three-sentence reply is 5 lines instead of 76, and the
`delta` fields still concatenate to exactly the reply. Concatenate `delta` to
reconstruct the text; that is how every consumer uses it.

```
{"type":"message_start","agent":"pi","role":"model","session_id":"..."}
{"type":"thinking_delta","agent":"pi","delta":"..."}
{"type":"text_delta","agent":"pi","delta":"Go is a compiled language. "}
{"type":"tool_call","agent":"pi","tool_name":"bash","tool_input":{...}}
{"type":"tool_result","agent":"pi","tool_name":"bash","content":"{...}"}
{"type":"message_end"}
```

### Slash commands

| Command         | Description                                              |
|-----------------|----------------------------------------------------------|
| `/help`         | Show available commands                                  |
| `/model`        | Switch model or role mid-conversation; `/model switch [provider]` picks from a provider's live model list, `/model provider` picks the provider first |
| `/session`      | List and switch sessions                                 |
| `/branch`       | Create a conversation branch                             |
| `/commit`       | Generate and apply a git commit                          |
| `/compact`      | Compact session history                                  |
| `/undo`         | Restore the files to before the last turn; `/undo redo` reverses it (see below) |
| `/agents`       | Show running subagents                                   |
| `/history`      | Show command history                                     |
| `/plan`         | Start a Plan-Driven Development (PDD) session (auto-resumes if a spec exists) |
| `/run`          | Execute a spec with task agent                           |
| `/goal`         | Set an objective and keep taking turns until it is met (see below) |
| `/skill-create` | Create a new skill                                       |
| `/skill-list`   | List available skills                                    |
| `/skill-load`   | Reload skills from disk                                  |
| `/memory`       | Memory Palace commands (see below)                       |
| `/audit`        | Scan skills for hidden Unicode threats                   |
| `/clear`        | Clear conversation                                       |
| `/exit`         | Exit the agent                                           |

### Step budget

One prompt may use at most `--max-steps` model calls (config key `maxSteps`,
default 500; a negative value is unlimited). The budget counts every model call
of that prompt, including retries and recovery passes. On the last step the
model is asked to report where it got to and any tool call it makes is dropped,
so the run ends with a written answer instead of being cut off. This is the same
in the TUI, print, JSON, RPC and ACP/A2A modes. A prompt you type while a turn
is running reaches the model at its next step without cancelling the tools that
are running; Esc still cancels at once.

### The todo list

The agent keeps a task list with the `todo` tool. Each call replaces the whole
list, the sidebar shows it, and the list is the last `todo` result of the
session, so `--continue` and branches bring it back with no extra file.

### Undo: file checkpoints

Before each prompt you type, pi snapshots the project's files into a git
directory of its own under the session (`~/.pi-go/sessions/<id>/checkpoint`),
leaving your index, branches and history alone. The snapshot includes untracked
files and whatever `bash` changed, and skips ignored files.

`/undo` lists the files it would change, asks for confirmation (Enter restores,
Esc cancels), restores the files, and tells the model on its next turn that they
were restored. `/undo redo` returns to the state before the last `/undo`. It
refuses while a turn is running.

- Restoring **deletes files created since the checkpoint**, including files you
  made yourself in an editor; the list shows them before you confirm.
- Nested repositories and submodules are not covered, and untracked files over
  2 MiB are left out; pi says so once. The store is off, with one notice, when
  the project is your home or root directory, is not a git repository, or is
  too large. An untracked, un-ignored secret *is* copied into the store.
- The store reads the project's own git objects instead of copying them. If a
  `git gc` removed one that a checkpoint needs, `/undo` says so and changes
  nothing.
- A first snapshot that takes over 5 seconds is skipped and tried again on the
  next prompt; after three such failures checkpoints are off for the session.
- Checkpoints are taken by the TUI. Print, JSON, RPC and ACP/A2A runs take none.

### Subagent results

Each agent a `subagent` call runs returns:

- `status`: `answered`, `failed`, or `stopped` (cut off by a time limit or a kill, so
  the result is partial).
- `summary` and `result`: the first paragraph of the answer, and the answer. A
  result cut to the output cap has its whole text at `full_output_path`.
- `files_changed`: the paths the child asked its write and edit tools to change.
- `usage`: the child's token usage, also counted against the parent session.
- `session_id`, `duration` and, on failure, `error`.

ACP and codex subagents report no `usage` or `files_changed`.

Subagents do not nest by default: a child has no `subagent` tool.
`PI_SUBAGENT_MAX_DEPTH` changes the limit (default 1; 0 turns subagents off).

### Background subagents

The `subagent` tool can start an agent with `background: true`: it returns a
handle at once and the model keeps working. When the agent finishes, its result
reaches the model as a message marked as subagent output (another model's text,
to weigh, not to obey). `{action: "list"}` shows the runs and
`{action: "stop", handle: "<handle>"}` (or `"all"`) stops them. Stopping or
exiting pi kills every child's process group (a pi killed with SIGKILL can leave
children behind).

How a result is delivered depends on the front end:

- **TUI, RPC (`--mode rpc`)**: a follow-up turn, started when the model is idle.
- **Print and JSON**: pi waits for the children after the turn ends, for at most
  `--background-timeout` (default: the subagent absolute timeout, 20m), then
  stops them. Each result runs as a further turn of the same run.
- **ACP, A2A and the socket server**: a prompt is a request, so a result that
  arrives between prompts is held and put in front of the next prompt.

A subagent call counts as read-only, and runs in parallel with other read-only
calls, when the agent it names cannot change your files (a worktree agent, or
one whose `tools` list has no `write`, `edit` or `bash`). Every other batch that
contains a mutating call runs one call at a time, in order.

### Behaviour changes in the agent core

Every front end now runs prompts through one run session, so these hold in the
TUI, print, JSON, RPC, socket, ACP and A2A modes alike:

- A prompt sent while a turn is running is queued (or steers the turn); it never
  starts a second writer.
- A transient provider error is retried, a context overflow compacts once and
  resumes, and a looping model gets a recovery prompt (at most twice).
- A reply cut off at the output limit runs no tool call and continues once.
- A batch with a mutating tool call runs sequentially, in call order.
- `permissions` rules apply to every tool call (see Permission rules); with no
  rules configured nothing changes.
- Exit, Ctrl-C and `Stop` kill background subagents.

### Goals: work that outlives a turn

`/goal <objective>` sets a session objective and starts a loop: when a turn ends
with the goal still active, the next turn starts automatically, until the agent
calls the `goal_complete` tool or the cycle budget runs out.

```
/goal keep the tests green after every refactor
```

The objective is injected into the system prompt as a `# Current Goal` section,
persisted in the session's `meta.json`, and shown in the status bar with the cycle
it has reached (`goal 2/8: keep the tests green…`).

The loop is bounded, and every bound is a deliberate choice:

- **Cycles.** 8 by default, overridable with `PI_GOAL_MAX_CYCLES`. Hitting the
  budget stops the loop and leaves the objective active, so `/goal resume`
  continues it rather than making you retype it.
- **`goal_complete`.** The agent ends the loop by calling this tool with the
  cycle number the prompt names. A report that names another cycle is rejected,
  so a turn that started before the goal was set cannot close it.
- **Esc.** Stops the loop. The objective stays active — press `/goal resume` to
  continue.
- **A prompt you type.** Runs before the next automatic cycle, so what you say
  about the work reaches the agent before it spends another turn on it.

`/goal pause` stops the loop and keeps the objective; `/goal clear` drops it. A
goal is per-session and survives `--continue`, though resuming never restarts the
loop on its own.

### Installing a single skill

When you want one specific skill rather than a whole plugin bundle, install it
straight from its repository:

```bash
# Install one skill from a repository
pi skills add humanlayer/skills --skill show-me

# Install every skill the repository offers
pi skills add humanlayer/skills

# See and remove what is installed
pi skills list
pi skills remove show-me
```

| Command                            | Description                                                    |
|------------------------------------|----------------------------------------------------------------|
| `pi skills add <source>`           | Install skills from a repository or local directory            |
| `pi skills add <source> --skill x` | Install only skill `x` (repeatable, or comma-separated)        |
| `pi skills add <source> --force`   | Replace a skill that is already installed                      |
| `pi skills list`                   | List installed skills with their descriptions                  |
| `pi skills remove <skill>...`      | Remove installed skills                                        |

`<source>` accepts the same forms as a plugin source: a GitHub shorthand
(`owner/repo`), a git URL, or a local directory. Skills are found under
`skills/<name>/SKILL.md` and `.pi-go/skills/<name>/SKILL.md`, so the same
repositories work for both mechanisms.

Installed skills live in `~/.pi-go/skills/<name>/` and are loaded in every
session, outranking a bundled or plugin skill with the same name. Bundled files
(`references/`, `scripts/`, …) are copied along with `SKILL.md`. An existing
skill is never overwritten without `--force`, so an install cannot silently
replace a skill you edited by hand.

### Plugin marketplaces

Install skill bundles from a **plugin marketplace**. pi-go reads the same
`.claude-plugin/marketplace.json` manifest other coding agents use, so existing
marketplaces work unchanged:

```bash
# Register the Superpowers marketplace
pi plugin marketplace add obra/superpowers-marketplace

# Install a plugin from it
pi plugin install superpowers@superpowers-marketplace

# See what is installed
pi plugin list
```

| Command                                          | Description                                             |
|--------------------------------------------------|---------------------------------------------------------|
| `pi plugin marketplace add <source>`             | Register a marketplace (GitHub `owner/repo`, git URL, or local directory) |
| `pi plugin marketplace list`                     | List registered marketplaces                            |
| `pi plugin install <plugin[@marketplace]>`       | Install a plugin and make its skills available          |
| `pi plugin list`                                 | List installed plugins, versions, and commits           |
| `pi plugin update [plugin]`                      | Update one plugin, or all of them                       |
| `pi plugin uninstall <plugin>`                   | Remove a plugin and its files                           |

Installed plugins live in `~/.pi-go/plugins/`, and their skills are discovered
automatically. **Plugin skills have lower precedence than your own**: a skill in
`~/.pi-go/skills` or `.pi-go/skills` with the same name always wins, so
installing a plugin can never silently replace a skill you wrote or customized.

Sources may be a GitHub shorthand (`owner/repo`), a full git URL, or a local
directory. Plugin names come from the marketplace manifest, which is untrusted
input, so they are validated before being used as directory names.

### Memory Palace

A 4-layer contextual memory system that gives the agent persistent awareness across sessions.

**Layers:**

| Layer | Name | Description |
|-------|------|-------------|
| L0 | Identity | Static identity file |
| L1 | Essential Story | Top-15 drawers by importance, injected into system prompt |
| L2 | On-Demand Recall | Context-filtered drawer chunks |
| L3 | Search | Keyword (FTS5/BM25) search, plus semantic search when Ollama is available |

**CLI commands:**

```bash
# Setup
ollama pull embeddinggemma       # optional: enables semantic search
pi memory init [dir]             # create palace.db + generate mempalace.yaml

# Ingest
pi memory mine <dir>             # mine source files into drawers
pi memory mine --convos <dir>    # mine conversation files (JSONL/text)

# Query
pi memory status                 # palace overview (drawers, wings, rooms, KG)
pi memory search <query>         # keyword search, plus semantic with Ollama
pi memory wake-up                # print L0+L1 context for system prompt
pi memory recent [project]       # recent memory observations

# Knowledge Graph
pi memory kg query <entity>      # query triples involving an entity
pi memory kg add <s> <p> <o>     # add a fact triple
pi memory kg timeline <entity>   # chronological timeline of facts
```

**Embeddings** come from a local [Ollama](https://ollama.com) daemon. Without one,
search still works by keyword. `pi memory mine` stops if Ollama is unavailable, so
that semantic search is not lost by accident; to index for keyword search only, set
this in `~/.pi-go/config.json`:

```json
{ "palace": { "keyword_only": true } }
```

Turning it off again and re-running `pi memory mine` adds the missing embeddings.

**Configuration** via `mempalace.yaml` in the project root:

```yaml
wing: my-project
rooms:
  - name: auth
    patterns: ["internal/auth/**"]
    keywords: [jwt, token, session]
  - name: api
    patterns: ["internal/api/**"]
    keywords: [handler, endpoint, route]
```

When the Palace is enabled, the agent also gains tool access: `palace-search`, `palace-add-drawer`, `palace-kg-query`, `palace-kg-add`, `palace-diary-write`, `palace-traverse`, and more.

### Security audit

```bash
# Scan all skill files for hidden Unicode characters
pi audit

# Scan with verbose output (include info-level findings)
pi audit -v

# Output as JSON for CI pipelines
pi audit --format json --output report.json

# Auto-remove dangerous characters (creates .bak backups)
pi audit --strip

# Preview what would be removed
pi audit --strip --dry-run

# Scan a specific file
pi audit --file path/to/SKILL.md
```

Skills are automatically scanned on load — skills with critical findings (Unicode tags, BiDi overrides, variation selector attacks) are blocked from loading.

## Configuration

Pi reads configuration from `~/.pi-go/config.json` (global) and `.pi-go/config.json` (project-local):

- **Model roles** — Map role names to specific model strings
- **Hooks** — Shell commands triggered on tool events (e.g., post-write formatting) or before a turn ends (e.g., run the tests)
- **MCP servers** — External tool servers via Model Context Protocol
- **Themes** — Terminal color schemes via `theme` config field
- **Base URLs** — Per-provider endpoints via the `baseURLs` field

### Project configuration needs your approval

A project's `.pi-go/.env`, `.pi-go/config.json` and `.pi-go/mcp.json` can run
commands (hooks, stdio MCP servers) and decide where your API keys are sent
(base URLs, environment). They arrive with a cloned repository, so pi applies
them only after you approve them:

```bash
pi trust            # show what this project's files would do, and approve them
pi trust --list     # everything you have approved, and whether it changed since
pi trust --revoke   # withdraw approval for this project
```

Started in a terminal, pi asks on first use: `y` remembers the answer, `o`
applies the files for this run only, anything else ignores them. Approval is
tied to each file's content, so pi asks again when a file changes. Without a
terminal (print/JSON mode, an editor integration, a subagent) unapproved files
are skipped and a notice on stderr says so.

For containers and CI, where the working tree is your own deployment, set
`PI_TRUST_PROJECT=1`. Your own `~/.pi-go` files are never gated.

### Permission rules

The `permissions` key in `~/.pi-go/config.json` (and in a project
`.pi-go/config.json` you have approved) lists rules that allow, ask about or
deny tool calls:

```json
"permissions": [
  {"effect_class": "exec",     "match": "git push*", "action": "ask"},
  {"effect_class": "fs-write", "match": "**/.env*",  "action": "deny"}
]
```

A rule names an `effect_class` (`fs-read`, `fs-write`, `exec`, `net`,
`subagent`) or a single `tool`, an optional `match` and an `action`. `match` is
compared with the call's subject: the path for file tools (`write` and `edit`
both fall under `fs-write`), the command for `bash`, the query or URL for
network tools, the agent name for `subagent`. Paths are made absolute and
symlinks are resolved before matching; `**` spans directories, and matching
ignores case on macOS and Windows. Rules apply in order, user rules then
project rules, and the last match wins. A user `deny` is final: no project rule
can undo it. A call no rule matches is allowed. A project's rules apply only
once you have approved its config (see above).

`ask` prompts you, one question at a time. Answering "always" saves an allow
for that exact tool and path or command in `~/.pi-go/permissions.json`; it
settles later `ask` rules but never overrides a `deny`. The file tools cannot
read or write that file. Without an interactive approver an `ask` is a refusal.
A malformed rule (an unknown field, class or action) stops pi at startup with a
message naming the rule.

Who can answer an `ask`:

- **TUI**: a prompt in the transcript. `y` allows once, `a` always, `n` or Esc
  denies; the turn stays paused until you answer or cancel it.
- **ACP** (editors): the client's permission dialog (`session/request_permission`)
  with allow once, allow always and deny.
- **A2A, `--mode rpc`, the socket server, print and JSON**: nobody can answer, so
  every `ask` is a denial. Use `allow` or `deny` rules there. (A2A could pause a
  task in `input-required`, but a tool call cannot be suspended across it yet.)
- **Subagents** load the same rules and have no approver, so `ask` denies there too.

**Rules are a guard against mistakes, not a sandbox.** They see only what a
tool call's arguments say. A `bash` command that redirects output
(`echo x > .env`) writes a file no `fs-write` rule sees, and a rule on one
command does not stop another program from doing the same thing. ACP and codex
subagents run their own tools outside pi-go's tool layer, so these rules do not
cover them.

### Provider base URLs

Self-hosted or LAN endpoints can be declared in config instead of exported in every shell:

```json
{
  "roles": {
    "default": { "model": "ollama/gemma-4-e4b:latest", "provider": "ollama" }
  },
  "baseURLs": {
    "ollama": "http://192.168.1.10:11434"
  }
}
```

Precedence is `--url` flag, then environment variable, then `baseURLs` config. The matching env vars are
`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`, `GEMINI_BASE_URL`, `MISTRAL_BASE_URL`, `XAI_BASE_URL`, `OPENROUTER_BASE_URL`, `OPENCODE_BASE_URL`, and `OLLAMA_HOST`. A per-shell or
CI override still takes effect. An empty env var does not mask a configured value.

### Ollama generation tuning

Ollama's per-request options are left at the server's own defaults, except for an
output cap. Each knob below is opt-in: unset means the option is not sent at all,
so Ollama's default stays in force. An unparseable value is ignored rather than
fatal — a typo in an env var should not take down an otherwise healthy session.

| Env var | Ollama option | Ollama default | Purpose |
|---|---|---|---|
| `PI_OLLAMA_NUM_PREDICT` | `num_predict` | unlimited | Max tokens generated per turn. Pi defaults this to `16384`; `0` or less removes the cap. |
| `PI_OLLAMA_REPEAT_PENALTY` | `repeat_penalty` | `1.1` | How strongly repeated tokens are penalised. `1.0` disables. |
| `PI_OLLAMA_REPEAT_LAST_N` | `repeat_last_n` | `64` | How many recent tokens the penalty looks back over. `0` disables, `-1` uses the full context. |
| `PI_OLLAMA_PRESENCE_PENALTY` | `presence_penalty` | `0.0` | Flat penalty for tokens already used. |
| `PI_OLLAMA_FREQUENCY_PENALTY` | `frequency_penalty` | `0.0` | Penalty scaled by how often a token was used. |

These matter for models prone to repetition collapse, where a turn stops making
progress and restates the same phrase until it hits a limit. `num_predict` only
bounds how far such a turn runs; it does not stop it degenerating. The penalty
window is the knob that targets the cause, and the default window is narrow:
Ollama penalises repeats across the last 64 tokens only, while observed
degenerate turns cycle on phrases of roughly 25–55 tokens, so a full cycle can
fall outside the window the penalty can see.

```bash
# Widen the repetition window and penalise repeats harder.
export PI_OLLAMA_REPEAT_LAST_N=512
export PI_OLLAMA_REPEAT_PENALTY=1.2
```

Both apply to local Ollama and Ollama Cloud — they share one request path. Raising
these trades diversity for repetition control, and a value that helps one model can
degrade another, so tune per model rather than setting them globally.

### Web search

The `web_search` tool lets the agent look up things that are not in the
repository — a library's current release, a recent API change, an error message
it has not seen before.

**Off by default.** It needs a backend that is frequently absent, so a session
without one would advertise a tool the model calls and then fails on:

```
web_search  error: Post "https://ollama.com:443/api/web_search": net/http: TLS handshake timeout
```

Turn it on with the flag, or with the environment variable:

```bash
pi --web-search-enabled "what changed in the latest Ollama release?"   # flag
PI_WEB_SEARCH=1 pi "what changed in the latest Ollama release?"        # env
```

Prefer `PI_WEB_SEARCH` when subagents matter: a subagent runs as a child `pi`
process whose command line carries only model, url, headers and `--lsp`, so a
flag does not reach it, while the `PI_` prefix is forwarded to every child.

It uses one of two Ollama endpoints, tried in order:

1. **A local daemon** (`OLLAMA_HOST`, default `http://localhost:11434`), on
   `/api/experimental/web_search`. No key is needed: the daemon searches using
   the identity from `ollama signin`. This path spends no quota, so it is tried
   first.
2. **`https://ollama.com/api/web_search`**, when `OLLAMA_API_KEY` is set. This is
   the fallback for environments with no daemon — CI runners, dev containers, VS
   Code remotes. It draws on the account's monthly search quota.

With neither available, the tool returns that as an ordinary result naming what
to set, rather than failing the turn.

The two endpoints are different *paths*, not the same path on two hosts, which is
why pi-go calls them directly instead of through the Ollama Go SDK: the SDK's
`WebSearchExperimental` posts to `/api/experimental/web_search`, which 404s on
`api.ollama.com`.

Each result keeps its URL and is capped at 4000 bytes of content, so a large page
— a GitHub repository page comes back as the whole rendered README — spends a
bounded part of the context window, and the model can still fetch the full page
with `bash` when a snippet is not enough.

```bash
# Local daemon (no key needed)
pi --web-search-enabled "what changed in the latest Ollama release?"

# Headless / CI, using the cloud search API
export OLLAMA_API_KEY="..."
PI_WEB_SEARCH=1 pi "what changed in the latest Ollama release?"
```

### Custom OpenAI-compatible provider

For OpenAI-compatible APIs with model names that Pi cannot infer from a prefix, explicitly set the role provider to
`openai` and point `OPENAI_BASE_URL` at the custom endpoint:

```bash
export OPENAI_API_KEY="your-api-key"
export OPENAI_BASE_URL="https://api.example.com/v1"
```

```json
{
  "roles": {
    "default": {
      "model": "Qwen3.5-397B-A17B-FP8",
      "provider": "openai"
    }
  }
}
```

Then run Pi normally:

```bash
pi
```

You can also pass the endpoint per invocation:

```bash
OPENAI_API_KEY="your-api-key" pi --model Qwen3.5-397B-A17B-FP8 --url https://api.example.com/v1
```

When `--url` or `OPENAI_BASE_URL` is set, unknown model names are treated as custom OpenAI-compatible models. Setting
`provider: "openai"` in config avoids relying on model-prefix detection.

### MCP server integration

Pi supports the [Model Context Protocol](https://modelcontextprotocol.io/). Use it to extend the agent with external tools. Configure servers in
`~/.pi-go/config.json`:

```json
{
  "mcp": {
    "servers": [
      {
        "name": "tavily-search",
        "url": "https://mcp.tavily.com/mcp/?tavilyApiKey=${TAVILY_API_KEY}"
      },
      {
        "name": "filesystem",
        "command": "npx",
        "args": [
          "-y",
          "@modelcontextprotocol/server-filesystem",
          "/tmp"
        ]
      }
    ]
  }
}
```

Or in standalone `~/.pi-go/mcp.json` (Claude Desktop compatible format):

```json
{
  "mcpServers": {
    "tavily-search": {
      "url": "https://mcp.tavily.com/mcp/?tavilyApiKey=${TAVILY_API_KEY}"
    },
    "filesystem": {
      "command": "npx",
      "args": [
        "-y",
        "@modelcontextprotocol/server-filesystem",
        "/tmp"
      ]
    }
  }
}
```

**Supported transports:**

- **HTTP/Streamable** — `url` field for cloud-based MCP servers
- **Stdio** — `command` + `args` for local subprocess servers

**Environment variable substitution:** Pi automatically expands `${ENV_VAR}` patterns in server URLs using `.pi-go/.env`

Or manage servers from the command line instead of editing JSON:

```bash
pi mcp add superlogical --url https://www.superlogical.com/rex/community-mcp
pi mcp login superlogical        # authorize it now, ahead of any session
pi mcp list                      # what pi would load, with transport and auth state
pi mcp remove superlogical
```

`pi mcp add` writes `~/.pi-go/mcp.json` (or `.pi-go/mcp.json` in the current tree
with `--project`), in the same format other MCP clients read. Use `--command` and
repeatable `--arg` for a stdio server, `--header key=value` for extra HTTP headers,
and `--force` to replace an existing entry of the same name.

`pi mcp login` is for remote servers that want a bearer token. It runs the OAuth
authorization-code flow in your browser, validates the result by listing the
server's tools, and caches the token under `~/.pi-go/mcp-oauth`. Every later
session presents that token from the start, so an agent run never stops to ask
for a browser — and a headless run, which cannot authorize at all, finds working
credentials already on disk. Without a login the token is obtained on first
connect instead, which is fine interactively and a skip otherwise.

**Scope matters:** a project `.pi-go/mcp.json` *replaces* the global server list
rather than merging with it. `pi mcp add` warns when the file it just wrote is
shadowed by one found in the current tree; pass `--project` to add there instead.

## Editor integration

Pi can run as an Agent Client Protocol (ACP) server. Use it from any IDE that supports ACP.

### Zed

Add pi to Zed's `agent_servers` in your settings:

```json
{
  "agent_servers": {
    "pi": {
      "type": "custom",
      "command": "pi",
      "args": ["acp-server", "--model", "glm-5.2:cloud"],
      "env": {}
    }
  }
}
```

Then invoke via Zed's agent panel (`⌘⇧A` / `Ctrl+Shift+A`) and select "pi". The agent runs in the current Zed project
directory with full access to pi's tools and memory.

### JetBrains IDEs

JetBrains IDEs (IntelliJ IDEA, GoLand, PyCharm, WebStorm, …) discover ACP agents
from `~/.jetbrains/acp.json`. Add pi under `agent_servers`:

```json
{
  "agent_servers": {
    "Pi-Go": {
      "command": "pi",
      "args": ["acp-server", "--model", "agentgateway/ollama/glm-5.3-flash:cloud"]
    }
  }
}
```

Restart the IDE so it picks up the file, then open the AI Assistant / agent panel and select "Pi-Go". The agent runs in
the current project directory. `pi acp-server` accepts `--model` plus `--url`, `--header key=value` (repeatable) and
`--insecure`; with no `--model` it falls back to `glm-5.2:cloud`.

### VS Code

The `vscode/` directory contains a VS Code extension that drives pi-go over
ACP, surfacing it as a native agent in VS Code's Chat/Agent Sessions UI. See
[vscode/README.md](vscode/README.md) for installation and usage.

### Sessions survive the server

Every ACP session's transcript is written to the same store the terminal uses
(`~/.pi-go/sessions/<session-id>/`, or `$PI_SESSIONS_DIR`), keyed by the ACP
session id. The server implements the protocol's session lifecycle on top of it:

| Method | What pi does |
|---|---|
| `session/load` | Replays the stored transcript to the client, then continues it |
| `session/resume` | Continues the transcript without replaying it |
| `session/list` | Lists stored sessions, newest first, optionally filtered by `cwd` |

So an editor can restart pi — or the machine — and pick a thread up where it
left off, and `pi --session <id>` reopens the same conversation from the terminal.

### Conformance

`pi acp-server` speaks ACP **v1**. To check it against the protocol independently,
run the upstream [ACP Test Compatibility Kit](https://github.com/agentclientprotocol/acp-tck)
against the built binary:

```bash
# from a checkout of github.com/agentclientprotocol/acp-tck
uv run acp-tck --protocol-version 1 \
  --agent-cwd /tmp/acp-tck-wd --timeout 90 --test-timeout 300 \
  -- /path/to/pi acp-server --model <provider/model>
```

Pass `--model` with a model the machine is authenticated for: the server's default
fallback is not universally available, and an unauthenticated model surfaces as prompt
failures (`401 Unauthorized`) that look like protocol defects but are not. As of the
last run, the kit reports `VERDICT: CONFORMANT` — all mandatory requirements pass. The
skips are capability-tier checks for features pi does not advertise (`image`/`audio`
prompts, `session/delete`, `session/close`, `additionalDirectories`, `auth.logout`, and
`session/new` returning no `modes`/`configOptions`), which the kit correctly reports as
"not advertised" rather than a failure.

## kagent

Run pi-go as a custom agent inside [kagent](https://kagent.dev) on Agent Substrate via the A2A
adapter image. See [docs/kagent-harness.md](docs/kagent-harness.md) for the deployment guide and
`specs/kagent/` for the Dockerfile, manifests, and step-by-step deploy notes.

## License

See [LICENSE](LICENSE) for details.
