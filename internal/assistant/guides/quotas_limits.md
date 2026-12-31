# Quotas, Token Budgets, Concurrency, and Pauses

## Automatic Watch Quotas (Wait, Not Drop)
- `watch.limits.per_hour`: max auto-watch starts per rolling hour (default `3`; `0` restores `3`).
- `watch.limits.per_day`: max auto-watch starts per rolling 24 hours (default `20`; `0` restores `20`).
- `watch.limits.tokens_per_day`, `owners[].tokens_per_day` and `repos[].tokens_per_day` apply independently over the local calendar day (`0` = unlimited at that scope). Each owner shares one budget across all its repositories. Finished attempts including manual reviews count toward usage.
- Both automatic PR reviews and `/margo recheck` share these limits.
- Hitting a quota puts PRs into `wait` (`quota_hour`, `quota_day`, `token_budget_global`, `token_budget_owner`, `token_budget_repo`) until reset. Manual reviews still run.

## Concurrency and Manual Express Priority
- `concurrency` (default `2`): max simultaneous PR reviews.
- `worker_concurrency` (default `8` when unset/`0`): max concurrent sub-agent workers across all models. Queued PRs start only when both a PR slot and a free worker slot are available.
- Direct manual reviews (`request_review`, `margo pr`, tray manual submit) have express priority: when background jobs fill `concurrency` and worker capacity is free, a manual review borrows `+1` express PR slot without canceling background runs, and jumps ahead in worker and GitHub read queues.

## Pause, Holds, and Rate Limits
- Pausing watch (`pause_watch`) stops automatic watch starts, follow-up reply polling, and CI check retries, while keeping manual reviews and discovery metadata refreshes working.
- GitHub polling reserves the last 10 remaining API requests per window and uses `ETag` caching; rate-limited repos wait for reset rather than failing PRs. Per-endpoint LLM breakers (`breaker_open`) pause retries until cooldown ends.
