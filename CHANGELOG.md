# Changelog

All notable changes to `sage` are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and `sage` adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.1.0] - 2026-12-12

### Added
- Core CLI commands: `sage add`, `sage sync`, `sage list`, `sage show`, `sage validate`, `sage export`, `sage import`, `sage version`, `sage completion`, and per-kind `skills`/`agents`/`tasks`/`memories` subcommands.
- Profile-scoped loading (`sage profile list|show|detect|use|clear|init-hook`) with two-tier `~/.agents/catalog/` storage and repository auto-detection.
- Read-only `--preview` and `--json` support across mutating and inspection commands.
- Multi-harness global mirroring (Claude Code, Gemini CLI / Antigravity, Codex, OMP, OpenCode).
- Strict `sage.yaml` schema (`schema_version: 1`, `KnownFields(true)`), portable resource name validation, transactional staged updates with rollback and crash recovery, and deterministic `SKILL.md` frontmatter name repair on installed copies.
- Cross-platform GoReleaser configuration and checksum verifier (`hack/verify-checksums`).
- Security hardening across host harness mirroring, profile resolution, and local `--path` handling:
  - Full symlink-chain containment checks (`readContainedFile`) on harness config, rule, command, and MCP reads.
  - Strict filename validation before deleting stale files recorded in `.sage-commands.json` and `.sage-rules.json`.
  - Path containment checks on `ProfileSpec.DetectFiles`, `ProfileSpec.DetectGrep`, `ProfileSpec.Agents`, and `sage add --path`.
  - Consistent credential redaction across `sage list --json`, `sage show`, `sage export`, `sage add --preview --json`, `sage <kind> remove`, and shell completions.
  - Mode `0600` on newly written secret-bearing harness configs (`models.yml`, `mcp.json`, `mcp_config.json`) and stripping of group/world write bits (`&^ 0o022`) on copied remote files.
  - Native Go fuzz tests (`cmd/fuzz_test.go`) covering `SKILL.md` frontmatter, `sage.yaml`, scoped rules, URL/redaction parsing, and bootstrap import parsing.
  - Comprehensive Threat Model section in `SECURITY.md`.
- Configurable environment variables replacing personal defaults: `SAGE_CODE_ROOTS` for cross-host code roots, `SAGE_GEMINI_PLUGIN` for Gemini/Antigravity plugin target directory, and generic `${ENV_VAR}` expansion with per-YAML-path secret preservation in `omp/models.yml`.
- 400-skill catalog benchmark suite (`cmd/bench_test.go`) and core sync test suite (`cmd/sync_core_test.go`).
- Hermetic test harness: `TestMain` clears ambient `SAGE_*` variables so the suite passes with `SAGE_GEMINI_PLUGIN` and `SAGE_CODE_ROOTS` set; new coverage for shallow single-ref/no-tags clones, stall-guard aborts against a hanging server, system-git fallback argv, temp clone-dir cleanup, clone parent cancellation, preview/sync plan parity, and project-local `active_profiles` agreement.
- Starter configuration and resource examples under `examples/`.
- `golangci-lint` CI job in `.github/workflows/ci.yml`.
- **CLI Style & Scriptability (v0.1.0 stabilization):**
  - **Semantic exit codes (`0`–`5`, `130`, `143`):** `0` success, `1` runtime failure (plus `sage sync --preview` drift and `sage validate` failures), `2` usage/flag/argument errors (including `--json` without `--preview`, invalid names, and credentialed URLs), `3` authentication/permission errors, `4` missing resource/profile/ref/path, `5` conflict/state/manifest schema errors, `130` `SIGINT`, and `143` `SIGTERM`. Documented in `sage --help` and `README.md`.
  - **Structured JSON errors on `stderr`:** failing invocations with `--json` emit `{"error":{"code","exit_code","message","run","retryable"}}` on `stderr` (leaving `stdout` empty for error exits; `sage sync --preview --json` drift and `sage validate --json` findings continue emitting their JSON reports on `stdout` with exit `1`).
  - **Consistent short flags (`-n`, `-q`, `-v`):** added `-n` shorthand to `--preview` across every preview-capable command (`add`, `sync`, `import`, `<kind> add|remove`, `profile use|clear|init-hook`), and persistent `-q`/`--quiet` and `-v`/`--verbose` flags (`-v` overrides `-q`; `--version` remains unchanged).
  - **`profiles` plural alias:** `sage profiles` now aliases `sage profile` across all subcommands.
  - **`cmd.NewRootCmd()` factory & clean signal cancellation:** removed package-level command/flag globals and wired `SIGINT`/`SIGTERM` cancellation through `ExecuteContext`, aborting mid-sync clones and file copies cleanly with staged rollback and zero `.sage-stage`/`.sage-backup` residue.

