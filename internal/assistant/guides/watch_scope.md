# Watch Scope, Forks, and Upstream Sync

## What Margo Monitors
- Automatic watching only polls **open pull requests** (`GET /repos/{owner}/{repo}/pulls?state=open&per_page=100`).
- Margo does **not** watch git pushes, branch updates, tags, commits outside PRs, or GitHub merge-upstream events.

## Forks and Upstream Sync
- By default (`watch.include_forks: false`), forks are excluded from owner discovery (`scope_reason: fork`).
- Setting `watch.include_forks: true` includes **non-archived, non-disabled** forks under `watch.owners`. Explicit `watch_mode: exclude` still excludes a fork; archived and disabled repos remain excluded from owner discovery.
- **GitHub's "Sync fork" button and direct local `git push` / `git merge` / `git rebase` do NOT create a PR and NEVER trigger Margo.**
- A fork only triggers automatic reviews when an actual **open PR** exists on that fork (for example, opened by a developer or a workflow/bot that creates sync PRs) and matches an active review rule.
- Margo has no built-in title/content filter for sync PRs; eligibility depends strictly on repo scope, PR state (open, non-draft), and `routes` (`repos`, `authors`, `who`).
- Including more repositories still adds one conditional ETag open-PR list check per watched repo per poll round, even when those repos have zero open PRs.

## Per-Repository `watch_mode` Precedence
1. `exclude` -> always excluded (`explicit_exclude`), even under `watch.owners`.
2. `include` -> always watched (`explicit_include`), even if fork, archived, or outside `watch.owners`.
3. `follow` (default/unset) -> follows `watch.owners` discovery (excludes `disabled`, `archived`, and `fork` unless `watch.include_forks: true`).

## Invitations, Blocks, and Holds
- Pending GitHub invitations appear as `invitation_only` and are not watched until accepted (`accept_repo_invitation` always requires explicit confirmation).
- Access/read errors or unverified discovery can put PRs/repos into `access_blocked`, `held`, `verification_pending`, or `pending_discovery` so Margo waits rather than falsely marking PRs closed or unwatched; previously watched blocked repos stay listed as `retained_blocked`.
