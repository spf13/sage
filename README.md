# sage

[![CI](https://github.com/spf13/sage/actions/workflows/ci.yml/badge.svg)](https://github.com/spf13/sage/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/spf13/sage.svg)](https://pkg.go.dev/github.com/spf13/sage)
[![License: MPL 2.0](https://img.shields.io/badge/License-MPL_2.0-brightgreen.svg)](LICENSE)

**Install your AI agent skills, sub-agents, tasks, memories, and commands once — and keep them in sync across coding tools and machines.**

`sage` is a single static Go binary with zero runtime dependencies (no Node, no `git` binary, no background daemon). It fetches resources from Git repositories or local directories into one canonical agents directory (`~/.agents`, or project-local `./.agents`), records provenance in a readable `sage.yaml` manifest, stages every update transactionally with rollback, and mirrors active resources to installed coding harnesses.

## Why sage

- **One source of truth across tools.** Stop copying the same skills and slash commands into `~/.claude/`, `~/.gemini/`, `~/.codex/`, `~/.omp/`, and `~/.config/opencode/` by hand.
- **Live edits for local skills.** Local directories are symlinked into place, so edits in your editor take effect immediately.
- **Reproducible across machines.** `sage.yaml` records exact repo, path, and pinned `--ref` / `@tag`. Run `sage export` / `sage import` or share your `~/.agents` repo to reproduce your setup on a new laptop in seconds.
- **Profile-scoped loading.** Keep a large catalog in `~/.agents/catalog/` and activate only the profiles a project needs (`sage profile use go` or `sage profile use --auto`) to cut prompt bloat.
- **Hardened by default.** Destinations cannot escape the managed root, remote symlinks and special files are refused, credentials in URLs are rejected and redacted across all outputs, and failed updates roll back cleanly.

---

## Install

Requires **Go 1.26.12 or newer** (or download a prebuilt archive from [Releases](https://github.com/spf13/sage/releases)).

```bash
go install github.com/spf13/sage@latest
sage version
```

Verify a downloaded release archive against `checksums.txt` before running it:

```bash
go run github.com/spf13/sage/hack/verify-checksums@<version> .
```

**Upgrading from an unversioned build?** Read [docs/upgrading.md](docs/upgrading.md) first.

---

## 2-Minute Quickstart

```bash
# 1. Preview adding a remote skill (writes nothing)
sage add spf13/go-skills/go --preview

# 2. Install a remote skill (pin a tag or branch with @ref or --ref)
sage add spf13/go-skills/go
sage add spf13/go-skills/cobra-viper@v1.0.0

# 3. Link a local skill repository (symlinked — edits are live)
sage add ~/code/my-skills

# 4. Inspect what is installed and where it lives
sage list
sage show go

# 5. Check for upstream drift without changing disk, then sync
sage sync --preview
sage sync

# 6. Export and replay on another machine (no bash required)
sage export --json > bootstrap.json
sage import bootstrap.json --preview
```

> **Preview & JSON parity:** Every mutating command (`add`, `sync`, `<kind> remove`, `import`, `profile use/clear/init-hook`) supports `-n`/`--preview` (strictly read-only) and `--json` for CI and agent automation.

---

## Supported Agents & Coding Environments

`sage` places files into `~/.agents/` (or `./.agents/` with `--local`) and mirrors active resources to installed harnesses during a global `sage sync`. `sage` **places and refreshes files** — it never executes installed content and does not verify how a third-party tool consumes it.

| Coding Environment | Automatic Mirroring on Global `sage sync` | One-Time Wiring / Notes |
|---|---|---|
| **Claude Code** | Links active skills to `~/.claude/skills/*` (preserving `synced/` and user dirs), mirrors `AGENTS.md` → `~/.claude/CLAUDE.md`, `claude/agents/*.md` → `~/.claude/agents/`, `commands/*.md` → `~/.claude/commands/`, `rules/*.md` → `~/.claude/rules/`. `sage profile use` also bridges `./.claude/skills` → `../.agents/skills`. | Automatic when `~/.claude` exists. |
| **Gemini CLI / Antigravity** | Mirrors global skills to `~/.gemini/config/skills/`, `AGENTS.md` → `~/.gemini/GEMINI.md`, `gemini/agents/*.md` and `rules/*.md` into `~/.gemini/config/plugins/<SAGE_GEMINI_PLUGIN>/`, and sanitized `mcp/<host>.json` → `~/.gemini/config/mcp_config.json`. | Gemini CLI also reads `~/.agents/skills/` and `./.agents/skills/` directly. |
| **Codex** | Mirrors `AGENTS.md` → `~/.codex/AGENTS.md` and `commands/*.md` → `~/.codex/commands/`. | Automatic when `~/.codex` exists. |
| **OMP (Oh-My-Pi)** | Links `~/.omp/agent/skills` → `~/.agents/skills`, mirrors `AGENTS.md` → `~/.omp/agent/RULES.md`, `omp/agents/*.md`, `omp/config.yml`, `omp/models.yml`, `commands/*.md`, and `mcp/<host>.json` → `~/.omp/agent/mcp.json`. | Automatic when `~/.omp/agent` or `~/.agents/omp` exists. |
| **OpenCode** | Mirrors `commands/*.md` → `~/.config/opencode/commands/`. | Automatic when `~/.config/opencode` exists. |
| **GitHub Copilot CLI** | Mirrors `AGENTS.md` → `~/.copilot/copilot-instructions.md`. | Automatic when `~/.copilot` exists. |
| **Cursor / Warp** | Files live in standard `~/.agents/` or `./.agents/`. | Point your tool rules at `~/.agents/skills/`. |

Any `--agents-dir` other than `~/.agents` (including `--local`) writes **only** inside that directory and never touches host harness directories (except `./.claude/skills` when using `sage profile use` inside a project).

---

## Resource Types

| Type | Marker | Installed to | Subcommand |
|---|---|---|---|
| **Skills** | `SKILL.md` | `<agents-dir>/skills/<name>/` | `sage skills add\|list\|remove` |
| **Agents** | `agent.md` | `<agents-dir>/agents/<name>/` | `sage agents add\|list\|remove` |
| **Tasks** | `task.md` | `<agents-dir>/tasks/<name>/` | `sage tasks add\|list\|remove` |
| **Memories** | `memories/*.md` | `<agents-dir>/memories/<name>` | `sage memories add\|list\|remove` |
| **Commands** | `commands/*.md` | `<agents-dir>/commands/<name>` | Managed via `sage add`, `sage list`, `sage sync` |

Marker names are matched case-insensitively. Discovery automatically skips `.git`, `templates`, `testdata`, `vendor`, and `node_modules`.

---

## Command Reference

| Command | Description |
|---|---|
| `sage` | Show continuity status (last sync age, tracked count, next action) |
| `sage add <repo\|local-path>` | Auto-detect and install all resources (`--path`, `--name`, `--ref`, `--latest-tag`, `--profile`, `-n`/`--preview`, `--json`) |
| `sage skills\|agents\|tasks\|memories add\|list\|remove` | Manage one resource kind (`add` and `remove` support `-n`/`--preview` and `--preview --json`) |
| `sage list [--json]` | List all tracked resources grouped by kind |
| `sage show [<name>...] [--where\|--json\|--open]` | Show installed paths, print bare path for `$EDITOR`, or open directly |
| `sage sync [<selector>...] [-n\|--preview] [--json] [--clone-stall-timeout <dur>] [--clone-timeout <dur>] [--remote-timeout <dur>]` | Refresh remote repos, rescan local sources, and mirror to host harnesses |
| `sage validate [<dir>] [--json]` | Validate local `SKILL.md` directories against Agent Skills rules (read-only, offline) |
| `sage export [--json]` | Emit reproducible shell or JSON bootstrap from `sage.yaml` |
| `sage import [file\|-] [-n\|--preview] [--json]` | Replay a bootstrap file or stdin on another machine |
| `sage profile\|profiles list\|show\|detect\|use\|clear\|init-hook` | Manage two-tier catalog and project-scoped resource profiles (`use`/`clear`/`init-hook` support `-n`/`--preview`) |
| `sage version [--json]` | Print version, commit, build date, Go version, and dirty state |
| `sage completion bash\|zsh\|fish\|powershell` | Generate dynamic shell completions (including live resource and profile names) |

**Global flags:**

| Flag | Meaning |
|---|---|
| `--agents-dir <dir>` | Target agents directory (default: `~/.agents`) |
| `--local` | Shorthand for project-local `./.agents` (ignored if `--agents-dir` is explicit) |
| `-q`, `--quiet` | Suppress informational progress and receipts on stderr (keeps stdout data, warnings, and errors) |
| `-v`, `--verbose` | Show extra progress diagnostics on stderr (overrides `--quiet`) |
| `--no-color` | Disable ANSI colors (also disabled automatically per non-TTY stream, `NO_COLOR`, or `TERM=dumb`) |

**Streams:**

- `stdout`: primary data, previews/diffs, `export`, `show`, `list`, `validate`, `version`, `completion`, and `--json` payloads.
- `stderr`: progress updates, receipts, warnings, `SKILL.md` repair notices, and errors (structured JSON error envelope when `--json` is passed).

**Exit codes:**

| Code | Meaning |
|---|---|
| `0` | Success (no changes needed or requested action completed) |
| `1` | General/runtime failure, `sage sync --preview` drift, or `sage validate` findings |
| `2` | Usage, flag, or argument error (unknown flag/command, invalid name, credentialed URL, `--json` without `--preview`) |
| `3` | Authentication or permission error (e.g., private repository without `GITHUB_TOKEN`/`GH_TOKEN`/`gh auth login`) |
| `4` | Resource, profile, ref, or local path not found |
| `5` | Conflict, precondition, or manifest schema error (collisions, existing unmanaged target, malformed/unsupported `sage.yaml`) |
| `130` | Interrupted (`SIGINT` / Ctrl-C); staged writes are rolled back cleanly |
| `143` | Terminated (`SIGTERM`); staged writes are rolled back cleanly |

When `--json` is active and a command fails, `stderr` receives a single JSON object (`{"error":{"code","exit_code","message","run","retryable"}}`) and `stdout` stays empty (except commands whose exit `1` reports structured findings on `stdout`, such as `sage sync --preview --json` drift and `sage validate --json`).

**Remote source formats:**
- Full Git URL: `https://github.com/owner/repo.git` or `https://github.com/owner/repo.git@v1.2.0`
- GitHub tree URL: `https://github.com/owner/repo/tree/main/skills/my-skill`
- GitHub shorthand: `owner/repo` or `owner/repo/path@v1.2.0`
- `npx` paste-through: `sage add npx skills@latest add owner/repo/skill-name`

---

## Configuration Reference

### `sage.yaml` Manifest

Every install is recorded in `<agents-dir>/sage.yaml`. Unknown fields and unsupported `schema_version` values are rejected fail-closed without mutating disk. See [examples/](examples/) for ready-to-use manifests.

```yaml
schema_version: 1
active_profiles:
  - core
profiles:
  core:
    description: Baseline engineering skills
  go:
    description: Go development and CLI skills
    includes: [core]
    detect_files: ["go.mod"]
    detect_grep: ["go.mod:github.com/spf13/cobra"]
    agents: [reviewer]
skills:
  - name: cobra-viper
    repo: https://github.com/spf13/go-skills
    path: cobra-viper
    ref: v1.0.0
    profiles: [go]
  - name: my-skill
    repo: ""
    path: skills/my-skill
    local_path: ~/code/my-skills
    profiles: [core]
```

### Environment Variables

| Variable | Purpose |
|---|---|
| `GITHUB_TOKEN`, `GH_TOKEN` | Authenticate private GitHub HTTPS clones (falls back to `gh auth token`). |
| `SAGE_CODE_DIR` | Primary local code root; paths inside it normalize to portable `~/code/<rel>`. |
| `SAGE_CODE_ROOTS` | Comma- or OS path-list-separated extra cross-host code roots (e.g. `/srv/code,D:/Work/code`) normalized to `~/code/<rel>`. |
| `SAGE_HOSTNAME` | Override machine short hostname used to select `<agents-dir>/mcp/<host>.json` (falls back to `<os>.json`). |
| `SAGE_GEMINI_PLUGIN` | Gemini/Antigravity plugin directory name under `~/.gemini/config/plugins/` (required when syncing `gemini/agents/` or scoped `rules/` into Gemini plugins; fails loud if unset or missing). |
| `SAGE_COLOR` | Force color output (`always`/`never`); default auto-detects TTY per stream (stdout/stderr). |
| `SAGE_CLONE_STALL_TIMEOUT` | Abort a remote clone after this long with no progress (Go duration like `90s` or seconds; default `120s`). `sage sync --clone-stall-timeout` overrides it. |
| `SAGE_CLONE_TIMEOUT` | Overall per-repo clone budget (default `15m`). `sage sync --clone-timeout` overrides it. |
| `SAGE_REMOTE_TIMEOUT` | Budget for one remote source across all of its clone attempts and fallbacks, for both `sage sync` and `sage sync --preview` (default `3m`). `sage sync --remote-timeout` overrides it. |
| `NO_COLOR` | Disable ANSI colors when set to a non-empty value ([no-color.org](https://no-color.org)). |

### Harness Sync Layout (Optional)

When `~/.agents/` is synced globally, optional subdirectories enable cross-harness config sync:

| Source under `~/.agents/` | Synced destination |
|---|---|
| `AGENTS.md` | `~/.claude/CLAUDE.md`, `~/.gemini/GEMINI.md`, `~/.codex/AGENTS.md`, `~/.copilot/copilot-instructions.md`, `~/.omp/agent/RULES.md` |
| `commands/*.md` | `~/.claude/commands/`, `~/.codex/commands/`, `~/.omp/agent/commands/`, `~/.config/opencode/commands/` (tracked by `.sage-commands.json`) |
| `rules/*.md` | `~/.claude/rules/` (`paths:` frontmatter) and `~/.gemini/config/plugins/<plugin>/rules/` (`trigger: glob`, tracked by `.sage-rules.json`) |
| `claude/agents/*.md` | `~/.claude/agents/` |
| `gemini/agents/*.md` | `~/.gemini/config/plugins/<plugin>/agents/` |
| `omp/agents/*.md`, `omp/config.yml`, `omp/models.yml` | `~/.omp/agent/` (`models.yml` expands `${ENV_VAR}` and preserves existing host-local keys per YAML path; mode `0600`) |
| `mcp/<host>.json` (or `<os>.json`) | `~/.gemini/config/mcp_config.json` (schema-sanitized) and `~/.omp/agent/mcp.json` (mode `0600`) |

---

## Safety

Read this before running `sage add <someone-elses-repo>`:

- **Third-party instructions are untrusted.** `sage` places files; it does not review, sandbox, or vet instructions your AI tool will follow.
- **No code execution on sync.** `sage` clones in-process with `go-git` (never running repo git hooks or filters) and never executes scripts or binaries inside installed resources.
- **Pin refs when immutability matters.** Unpinned remote entries follow the repository's default branch on `sage sync`; pass `--ref <tag|sha>` or `@<tag>` to pin.
- **Preview before mutating.** `sage sync --preview` and `sage add ... --preview` write nothing.
- **Vulnerability reporting & threat model.** See [SECURITY.md](SECURITY.md).

---

## Relationship to the `.agents` Protocol

The [.agents Protocol](https://dotagentsprotocol.com) is an evolving draft specification. `sage` implements its resource directory markers and atomic-write semantics while using `sage.yaml` for provenance, ref pinning, and profiles:

| Protocol draft | sage |
|---|---|
| `skills/*/skill.md`, `agents/*/agent.md`, `tasks/*/task.md`, `memories/*.md` | Implemented (case-insensitive markers) |
| `config.json` | Uses `sage.yaml` (strict YAML with provenance & profiles) |
| Layered merge (`~/.agents` + `./.agents`) | Separate global catalog + explicit project profile activation (`sage profile use`) |
| Atomic writes | Implemented (staged temp-file/directory swaps with rollback and crash recovery) |

---

## Troubleshooting

| Symptom | Fix |
|---|---|
| `... already exists as a real file/directory` | Remove the existing copy with the printed `sage <kind> remove <name>` command, then re-add. |
| `invalid resource name "...": not in portable clean form` | Rename the source directory or override with `--name <portable-name>`. |
| `cloning https://github.com/...: authentication required` | Run `gh auth login`, or export `GITHUB_TOKEN` / `GH_TOKEN`. |
| `cloning <repo>: clone stalled: no progress` / `clone timed out` | The clone made no progress for `--clone-stall-timeout` (default 120s) or ran past `--clone-timeout` (default 15m), so it was aborted instead of hanging; other sources still sync. The system `git` CLI is retried automatically when it is on `PATH`. Raise the budgets (`--clone-stall-timeout 5m`) only for a link that is genuinely that slow. |
| `<repo>: skipped after <dur>` | One remote source used its whole `--remote-timeout` budget (default 3m) across every clone attempt and fallback, so it was skipped and the rest of the sync ran. Re-run `sage sync <selector>` for that source, or raise `--remote-timeout` if it is genuinely that slow. |
| `parsing sage.yaml: field <x> not found` | Remove the unrecognized key from `sage.yaml` (unknown fields are rejected fail-closed). |
| `repaired skill manifest name "a:b" -> "a-b"` | `sage` mirrored the skill and fixed its installed `SKILL.md` without modifying your source; fix the source frontmatter and re-run `sage sync` to restore live symlinking. |

## Uninstall

```bash
sage skills remove <name>                    # remove individual resources
rm -rf ~/.agents ~/.gemini/config/skills     # or remove all managed directories
rm "$(go env GOPATH)/bin/sage"               # remove binary
```

## Development

```bash
gofmt -l .
go vet ./...
golangci-lint run ./...
go test -race -count=1 ./...
go build -trimpath ./...
```

CI tests every PR on Linux, macOS, and Windows (Go `1.26.12` and `stable`) with `go mod tidy`, `go fmt`, `go vet`, `golangci-lint`, `go test -race`, `e2e`, and `govulncheck`. See [CONTRIBUTING.md](CONTRIBUTING.md) and [CHANGELOG.md](CHANGELOG.md).

## License

[Mozilla Public License 2.0](LICENSE)
