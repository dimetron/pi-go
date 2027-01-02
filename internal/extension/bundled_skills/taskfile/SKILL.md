---
name: taskfile
description: Install Task (taskfile.dev, go-task) and write, review or debug Taskfiles, with the version 3 schema. Use when a repo has or should get a Taskfile.yml, when the user mentions `task <name>` or go-task, when migrating a Makefile or npm scripts to Task, when `task` is not installed, or when a task misbehaves (not re-running, empty variable, wrong directory).
---

# Taskfile

A Taskfile names the commands a project runs: check, test, build, deploy. Sources: <https://taskfile.dev/docs/reference/schema>, <https://taskfile.dev/docs/installation> and the JSON schema at <https://taskfile.dev/schema.json>. This page was written against Task 3.55. When the installed version disagrees with it, trust the tool.

## Install

Check first: `task --version`. Two traps:

- Taskwarrior, a to-do manager, also installs a command called `task`. If the output is not a Task version, leave it in place and use `go tool task` or the project-local options below.
- Some Linux packages name the command `go-task`. Try that before you install anything.

If Task is missing, pick the first line that fits. Ask the user before anything that needs `sudo` or changes the system.

| Situation | Command |
|---|---|
| macOS or Linux with Homebrew | `brew install go-task` |
| Windows | `winget install Task.Task` (or `scoop install task`, `choco install go-task`) |
| Node available | `npm install -g @go-task/cli` |
| Go available | `go install github.com/go-task/task/v3/cmd/task@latest` |
| mise | `mise use -g task` |
| Arch | `pacman -S go-task` |
| Fedora | `dnf install go-task` |
| Nix | `nix-env -iA nixpkgs.go-task` |
| Debian, Ubuntu, Alpine | add the Task package repository, see the installation page; then `apt install task` or `apk add task` |
| None of these | the install script, below |

The script downloads a release binary and checks its checksum. It installs into `./bin` unless `-b` names a directory, and a release tag goes last:

```sh
sh -c "$(curl --location https://taskfile.dev/install.sh)" -- -d -b ~/.local/bin v3.55.0
```

**Only for this project.** `go get -tool github.com/go-task/task/v3/cmd/task@latest` records Task in `go.mod`; run it as `go tool task <name>`. `mise use task` or `npm install --save-dev @go-task/cli` do the same for those tools.

**GitHub Actions.** Use `go-task/setup-task@v2`, with its `version` input to pin a release.

Afterwards run `task --version` again. If it is not found, the install directory is not on `PATH` (`$(go env GOPATH)/bin`, `~/.local/bin`). Completions: `eval "$(task --completion zsh)"`, also for bash, fish, powershell and nushell.

## Workflow

1. Find what the project already runs: README, CI, Makefile, package scripts. A task wraps a command the project trusts.
2. Write the tasks.
3. Prove each one. `task --list` shows what users see, `task --dry <name>` prints the commands after templating, then run it. For slow or destructive tasks, stop at `--dry` and say so. A dry run still executes the `sh:` of variables, also in included Taskfiles: read those first, and skip the dry run if one of them changes something.
4. Make the docs and CI call the tasks, so each command is defined once.

## A starting point

```yaml
# yaml-language-server: $schema=https://taskfile.dev/schema.json
version: '3'

set: [errexit, nounset, pipefail]

tasks:
  default:
    desc: List the tasks
    silent: true
    cmd: '"{{.TASK_EXE}}" --list'

  check:
    desc: Vet, then test
    cmds:
      - task: vet
      - task: test

  vet:
    desc: Report suspicious code
    cmd: go vet ./...

  test:
    desc: 'Run the tests (arguments after --, e.g. task test -- -run TestFoo ./...)'
    cmd: go test {{.CLI_ARGS | default "./..."}}

  build:
    desc: Build the binary into bin/
    sources: ['**/*.go', go.mod, go.sum]
    generates: [bin/app]
    cmd: go build -o bin/app .
```

## Rules that prevent the common failures

- **`deps` run in parallel, `cmds` in order.** When order matters, call the tasks from `cmds`.
- **Each command is its own shell.** A `cd` or `export` is gone on the next line. Set `dir:`, or keep the lines in one `|` block.
- **Commands run in Task's built-in shell**, not the system one, which is why they work on Windows. Keep them portable and move long scripts to a file.
- **`vars` are template values, `env` is the environment.** Write `{{.NAME}}`; `$NAME` sees only `env`. Give a var a default the caller can override with `task build NAME=x`: `NAME: '{{.NAME | default "app"}}'`.
- **A task without `desc` is hidden from `--list`.** Mark helpers `internal: true`.
- **`sources` with `generates` skips work that is up to date.** Task stores fingerprints in `.task/`; git-ignore it. Do not put `sources` on tests. Use `status:` when "done" is a state rather than a file. `task --force` runs regardless.
- **Quote for YAML.** A value that contains `: ` or starts with `{{`, `*`, `&`, `!`, `[` or `{` needs quotes. Single quotes suit templates, which use double quotes inside.
- **Say what is needed** with `requires` and `preconditions`, and use `prompt` before something destructive (`task --yes` answers it).
- **Clean up with `defer`.** It runs when the task ends, also after a failure. Put it before the command it cleans up after, and delete only what this task created.
- **Keep secrets out of the file.** Read them from the environment or a git-ignored `dotenv` file. `secret: true` masks the command Task prints, not what the command itself prints, so never echo a secret.