### Changed
- **Relicensed under the [Mozilla Public License 2.0](LICENSE)** (was MIT); no functional change.
- **Stdout/stderr stream separation:** primary data, previews/diffs, and `--json` payloads write exclusively to `stdout`; progress updates, install/sync receipts, warnings, `SKILL.md` repair notices, live profile activation logs, onboarding/navigation hints, and errors write to `stderr`. Color auto-detection now inspects `stdout` and `stderr` TTY state independently.
- `sage sync --preview --json` with an empty manifest now emits valid empty JSON on `stdout` instead of a plain-text status line.
- **Performance (400-skill catalog):**
  - Single-pass `detectKinds` walk (~5.3× faster, ~79% less memory).
  - Indexed `O(N + M)` batch collision checks in `validateBatch` (~99× faster) and `partitionBatch` (~158× faster).
  - Single transactional manifest write per batch in `installBatch`, `installLocalBatch`, and local rescan (~29× faster, ~98% less memory).
  - Precomputed profile lookup sets in `sage profile use` (~1.4× faster).
- `colorEnabled()` now auto-detects stdout TTY so piped output contains no ANSI escape sequences unless `SAGE_COLOR=always` is set.
- `sage version --json` writes through Cobra's `cmd.OutOrStdout()`.
- Upgraded `golang.org/x/net`, `golang.org/x/crypto`, and `golang.org/x/sys` to resolve all module-level `govulncheck` advisories.

### Fixed
- **Windows test suite green.** Test isolation now sets `USERPROFILE` alongside `HOME` (`os.UserHomeDir` ignores `HOME` on Windows, so profile and Gemini-mirroring fixtures were silently using the runner's real profile); `writeFileAtomic` retries the transient `ERROR_ACCESS_DENIED` Windows returns from `MoveFileEx(MOVEFILE_REPLACE_EXISTING)` when two writers race on the same destination; and the `sage import <url>` redaction test no longer assumes Unix errno text or exit code for a URL-shaped path.
- **Minimum Go raised to 1.26.12** so `govulncheck` reports no stdlib advisories on the pinned leg (the 1.26 fixes landed in 1.26.9–1.26.12).
- **`sage sync` bounds one slow remote instead of hanging on it.** Each remote source now runs under its own budget (`--remote-timeout`, default 3 m, also `SAGE_REMOTE_TIMEOUT`; honored by `sage sync --preview` too, and a non-positive or unparsable value is a usage error) spanning every clone attempt and git CLI fallback; past it the source is reported as skipped and the remaining sources still sync, so a source that blackholes or trickles bytes no longer holds the whole run (a single dead source previously cost the stall guard plus a full `--clone-timeout` fallback, and a few of them meant sync never exited).
- **`sage sync` no longer hangs on a large pinned-tag repository.** Clones fetch exactly one depth-1 ref (`SingleBranch`, `NoTags`) instead of every tag, run under a stall guard (`--clone-stall-timeout`, default 120 s) and an overall cap (`--clone-timeout`, default 15 m; both also via `SAGE_CLONE_STALL_TIMEOUT` / `SAGE_CLONE_TIMEOUT`), fall back to the system `git` CLI when go-git stalls, and abort cleanly on `SIGINT`/`SIGTERM` with the temp clone directory removed. A clone that reported its own transport error is reported with it rather than masked by the guard.
- **`sage sync --preview` and `sage sync` now share one plan.** Preview measures the directory sync installs into (the profile catalog when active profiles move installs there) instead of the derived active tree, so inactive resources no longer report `new` and active catalog links no longer report `changed` after a clean sync; the reconciler's active-tree plan is folded in, so a missing or stale active link is still reported as drift. Installs and the preview scan skip `.git`, and the comparison uses the sanitized `SKILL.md` name install applies, so a `path: .` repository or an invalid frontmatter name no longer reports drift forever.
- **Project-local `active_profiles` no longer pruned by sync.** Global profile reconciliation now runs only for `~/.agents`; a project-local `.agents` keeps every resource `sage sync` installs (activation there belongs to `sage profile use`), so preview and sync agree in that scope too.
- Preserved existing tracked manifest entries when a mid-batch re-add fails during `installBatch` / `installLocalBatch`.
- Transient read errors in `syncScopedRules`, `syncMarkdownFiles`, and `syncHostMCPConfig` now abort loudly instead of pruning previously mirrored files.
