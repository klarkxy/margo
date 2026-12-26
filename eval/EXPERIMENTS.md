# Offline Evaluation Harness & Experiment Switches (O10)

This document records the commands and decision criteria for running paired A/B evaluations on `eval/cases/` and locally exported `Alibaba-Aone/aacr-bench` datasets once the Margo review pipeline stabilizes.

All evaluation commands operate strictly offline with respect to GitHub: `cmd/margo-eval` never writes to real GitHub repositories or pull requests, and only writes reports (`report.json`, `metrics.json`, `usage.json`, `manifest.json`) under the local `--out` or cache directory.

## Available Experiment Flags in `margo-eval` (Opt-In for Paired A/B Baselines)

All three experiments preserve the byte-identical L0-L2 prompt cache prefix (`prompts/system.md`, `prompts/context-repo.md`, `prompts/context-change.md`):

1. **`--conservative-filter`**: Enables the post-dedupe conservative secondary filter (`internal/review/conservative_filter.go`) in offline eval runs (opt-in in `margo-eval` for clean A/B comparisons; ON by default in normal Margo reviews unless `"conservative_filter": false` is set in `config.json`). Evaluates `bug`, `security`, and `investigate` findings with asymmetric loss framing, protected-subject removal veto for 5 core categories, a 3-ground removal bar (`ground_a_absent_from_diff`, `ground_b_literal_contradiction`, `ground_c_unverified_external_speculation`), hard repo-grounded contradiction guards blocking external-dependency removal or downgrade on repository-proven defects, non-destructive `downgrade_to_investigate` for partially external-dependent claims and purely pre-existing untouched issues (with deterministic diff added-line guard), low effort capping (direct Codex Astra retains the survey effort for prefix reuse), zero-LLM no-op when zero findings exist, fail-open error handling, and `analysis`-before-`comment_ids`/`downgrade_to_investigate` schema ordering.
   - Note: Deterministic zero-LLM evidence citation checks (`internal/review/evidence_verify.go`) run non-destructively on every review and record `evidence_check` in `report.json` without extra LLM calls.
2. **`--reasoning-first`**: Enables task-level reasoning-before-decision JSON schemas (`internal/review/reasoning_first.go`) placing `scenario`/`evidence`/`summary`/`note` before `kind`/`severity`/`assessment.verdict`/`recheck.status`.
3. **`--search-checkpoint N`** (e.g. `5`): Appends one cache-safe `user` checkpoint reminder after `N` read-only search rounds on multi-file reviews (`internal/agent/search_checkpoint.go`), preserving Anthropic role alternation.

## Running Paired A/B Evaluations

Single case from `eval/cases/`:

```bash
# Baseline (all experiments OFF)
go run ./cmd/margo-eval run eval/cases/<case>.json --model <model> --out ./eval-out/base

# Treatment (toggle one experiment at a time for clean attribution)
go run ./cmd/margo-eval run eval/cases/<case>.json --model <model> --conservative-filter --out ./eval-out/filter
go run ./cmd/margo-eval run eval/cases/<case>.json --model <model> --reasoning-first --out ./eval-out/reasoning-first
go run ./cmd/margo-eval run eval/cases/<case>.json --model <model> --search-checkpoint 5 --out ./eval-out/checkpoint

# Offline paired comparison (writes comparison.json and comparison.md)
go run ./cmd/margo-eval compare ./eval-out/base ./eval-out/filter --label-a baseline --label-b conservative-filter --out ./eval-out/cmp-filter
```

Locally exported `Alibaba-Aone/aacr-bench` JSON / JSONL dataset (never commit external datasets to this repo):

```bash
# Baseline on local AACR-Bench export
go run ./cmd/margo-eval aacr /path/to/aacr-bench.jsonl --repo-root /path/to/local-repos --limit 50 --model <model> --out ./eval-out/aacr-base

# Treatment
go run ./cmd/margo-eval aacr /path/to/aacr-bench.jsonl --repo-root /path/to/local-repos --limit 50 --model <model> --conservative-filter --out ./eval-out/aacr-filter

# Paired comparison across matched samples
go run ./cmd/margo-eval compare ./eval-out/aacr-base ./eval-out/aacr-filter --label-a baseline --label-b conservative-filter --out ./eval-out/aacr-cmp-filter
```

## Decision Rubric (For Future Live A/B Runs)

For each experiment, inspect `comparison.json` / `comparison.md` across paired cases before changing defaults:

- **Promote to default ON**: Net F1 gain with non-regressing recall (no loss of protected-category bugs), lower or equal known false positives, preserved cache hit rate, and acceptable token/latency overhead.
- **Keep opt-in**: Positive precision or recall trade-off only for specific workloads or with material latency/token cost.
- **Drop**: Zero or negative F1 / recall regression, or cache-hit degradation without compensating quality gain.
