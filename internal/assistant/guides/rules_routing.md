# Review Rules, Routing, and Setting Precedence

## Ordered `routes` Evaluation
- `routes` are evaluated top-to-bottom.
- **Review vs Skip**: the **first** matching rule with non-empty `action` (`review` or `skip`) decides eligibility.
- Rules with empty `action` (`""`) are model/option-only routes: they supply `model`/`effort`/`intensity`/`plan`/`timeout` (and `auto_post` if before or on the deciding rule), without deciding review vs skip.
- If no action-bearing rule matches, the PR is skipped (`no_rule_matched`). In `config_version: 1`, missing or empty `routes` add no automatic review rules. Legacy `watch.who` / `watch.authors` synthesize a trailing fallback rule when present.

## Matching Fields
- `repos`: case-insensitive `owner/repo` globs with `!` negations (empty matches all repos; any matching `!` vetoes).
- `authors`: GitHub roles (`OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR`, `FIRST_TIME_CONTRIBUTOR`, `FIRST_TIMER`, `MANNEQUIN`, `NONE`) and/or `@login*` globs (e.g. `@*bot*`), with `!` negations.
  - Legacy default `watch.authors` is `OWNER`, `MEMBER`, `COLLABORATOR` (excludes `CONTRIBUTOR` and `NONE`, which external bots typically have unless granted collaborator access). An explicit empty list matches nobody.
- `who`: `me` (author is the authenticated Margo user), `requested` (authenticated user is individually requested as reviewer, or already has a posted draft on this PR), plus `!me` / `!requested`.
  - `requested` tracks **individual** reviewer requests only, **not** GitHub team requests.
  - Unknown identity or reviewer list causes `wait` (`identity_unknown` / `reviewers_unknown`) rather than guessing.

## Field Precedence (Verify with `test_rules`)
- `model`: manual flag > first matching `routes[]` > `repos[]` > `people[]` > global `model`.
- `effort`: manual flag > first matching `routes[]` > `repos[]` > `people[]` > `@pool` > `models[]` > global `effort` > default.
- `intensity`, `plan`, `timeout`: manual flag > first matching `routes[]` > `repos[]` > global > default (`light`, `survey`, auto timeout).
- `idle_timeout`: `repos[]` > `@pool` > `models[]` > global > default (`2m`). Routes do not set `idle_timeout`.
- `max_lines`, `inline_min_severity`, `language`: `repos[]` > global > default (`0`, `warning`, `zh`).
- `auto_post`: matching `routes[]` (up to and including the deciding action rule) > `repos[]` > global `watch.auto_post` (`false`).
