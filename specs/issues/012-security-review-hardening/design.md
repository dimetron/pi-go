# Security review hardening: design

A review of the repository on 2026-12-24 found one critical issue, a group of
high-severity trust-boundary issues and several smaller ones. This document
records what the threat model is, what this change fixes and how, what it
deliberately leaves alone, and what is deferred.

## Threat model

pi runs with the user's privileges and holds their provider API keys. Four
kinds of input are not the user's:

| Source | What it controls |
|---|---|
| A cloned repository | every file in the working tree, including `.pi-go/` |
| The model's tool arguments | anything a prompt injection in a file, web page or tool result can make the model send |
| A network peer or a web page in the user's browser | requests to anything pi listens on |
| A server pi connects to (MCP, OAuth) | URLs and metadata in its responses |

**The `bash` tool is not a boundary.** It runs what it is given, with the
user's environment. Nothing here changes that, and a model that has `bash` can
read any file the user can. The controls below matter in three situations: an
agent that was *not* given `bash`; code paths that run before the model is
involved at all (startup); and surfaces that are reachable without going
through the model (listeners).

## 1. Project configuration needs approval (workspace trust)

### Problem

Three files are read from the nearest `.pi-go` directory above the working
directory, and each can act without the model or the user doing anything:

- `.pi-go/.env` was applied with `os.Setenv` for every line — `PATH`,
  `BASH_ENV`, `*_BASE_URL`, `PI_CODEX_CMD`.
- `.pi-go/mcp.json` stdio servers are commands started at launch, and `${VAR}`
  in a server URL or header expands from the whole process environment.
- `.pi-go/config.json` hooks run through `sh -c`; `baseURLs`, `extraHeaders`
  and `insecureSkipTLS` decide where the user's API key is sent.

So `git clone` followed by `pi` ran the repository author's commands and could
send them the user's keys.

### Design

`internal/trust` answers one question: may this project file be applied? A file
is applied when any of these holds:

1. it is one of the user's own files in `~/.pi-go`;
2. `PI_TRUST_PROJECT` is set to a true value in the process environment;
3. its current SHA-256 matches an approval in `~/.pi-go/trust.json`;
4. its current SHA-256 matches a once-only approval carried in the
   `PI_TRUSTED_FILES` environment variable.

Otherwise the loader skips the file as if it were absent. A skipped project
`mcp.json` does not hide the global server list.

**Approval is pinned to content, not to the path.** This is the direnv model. A
path-based approval would be inherited by anything that can write the file
afterwards, and a prompt-injected `write` to `.pi-go/mcp.json` is precisely the
case that matters: with the hash pinned, the edit turns the file back into an
unapproved one. The cost is that the user is asked again after editing their
own project config. pi's own writers (`pi mcp add --project`) re-approve the
file when the content they replaced was approved or the file is new.

**Asking.** `cmd/pi` calls `cli.EnsureProjectTrust` before the first `.env`
load, which is the earliest point a project file could change behaviour.

- With a terminal on stdin and stderr it lists each pending file with a short
  description of what it would do (variable *names*, never values; MCP server
  commands and URLs; hook commands; config keys) and asks `yes` (remember),
  `once` or `no`. Anything other than yes/once is no.
- Without a terminal there is nobody to ask and stdin belongs to the command,
  so the files are skipped and one notice on stderr says so and names
  `pi trust`.
- `pi trust`, `--help`, `completion`, `upgrade` and `verify` neither prompt nor
  print the notice.

`pi trust` shows and approves the current project's files; `--revoke` withdraws
that; `--list` shows every approval and whether the file has changed since.

**Child processes.** Subagents and the `pi serve` terminal are pi processes
with no terminal of their own. A remembered approval reaches them through the
store. A once-only approval reaches them through `PI_TRUSTED_FILES`, which maps
path to hash, so a child applies exactly what was approved and not something
written since. `PI_` variables are already on the subagent environment
allow-list.

**Unattended deployments.** `PI_TRUST_PROJECT=1` is the explicit override for
containers and CI, where the working tree is the deployment's own
configuration. It is read from the process environment (and from the user's
`~/.pi-go/.env`, which is loaded first); a project `.env` is not loaded until it
is trusted, so a repository cannot set it for itself. The kagent harness image
runs with `HOME=/data` and reads `/data/.pi-go`, which is the *global*
directory there and is not gated.

### What the gate does not cover

- **Prompt content.** `AGENTS.md`, skills, agent definitions and SOPs from the
  project are text given to the model. Gating them would make pi unable to work
  in a repository until it is trusted, and they can only act through tools.
- **`.env` in the project root** is read by `config.LookupEnv` for a specific
  named credential only. It cannot set arbitrary variables. Left as is.
- **SOP stage scripts** in `.pi-go/sops/` were not traced in the review; see
  *Deferred*.

## 2. `pi serve` pairing

### Problem

`GET /api/pair` returned the six-digit pair code to an unauthenticated caller,
and `POST /api/pair/submit` exchanges that code for the session cookie that
authorises the PTY websocket. Three requests gave anyone who could reach the
port a terminal. The three-wrong-codes lockout never fired because the caller
was never wrong. An earlier fix removed the *token* from the response; the code
is just as good.

