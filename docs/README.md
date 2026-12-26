# Margo Documentation

## Start here

| Language | Quickstart | User guide | CLI for agents and scripts |
| --- | --- | --- | --- |
| English | [Getting started](../README.md) | [User guide](guide.md) | [CLI](guide.md#cli-for-agents-and-scripts) |
| 简体中文 | [快速开始](README.zh-CN.md) | [使用指南](guide.zh-CN.md) | [CLI](guide.zh-CN.md#cli-for-agents-and-scripts) |
| 日本語 | [はじめに](README.ja.md) | [ユーザーガイド](guide.ja.md) | [CLI](guide.ja.md#cli-for-agents-and-scripts) |

## Advanced reference

[English](reference.md) · [简体中文](reference.zh-CN.md) · [日本語](reference.ja.md)

Model pools, declarative routing, repository overrides, concurrency and budgets, inline rechecks, checkpoint behavior, and filesystem backends.

[Headless CLI Agent skill](../skills/margo-cli/SKILL.md) — setup and operation for coding agents.

## Architecture Overview

### Entry Points

- `cmd/margo` — primary CLI and background daemon (`review`, `pr`, `drafts`, `post`, `discard`, `serve`, `jobs`, `providers`, `models`, `pools`, `repos`, `github`, `config`, `doctor`).
- `cmd/margo-tray` — optional desktop PR inbox, repository rules, usage and settings. It communicates with `margo serve` through the local HTTP API (`internal/api`). See [desktop behavior and checks](desktop-workbench.md).
- `cmd/margo-eval` — evaluation harness (`run`, `aacr`, `compare`); never writes to GitHub (`run` clones/fetches case repositories into the local cache on cold cache).

### Review Pipeline (`internal/review`, `internal/agent`, `internal/tools`)

1. **Input & Filesystem (`internal/source`, `internal/codefs`, `internal/layerfs`, `internal/diff`)**:
   - Builds a bounded `ReviewInput` over `local`, `git-tree`, or `layerfs` backends, filtering excluded/generated paths and collecting repository rule files and checklist configs.
2. **Prompt Cache Prefix Invariant (`prompts/`, `internal/review/prompts.go`)**:
   - L0 (`prompts/system.md` + tool schemas), L1 (`prompts/context-repo.md`), and L2 (`prompts/context-change.md`) stay byte-identical across every agent in a review to maximize KV cache reuse.
   - Internal reasoning and intermediate handoffs default to English; user-facing findings, recheck notes, and direction assessments use the configured output language (`zh`, `en`, `ja`).
   - `internal/plan` computes deterministic change hints (`ChangeHints`) injected into task prompts.
3. **Execution Stages (`internal/review`)**:
   - **Survey -> Planner -> Directions -> Recheck** (`run.go`, `handoff.go`, `launch_gate.go`, `wrapup.go`, `recheck_evidence.go`): all non-empty changes run a factual Survey pass before judgment, plan independent review directions, fan out direction reviewers with a prompt-cache warmup `launchGate` and peer wrap-up signals, and verify prior findings on incremental PR updates.
   - **Context-Window Safety Fuse** (`internal/agent/safety_fuse.go`): tracks reported prompt usage plus new tool-output token deltas, trims oversized tool results deterministically, compacts tail turns below hard window limits when needed, and bounds wrap-up `MaxTokens`.
   - **Artifacts & Telemetry** (`artifacts.go`, `manifest.go`, `metrics.go`, `checkpoint.go`): full review runs write `usage.json`, `manifest.json`, and `metrics.json`, and persist two-tier stage/turn checkpoints for resume and pool failover.

### Background Service & Scheduling (`internal/serve`, `internal/engine`, `internal/watch`, `internal/policy`, `internal/state`)

- `internal/watch` handles repository discovery, open PR scanning, and bounded single-PR probes over `internal/gh`'s paced `ReadScheduler`.
- `internal/policy` owns eligibility decisions (`Decide`), auto-post gating (`ShouldAutoPost`), endpoint circuit breakers (`BreakerSet`), and GitHub read cooldowns (`GitHubReadGate`).
- `internal/engine` runs a single actor loop coordinating watch polls, fast-lane local manual requests, CI preflight windows, batch retries, `/margo recheck` follow-ups (`internal/followup`), and publish reconciliation over `internal/state`.
- `internal/runner` resolves models/pools (`internal/llm`), performs cached best-effort remote context-window lookup, collects linked issues and PR discussion context (`tools.Discussions`), and drives `review.Run` with checkpoint reuse and pool overflow/failover.

## Development

```sh
gofmt -l cmd internal prompts
go vet ./...
go test ./...
```

To run an offline evaluation case: `go run ./cmd/margo-eval run eval/cases/CASE.json --model MODEL_ID`.

## Evaluation & Acceptance Records

- [Code Review Benchmark](benchmarks.md) — Margo, Codex, Pi and Doro on 20 public pull requests, with fixed budgets and a separate Margo retry analysis.
- [Offline Evaluation & Experiment Switches](../eval/EXPERIMENTS.md) — paired A/B evaluation workflow (`--conservative-filter`, `--reasoning-first`, `--search-checkpoint`) and decision criteria.
- [GitHub Recovery & PR Scheduling Acceptance (G01-G12)](github-recovery-acceptance.md) — PR lifecycle state machine, backoff curves, restart recovery, and offline lifecycle verification.
- [Repository Settings Acceptance (R01-R11)](repo-settings-acceptance.md) — tray repository discovery, auto-review scope, external repository walkthrough, and regression commands.
- [Desktop UI Acceptance Record (T00-T16)](desktop-ui-acceptance.md) — historical desktop UI overhaul delivery index, localization/theme checks, and screenshot baselines.
