# Margo Documentation

Index of user guides, architecture notes, offline evaluation docs, and acceptance records.

## User Guides

- [README (English)](../README.md) — installation, provider & pool setup, declarative routing, CLI usage, and LayerFS backends.
- [README (简体中文)](README.zh-CN.md) — 安装、模型供应商与模型池配置、路由规则、CLI 使用与 LayerFS 后端说明。
- [Margo CLI Agent Skill](../skills/margo-cli/SKILL.md) — headless CLI guide for agents covering installation, model selection, local/PR reviews, and `margo serve` setup without `margo-tray`.

## Architecture Overview

### Entry Points

- `cmd/margo` — CLI (`review`, `pr`, `drafts`, `post`, `discard`, `serve`, `jobs`, `providers`, `models`, `pools`, `repos`, `github`, `config`, `doctor`).
- `cmd/margo-tray` — desktop tray UI; communicates with `margo serve` strictly over the local HTTP API (`internal/api`).
- `cmd/margo-eval` — evaluation harness (`run`, `aacr`, `compare`); never writes to GitHub (`run` clones/fetches case repositories into the local cache on cold cache).

### Review Pipeline (`internal/review`, `internal/agent`, `internal/tools`)

1. **Input & Filesystem (`internal/source`, `internal/codefs`, `internal/layerfs`, `internal/diff`)**:
   - Builds a bounded `ReviewInput` over `local`, `git-tree`, or `layerfs` backends, filtering excluded/generated paths and collecting repository rule files and checklist configs.
2. **Prompt Cache Prefix Invariant (`prompts/`, `internal/review/prompts.go`)**:
   - L0 (`prompts/system.md` + tool schemas), L1 (`prompts/context-repo.md`), and L2 (`prompts/context-change.md`) stay byte-identical across every agent in a review to maximize KV cache reuse.
   - Internal reasoning and intermediate handoffs default to English; user-facing findings, recheck notes, and direction assessments use the configured output language (`zh`, `en`, `ja`).
   - `internal/plan` computes deterministic change hints (`ChangeHints`) injected into task prompts.
3. **Execution Stages (`internal/review`)**:
   - **Survey -> Planner -> Directions -> Recheck** (`run.go`, `handoff.go`, `launch_gate.go`, `wrapup.go`, `recheck_evidence.go`): all non-empty changes run a factual Survey pass (`Do not judge`), plan independent review directions, fan out direction reviewers with a prompt-cache warmup `launchGate` and peer wrap-up signals, and verify prior findings on incremental PR updates.
   - **Context-Window Safety Fuse** (`internal/agent/safety_fuse.go`): tracks reported prompt usage plus new tool-output token deltas, trims oversized tool results deterministically, compacts tail turns below hard window limits when needed, and bounds wrap-up `MaxTokens`.
   - **Artifacts & Telemetry** (`artifacts.go`, `manifest.go`, `metrics.go`, `checkpoint.go`): full review runs write `usage.json`, `manifest.json`, and `metrics.json`, and persist two-tier stage/turn checkpoints for resume and pool failover.

### Background Service & Scheduling (`internal/serve`, `internal/engine`, `internal/watch`, `internal/policy`, `internal/state`)

- `internal/watch` handles repository discovery, open PR scanning, and bounded single-PR probes over `internal/gh`'s paced `ReadScheduler`.
- `internal/policy` owns eligibility decisions (`Decide`), auto-post gating (`ShouldAutoPost`), endpoint circuit breakers (`BreakerSet`), and GitHub read cooldowns (`GitHubReadGate`).
- `internal/engine` runs a single actor loop coordinating watch polls, fast-lane local manual requests, CI preflight windows, batch retries, `/margo recheck` follow-ups (`internal/followup`), and publish reconciliation over `internal/state`.
- `internal/runner` resolves models/pools (`internal/llm`), performs cached best-effort remote context-window lookup, collects linked issues and PR discussion context (`tools.Discussions`), and drives `review.Run` with checkpoint reuse and pool overflow/failover.

## Evaluation & Acceptance Records

- [Offline Evaluation & Experiment Switches](../eval/EXPERIMENTS.md) — paired A/B evaluation workflow (`--conservative-filter`, `--reasoning-first`, `--search-checkpoint`) and decision criteria.
- [GitHub Recovery & PR Scheduling Acceptance (G01-G12)](github-recovery-acceptance.md) — PR lifecycle state machine, backoff curves, restart recovery, and offline lifecycle verification.
- [Repository Settings Acceptance (R01-R11)](repo-settings-acceptance.md) — tray repository discovery, auto-review scope, external repository walkthrough, and regression commands.
- [Desktop UI Acceptance Record (T00-T16)](desktop-ui-acceptance.md) — historical desktop UI overhaul delivery index, localization/theme checks, and screenshot baselines.
