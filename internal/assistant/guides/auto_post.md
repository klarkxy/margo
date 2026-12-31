# Automatic Posting, Drafts, and Safety Guards

## Effective `auto_post` Precedence
Resolves in order (`EffectiveAutoPostFor`):
1. First matching `routes[].auto_post` **up to and including** the deciding `action` rule (later fallback rules never leak into an earlier match).
2. Per-repo `repos[].auto_post`.
3. Global `watch.auto_post` (default `false`, local drafts only).

Toggling global `watch.auto_post` changes only the global default; explicit `repos[].auto_post` and `routes[].auto_post` values survive both enabling and disabling it.

## Which Runs Auto-Post
- **Follow effective `auto_post`**: automatic `watch` reviews, `batch_retry`, `/margo recheck` replies, and `margo pr --queue` (unless `--draft-only`).
- **Always local drafts**: foreground/manual `margo pr`, desktop manual submissions, and manual single-PR retries.

## Guards That Keep Drafts Local
Even when effective `auto_post` is `true`, drafts stay local if:
- **Incomplete or failed review**: partial deadline drafts, incomplete directions, or failed/truncated rechecks never auto-post (`BlocksAutoPost`). Even posted manually, `partial` and `failed` reviews cannot be `approved`.
- **Changed state before publish**: PR closed, repo became unwatched, `requested` eligibility lost, write permission lost, or active GitHub account changed. Restoring a reviewer request does not retroactively auto-post an existing draft.
- **Resolved thread (`/margo recheck`)**: reply stays local; Margo never automatically reopens or closes GitHub threads.

## Inline Severity Folding
- Set `inline_min_severity` to `none` to publish one review per run with all publishable findings in the body and no inline threads. This leaves no new threads for `/margo recheck`.
- `inline_min_severity` (`critical`, `error`, `warning`, `info`, `none`; default `warning`) sets the lowest severity posted as inline comments. Lower severities (e.g. `info`) fold into a collapsible `<details>` block in the summary body while still counting in the verdict.

## Confirmation Gates and Emergency Stop
- Enabling or expanding `auto_post` scope (including adding `watch.owners`, enabling `watch.include_forks`, or adding `watch_mode: include` repos while `watch.auto_post` is enabled) triggers scope preview and explicit confirmation.
- `disable_all_auto_post` ("Stop all now" in Settings) disables global `watch.auto_post` and clears all explicit `true` opt-ins on `repos[]` and `routes[]`, keeping explicit `false` overrides intact.
- Publishing or discarding a draft (`manage_draft`) always requires an explicit confirmation card.
