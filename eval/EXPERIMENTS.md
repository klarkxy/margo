# Offline evaluation and experiment switches

The [paired study for #368](paired-368/README.md) includes six public changes, four arms per change, the measurement files, and a second pass over the reference matches. Replaying the comparisons uses no model or GitHub calls.

## Boundaries

- Use `run --local-repo DIR` for a case in `eval/cases`. It skips the case's setup commands, clone and fetch. The legacy `run` path **without** this flag can clone, fetch, check out and execute the trusted case's setup commands.
- `aacr` accepts local Git snapshots or an inline patch. Missing local commits without a patch produce a failed case. There is no clone or fetch fallback. Local snapshots resolve Git revisions (including legacy branch and tag names) to commit IDs without fetching. They use private temporary Git metadata backed by the supplied object database and ignore uncommitted edits. Unset Git directory, worktree, index, object, shallow-file and namespace overrides before running. The evaluator rejects `GIT_CONFIG_PARAMETERS` and numbered config overrides except `http.*` and `credential.*` settings. Git tracing on stderr is separate from parsed Git output. Use trusted snapshots and a dedicated config, cache, log and temporary directory.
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

The flat export has one row per reference comment. The adapter groups by PR URL and both commits, preserving first occurrence and normalizing the hexadecimal IDs to lowercase. Branch and tag names in legacy records retain their case. `pr_source_commit` supplies the base revision and `pr_target_commit` the reviewed head. Git computes the merge base. `from_line` and `to_line` are inclusive right-side coordinates. Numeric label 1 adds an expected finding and 0 adds a known negative. Unsupported sides and invalid labels fail parsing. The notes stay in scoring metadata. Use the documented lowercase JSON keys for both export formats. The adapter inspects the record shape before decoding typed fields. A legacy PR with a range or patch may carry upstream commit and coordinate metadata, including nulls. A flat row can carry an unrelated numeric ID. If a record supplies both a complete flat comment and a PR input, split the ambiguous record before loading.

Legacy per-PR JSON, JSONL, wrappers, inline patches and explicit `local_repo` paths remain supported. With `--repo-root`, a relative `local_repo` first selects an existing checkout relative to the process working directory if it is within the root. Otherwise it resolves relative to the root. When both exist, the working-directory candidate wins. Only a missing `.git` permits trying another layout. An access error stops the case. The checkout, per-worktree Git directory, common Git directory and objects must stay inside the root after link resolution. Use a self-contained snapshot. An `objects/info/alternates` file disqualifies a source repository under `--repo-root`, even when its alternate happens to be local to that root. This avoids following transitive object databases. The evaluator checks a declared checkout and its Git metadata under `--repo-root` even when a patch omits one or both revisions. A rejected boundary or Git environment fails the case.

```bash
go run ./cmd/margo-eval aacr "$DATASET" --repo-root "$REPOS" \
  --sample browser-use-browser-use-857 --model "$MODEL" --effort low \
  --plan survey --timeout 8m --out "$OUT/base"
```

An unavailable local checkout or unresolved revision permits fallback to a supplied patch. Only exit status 1 from `git rev-parse --verify --quiet` counts as an unresolved revision. Fatal Git errors, abnormal exits and cancellation stop the case. The CLI, per-case and suite Markdown and JSON (`snapshot_warning`) show the reason. If patch preparation also fails, the report keeps the original snapshot warning alongside the patch error. A patch supplied on its own has no fallback warning. Check the actual input type before interpreting a result.

`--sample` selects the sanitized case ID. An unknown ID stops before model resolution. Explicitly empty `--sample`, `--repo-root` and `--local-repo` values are rejected. `--limit N` counts grouped samples. Omitting both options runs the entire export.

## Replay and interpret

```bash
for arm in filter reason check; do
  go run ./cmd/margo-eval compare "$OUT/base" "$OUT/$arm" \
    --strict --label-b "$arm" --out "$OUT/cmp-$arm"
done
```

Use `--strict` for comparisons that inform an experiment decision. It checks every case before writing a comparison.

- Git runs record `input_kind=git`, the resolved base tip in `base`, the resolved `head`, and the actual diff origin in `merge_base`. This includes ordinary `run` with moving refs. All three IDs must match.
- Inline reviews record `input_kind=inline_patch` and `patch_sha256` over the exact decoded patch string, including trailing whitespace. Synthetic commit times and unavailable declared refs do not identify a patch. A Git range and a patch fallback cannot be paired. Both paths measure the wall time of `review.Run` only.
- Coverage must be `complete` on both sides, with the same positive `reviewed_files` count. Skipped inputs still produce diagnostic reports with zero calls, no planner verdict and no filter execution. A completed review with zero filter candidates records the enabled filter and zero evaluations. The kept count must match the final findings, and kept plus removed must match the number evaluated. Partial, failed, skipped or unverified results and filter errors are excluded from strict comparisons. The suite Markdown lists incomplete cases and shows the cause even when the filter kept every finding after an error.
- Both suite headers and cases must record the model, plan, effort and experiment settings. A blank plan is invalid. Explicit `"effort": ""` and `"experiments": {}` are valid defaults. Missing or null settings cannot establish a match.
- The case set, model settings, expected labels and negative counts must agree. Every reference needs a nonblank ID, a path and a valid line range. Compact reports that omit reference text require matching `expected_sha256` digests over the full ordered labels. Each known-negative hit must identify its label with a nonblank `known_id`. Each actual finding needs a nonempty ID unique across matched, known-negative and unmatched entries in that case. These entries must account for the entire finding total. Count each negative hit in the finding denominator and each distinct negative ID once in the negative metric.
- Reports need measured duration, all five usage counters, positive input usage across uncached input and cache reads or writes, and turn counts for survey, planner, reviewer and any executed filter. A supplied token total must agree with its components. The review metrics count completed turns with no reported input usage, including output-only replies. Strict comparison requires an explicit `zero_usage_turns` of zero. Prompt estimates never substitute for measured usage.
- A recorded search checkpoint requires a positive threshold, a multi-file input and a reviewer with enough turns for the search rounds and a subsequent reply. Enabling the experiment does not guarantee a trigger.

The default mode still reads legacy and partial reports. Planner agreement requires explicit `complete` coverage on both sides even in diagnostic mode. When strict validation fails, the CLI marks the JSON and Markdown as diagnostic only. Do not infer accuracy or cost changes from such comparisons. Verify the intended switches, review binary, PR context and negative annotations separately. Matching identities cannot establish that all run conditions were identical.

The comparison reports micro-averaged location matches, distinct known-negative hits, matching planner verdicts among complete pairs with two successful planner records and nonempty verdicts, summed latency and token counts, total agent turns and actual checkpoint firings. Matching uses the same path and overlapping head range with a ten-line tolerance, taking the first unassigned finding. Multiple plausible findings near one line need separate review. Unlabeled findings can be real defects. The known-negative hit fraction is restricted to annotated negatives. The input cache rate weights by input tokens, and reasoning is already included in output.

A default change needs reproducible quality gains without material recall, safety, latency or cost regressions. Check actual filter actions and checkpoint exposure before inferring causality.