By default the listener is loopback, but there was no check on the `Host`
header and the websocket origin check compared `Origin` to the request's own
`Host`, so a page using DNS rebinding passed it.

### Design

- `/api/pair` returns `{"status":"pending"}`. The code exists only on the
  operator's terminal: the startup banner, and `Config.OnPairCode` for a code
  minted after the first was used or expired. Codes are no longer written to
  the log, and `serve.log` is created `0600`.
- The request body's `project` is ignored; the caller is unauthenticated.
- **Host allow-list.** A request is served only when its `Host` is an IP
  literal, `localhost`, or a name passed with `--allowed-host`. A rebinding
  page still sends its own name in `Host`; an address cannot be rebound. LAN
  names such as `mymac.local` and reverse-proxy names must be listed.
- `X-Forwarded-Host` is believed for the origin check only when it names a
  listed host.

## 3. Tool layer

| Problem | Fix |
|---|---|
| `grep` passed the model's pattern to ripgrep positionally; `--pre=sh` executes files, and a symlinked search path was followed out of the root | pattern goes after `-e`, path after `--`, `--no-config`; a symlinked, `../` or extra-dir search path uses the `os.Root`-confined Go walker instead of ripgrep |
| Subagent `tools:` lists were parsed and never enforced; "read-only" agents had `bash`, `write`, `edit` | the list is passed to the child as `--tools` and enforced there by filtering the registered tools; a restricted run gets no external toolsets |
| File tools could read and write everything in `~/.pi-go` | credentials and auto-loaded configuration there are protected paths, refused for every operation and through every spelling or symlink |
| LSP tools opened any path | the path is resolved through the sandbox first |
| `read_image` validated the host once, then followed redirects and re-resolved DNS | every redirect hop is re-validated and the address actually dialled is checked; CGNAT, `0.0.0.0/8` and NAT64 are rejected |
| Redaction missed `sk-ant-…` keys | provider and GitHub token formats added |

**`--tools` semantics.** Empty means unrestricted. `grep` names the search tool
whatever it registers as on the host; `bash` brings `bash_kill` and
`bash_wait`; a trailing `*` is a prefix; `none` (or `[]`) allows nothing. When
an agent definition sets `lsp:`, `lsp-*` is added. This is a behaviour change
for the write-capable bundled agents too: `worker` declares `read, write, edit,
bash, grep, find` and now gets exactly that, not also `ls`, `tree`, the git
tools and MCP servers.

**Protected paths in `~/.pi-go`:** `.env*`, `config.json*`, `mcp.json*`,
`mcp-oauth`, `trust.json*`, `auth.json*`, `*_auth.json*`,
`plugins/installed.json*`, `sigstore`. Sessions, skills, memory, logs and
installed plugin directories stay reachable.

## 4. Smaller fixes

- `--pprof` and `--metrics` bind loopback for a bare port; `host:port` is
  accepted to listen elsewhere. **A Prometheus scraper on another host now
  needs `--metrics-port 0.0.0.0:9464`.**
- The vulnerability gate ran as `govulncheck … | vulngate`, which reports only
  the gate's status. A scan that failed to load packages produced an empty
  stream and the gate passed. `vulngate` now runs the scanner itself and fails
  when it fails, and a stream without govulncheck's opening message is not a
  completed scan.
- Windows: URLs are opened with `rundll32 url.dll,FileProtocolHandler` instead
  of `cmd /c start`, so an `&` in a server-supplied OAuth URL is not a command
  separator. `browser.Open` refuses anything that is not http(s).
- VS Code: `pi-go.command` and `pi-go.args` are machine-scoped, so a
  workspace's `.vscode/settings.json` cannot choose the program the extension
  runs, and the extension declares itself unsupported in untrusted workspaces.

## Deferred

Each of these was found by the review and is not fixed here.

| Issue | Why not now |
|---|---|
| `pi a2a` listens on all interfaces with no authentication | it is designed to sit behind the kagent gateway, which dials it; adding a token needs a matching change on the gateway side |
| Worktree isolation for subagents is advisory (`PI_SANDBOX_ROOT` is the main checkout) | intentional per the code comments; changing the root changes how every worktree agent resolves paths |
| `pi upgrade` pipes the `main`-branch installer to a shell; `install.sh` verifies no checksum and uses predictable `/tmp` paths | needs the release pipeline to be the source of truth for the installer; `install.ps1` already verifies |
| Session, trajectory and memory files are created `0644` in `0755` directories | wide change across stores and their tests; exposure depends on the home directory mode |
| `pi memory mine` follows symlinks | user-invoked; needs a policy for links inside a repository |
| `/tmp/pi-go.sock` has no chmod or peer check | `--mode socket` only |
| SOP stage scripts from `.pi-go/sops/` | not traced; may belong under the trust gate |
| `session-stats` accepts any directory | discloses aggregates only |
| OSC 8 hyperlinks from model text; cdnjs without SRI in the VS Code webview | low |
| `github.com/ollama/ollama`: nine advisories with no fixed version | nothing to upgrade to; the gate reports them |
