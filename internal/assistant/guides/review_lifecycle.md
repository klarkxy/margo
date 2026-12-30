# Review Lifecycle, Checks, Timeouts, Retries, and Follow-Up

## Automatic Trigger Conditions
- Watched repos only auto-review PRs that are **open**, **non-draft** (`draft_pr` stays idle), **not locked without write access** (`locked_no_access`), and match a `review` rule.
- Reviewed/covered `HEAD` SHAs (`already_reviewed`) are skipped until a new commit changes `HEAD`.
- Manual reviews (`request_review`) bypass watch rules and `max_lines`.

## Debounce and CI Checks (`wait_for_checks`)
- `watch.debounce` (default `5m`) waits after first observing a `HEAD` SHA before starting auto-review.
- `watch.wait_for_checks` (default `true`):
  - **Pending CI**: waits up to `30m` from first seeing the head, then proceeds.
  - **Failed or unreadable CI** (including 403/404, distinct from confirmed-empty checks): blocks auto-review and rechecks with exponential backoff starting at `watch.interval` (default `2m`), doubling up to `1h`, capped at `24h` total. After 24h, waiting stops until a new commit or manual review. Pausing suspends these reads.

## Line Limits and Internal Diff Scoping
- `max_lines` applies to watch reviews and retries (new manual reviews bypass it). It counts added + deleted lines in the actual reviewed diff (excluding lockfiles, binaries, `generated_globs`).
- `0` differs by scope: globally `0`/unset = unlimited; on `repos[]`, `0` clears the repo override back to global (it does **not** exempt the repo from a global limit). Oversized PRs record `too_large` before any model call and do not auto-retry on the same head.
- Separately, all reviews (manual and auto) exclude single files over 3,000 changed lines and prioritize implementation code over tests/docs/data above 20,000 lines.

## Deadlines, Checkpoints, and Retries
- `watch.job_timeout` (default `45m`): total background job wall-clock cap (including worker wait).
- `timeout`: active review budget; unset uses 80% of remaining job time after preparation; `0s` disables the inner timer (job deadline still applies).
- `idle_timeout` (default `2m`): model stream stall timer; reset only by new text, reasoning, or tool-call output.
- Stage checkpoints (`survey`, `planner`, per-direction `reviewer`, `recheck`) persist by input fingerprint; transient failures, restarts, and `@pool` failovers resume completed stages automatically (`fresh: true` starts over).
- Auto-watch retries resumable failures up to `watch.max_retries` (default `3`; `0` disables), sharing a `1.5x watch.job_timeout` allowance per head. Terminal errors (`too_large`, `refused`, `canceled`, `timeout`, non-retryable rejections) do not auto-retry.

## Follow-Up and `/margo recheck`
- `watch.followup` (default `true`) polls watched repos with active local Margo threads every `5m` on a low-priority queue (pauses when watch is paused).
- Ordinary discussion replies incur **zero** model calls. Only `/margo recheck` on its own line in a thread published by this local Margo instance under the current account triggers targeted `Recheck`, and only from human users (`type == "User"`) who are the PR author or verified `maintain`/`admin` collaborators.
