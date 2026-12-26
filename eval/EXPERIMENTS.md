# Offline evaluation and experiment switches

The [paired study for #368](paired-368/README.md) includes six public changes, four arms per change, the measurement files, and a second pass over the reference matches. Replaying the comparisons uses no model or GitHub calls.

## Boundaries

- Use `run --local-repo DIR` for a case in `eval/cases`. It skips the case's setup commands, clone and fetch. The legacy `run` path **without** this flag can clone, fetch, check out and execute the trusted case's setup commands.
- `aacr` accepts local Git snapshots or an inline patch. Missing local commits without a patch produce a failed case. There is no clone or fetch fallback. Local snapshots resolve Git revisions (including legacy branch and tag names) to commit IDs without fetching. They use private temporary Git metadata backed by the supplied object database. Unset Git directory, worktree, index and object overrides before running. They ignore uncommitted edits. Use trusted snapshots and a dedicated config, cache, log and temporary directory.
- A live review sends the selected input to the configured model. These commands do not post reviews, issues or comments. Keep Git network protocols disabled during offline studies. Store raw input, review logs, and model text outside the repository.
- The output directory holds `report.json` and `report.md` for one case. AACR additionally writes `suite.json` and `suite.md` with case reports under `cases/<id>/`. Each report's `log_dir` points to the separate local `usage.json`, `metrics.json` and `manifest.json`.

## Switches

The eval baseline disables all three switches. Task prompts and additional turns leave the shared L0–L2 prefix unchanged.

| Treatment | What changes |
| --- | --- |
| `--conservative-filter` | Runs the post-dedupe filter on bug, security and investigate findings. Normal reviews enable it by default. Direct Codex Astra uses the reviewer effort for prefix reuse as of #428. The study predates this change. After #419, the filter includes Ground C for unverified dependency or asset speculation, repo-contradiction guards, protected categories and downgrade decisions. Zero candidates require no model call. An error can fail open. Deterministic citation checks run in **all** arms before filtering. |
| `--reasoning-first` | Requests evidence before classification and a summary before the planner verdict. Range reviews have no prior findings, so this does not exercise the separate recheck path. The findings schema and example now preserve the same fields and constraints as the default, including optional string `existing_code`. The archived #368 study used `cde2f521`, where the experimental schema and example omitted that field. It predates the fix. |
| `--search-checkpoint 5` | For multi-file reviews, each eligible direction can append a single user reminder after five read-only search rounds. Count actual triggers in agent stats. Survey and planner turns contribute to cost but do not trigger this reminder. |

## Run one case

Set `MODEL` to the selected endpoint and `OUT` to a new local directory. Supply a snapshot containing both case revisions in `REPO`. Use the same settings for each arm and change only the experiment flag.

```bash
casefile=eval/cases/ds-bot-pr2661-a79c87ee.json
common=(--local-repo "$REPO" --model "$MODEL" --effort low --plan survey --timeout 8m)
go run ./cmd/margo-eval run "$casefile" "${common[@]}" --out "$OUT/base"
go run ./cmd/margo-eval run "$casefile" "${common[@]}" --out "$OUT/filter" --conservative-filter
go run ./cmd/margo-eval run "$casefile" "${common[@]}" --out "$OUT/reason" --reasoning-first
go run ./cmd/margo-eval run "$casefile" "${common[@]}" --out "$OUT/check" --search-checkpoint 5
```

## AACR-Bench

Use the local `data/v2.1/dataset.json` export from [Alibaba-Aone/aacr-bench](https://huggingface.co/datasets/Alibaba-Aone/aacr-bench) and the corresponding [repository snapshots](https://huggingface.co/datasets/Alibaba-Aone/aacr-bench-repos). Verify archive hashes against the release's `repos/SHA256SUMS`. Preserve Git objects and shallow boundaries. Supply either `<root>/owner/repo` or the archive layout `<root>/owner__repo`.

The flat export has one row per reference comment. The adapter groups by PR URL and both commits, preserving first occurrence. `pr_source_commit` supplies the base revision and `pr_target_commit` the reviewed head. Git computes the merge base. `from_line` and `to_line` are inclusive right-side coordinates. Numeric label 1 adds an expected finding and 0 adds a known negative. Unsupported sides and invalid labels fail parsing. The notes stay in scoring metadata. Legacy per-PR JSON, JSONL, wrappers, inline patches and explicit `local_repo` paths remain supported. With `--repo-root`, keep the checkout, Git metadata and object directory under that root, including the targets of directory links.

```bash
go run ./cmd/margo-eval aacr "$DATASET" --repo-root "$REPOS" \
  --sample browser-use-browser-use-857 --model "$MODEL" --effort low \
  --plan survey --timeout 8m --out "$OUT/base"
```

`--sample` selects the sanitized case ID. An unknown ID stops before model resolution. Explicitly empty `--sample`, `--repo-root` and `--local-repo` values are rejected. `--limit N` counts grouped samples. Omitting both options runs the entire export.

## Replay and interpret

```bash
for arm in filter reason check; do
  go run ./cmd/margo-eval compare "$OUT/base" "$OUT/$arm" \
    --strict --label-b "$arm" --out "$OUT/cmp-$arm"
done
```

Use `--strict` for paired measurements with recorded base and head IDs. It rejects missing or duplicate cases, incomplete runs, filter failures, inconsistent settings, mismatched revisions, differing expected labels and negative counts. The default comparison remains useful for inspecting older results or partial intersections. Check that the intended switches differ. The strict check cannot establish identical binaries or identical unrecorded negative annotations.

The comparison reports micro-averaged location matches, distinct known-negative hits, matching planner verdicts among complete pairs with both verdicts, summed latency and token counts, total agent turns and actual checkpoint firings. Matching uses the same path and overlapping head range with a ten-line tolerance, taking the first unassigned finding. Multiple plausible findings near one line need separate review. Unlabeled findings can be real defects. The known-negative hit fraction is restricted to annotated negatives. The input cache rate weights by input tokens, and reasoning is already included in output.

A default change needs reproducible quality gains without material recall, safety, latency or cost regressions. Check actual filter actions and checkpoint exposure before inferring causality.