## Schema, version 3

**Root**

| Key | Type, default | Meaning |
|---|---|---|
| `version` | required | `'3'` |
| `tasks` | map of Task | the tasks |
| `includes` | map of Include | other Taskfiles, by namespace |
| `vars`, `env` | map of Variable | global template values, global environment |
| `dotenv` | list | `.env` files; the first one that sets a variable wins |
| `output` | `interleaved` | or `group`, `prefixed`; `group` takes `begin`, `end`, `error_only` |
| `method` | `checksum` | up-to-date check: `checksum`, `timestamp`, `none` |
| `run` | `always` | or `once`, `when_changed` |
| `silent` | `false` | do not echo task names and commands |
| `interval` | `100ms` | how often watch mode looks for changes |
| `set` | list | `errexit`, `nounset`, `pipefail`, `xtrace`, `noglob`, `noexec`, `allexport` |
| `shopt` | list | `expand_aliases`, `globstar`, `nullglob` |
| `use_gitignore` | `false` | leave git-ignored files out of `sources` and `generates` |

**Include.** `name: ./path`, or an object: `taskfile` (required), `dir`, `optional`, `flatten` (no namespace), `internal`, `aliases`, `excludes` (task names or `ns:*`), `vars`, `checksum` (for a remote file).

**Variable**

```yaml
vars:
  NAME: app                                  # string, number, bool, list or null
  COMMIT: {sh: git rev-parse HEAD}           # output of a command
  COPY: {ref: .NAME}                         # reference, keeps the type
  CONFIG: {map: {db: postgres}}              # map
  TOKEN: {sh: cat token.txt, secret: true}   # ***** in Task's own log only
  LABEL: '{{.NAME}}-{{.COMMIT}}'             # may use variables defined above
```

**Task.** `name: command`, `name: [cmd1, cmd2]`, or an object:

| Key | Meaning |
|---|---|
| `cmds`, `cmd` | a list of Command, or one command |
| `deps` | tasks to run first: a name, or `{task, vars, silent, timeout}`, or a `for` loop |
| `desc`, `summary` | text for `--list`, longer text for `--summary` |
| `aliases`, `label`, `prefix` | other names; the name in logs; the name in `prefixed` output |
| `dir` | working directory; the default is that of the root Taskfile, or the include's `dir` |
| `vars`, `env`, `dotenv` | as at the root, for this task |
| `sources`, `generates` | globs, or `{exclude: glob}` |
| `method`, `run`, `silent`, `set`, `shopt`, `use_gitignore` | override the root |
| `status` | commands; up to date when all exit 0 |
| `preconditions` | commands or `{sh, msg}`; a failure stops the task |
| `requires` | `{vars: [A, {name: ENV, enum: [dev, prod]}]}` |
| `if` | shell command or template; when false the task is skipped, not failed |
| `prompt` | question, or a list of them, before running |
| `platforms` | `linux`, `darwin`, `windows`, `amd64`, `linux/arm64` … |
| `internal`, `interactive`, `ignore_error`, `watch`, `failfast` | booleans |

**Command.** A string, or one of these. `platforms`, `set`, `shopt`, `silent` and `ignore_error` work here too.

```yaml
cmds:
  - defer: echo "done"             # runs at the end, even if a step fails or is skipped
  - cmd: ./deploy.sh
    timeout: 5m                     # Go duration; a timeout is a failure
    if: '[ "$CI" = "true" ]'        # skipped when false
  - task: other
    vars: {PARAM: value}
  - for: [a, b]                     # or: sources, generates
    cmd: echo {{.ITEM}}
  - for: {var: NAMES, split: ',', as: N}
    cmd: echo {{.N}}
  - for: {matrix: {OS: [linux, darwin], ARCH: [amd64, arm64]}}
    cmd: echo {{.ITEM.OS}}/{{.ITEM.ARCH}}
```

**Special variables:** `{{.CLI_ARGS}}` (all after `--`), `{{.ROOT_DIR}}`, `{{.TASKFILE_DIR}}`, `{{.USER_WORKING_DIR}}` (where the user ran `task`), `{{.TASK}}`, `{{.TASK_EXE}}` (the Task program that is running; use it to call Task from a command, as `task` may be another program).

## Debugging

`task --list-all` includes tasks without a `desc`. `task --status <name>` exits 0 when the task is up to date, `task -v <name>` says why it ran or was skipped, and `task --summary <name>` shows its commands and dependencies.
