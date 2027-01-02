# Advanced reference

[Getting started](../README.md) · [User guide](guide.md) · [简体中文](reference.zh-CN.md) · [日本語](reference.ja.md)

This reference covers review settings, routing, resource limits, background behavior, and filesystem backends. For installation, provider setup, and everyday review tasks, start with the [user guide](guide.md).

## Config files and upgrades

Use `margo config path` to locate the file. New files use `"config_version": 1`. Write `routes` explicitly. Missing and empty route lists add no automatic review rules. A fresh install starts with a rule for your own PRs and automatic posting disabled. Legacy files retain their original interpretation.

`margo config validate`, `margo config explain` and `margo config migrate` are read-only. Review the effective rules, model, exclusions and backup path. To convert the exact revision you inspected, use `margo config migrate --apply --revision <revision>`. The first desktop or CLI save of an old file also backs up its original bytes in the same directory. Restore that backup before returning to an earlier build.

## Provider and model overrides

See [Connect a model](guide.md#connect-a-model) for the current presets and supported protocols. To list models, set a protocol override for one model, or route by repository or author:

```sh
margo models --filter claude
margo models --set upstream/claude-sonnet-4-5 --protocol anthropic
margo models --set upstream/deepseek-chat --repo owner/repo
margo models --set upstream/deepseek-chat --author 'dependabot[bot]'
```

Replace the example provider and model IDs with configured values. These commands work in PowerShell and POSIX shells.

## Model Pools and Declarative Routing

Combine models across providers into `@<pool>` aliases for sticky per-attempt execution and automatic failover (or `round_robin` load distribution). Within a single review attempt, Margo pins one pool member across all sub-agents to preserve L0-L2 prompt cache hits, isolates degraded endpoints with per-endpoint circuit breakers, and reuses completed review stages from checkpoints when failing over to a backup model:

```sh
margo pools add daily upstream/deepseek-chat deepseek/deepseek-chat --strategy failover --set-default
margo pools add heavy upstream/claude-opus-4-1 --strategy failover --effort high
margo doctor --quick @daily
```

`concurrency` caps how many PR reviews run at once (default 2), and `worker_concurrency` caps how many workers run at once across all models (default 8, model-independent). A queued PR only starts when both a PR slot and a free worker slot are available—so even 1–2 free workers let the next PR begin its survey and planner stages early, while a saturated worker pool never force-starts extra PRs. Direct local manual reviews (`margo pr`, `margo jobs retry`, `margo-tray` manual submissions, and local `POST /api/reviews`, excluding background `watch`, `batch_retry`, and `/margo recheck`) take priority over background work: when background jobs fill `concurrency` (and worker capacity is available), a direct local review can immediately borrow one express slot (`+1`) without aborting in-flight background reviews, and jumps ahead of background jobs in both the worker pool and the GitHub read scheduler. Per-model `max_concurrency` is optional and defaults to unlimited. In the tray, open **Global settings → Models and providers → Per-model settings**. You can also use `margo models --model <provider/model> --max-concurrency <N>` without changing your default `@pool`. A pool with `overflow` (`margo pools add --overflow`) lets a reviewer or recheck agent start on a later pool member when the attempt's model hits its per-model cap while global workers remain free; the agent stays on that member for its whole run and starts from the survey summary, while survey and planner always stay on the attempt's model:

```json
{
  "models": {
    "upstream/deepseek-chat": { "max_concurrency": 4 }
  },
  "pools": {
    "daily": { "models": ["upstream/deepseek-chat", "deepseek/deepseek-chat"], "overflow": true }
  }
}
```

For multi-repo and multi-organization setups, `routes` in `config.json` evaluates matching rules top-to-bottom per field (`repos` globs with `!` exclusions x `authors` `@login*` globs or GitHub roles such as `OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR`, `FIRST_TIME_CONTRIBUTOR`), taking precedence over `repos[]`, `owners[]`, and `people[]` entries:

```json
{
  "model": "@daily",
  "pools": {
    "daily": {
      "strategy": "failover",
      "models": ["upstream/deepseek-chat", "deepseek/deepseek-chat"]
    },
    "heavy": {
      "strategy": "failover",
      "models": ["upstream/claude-opus-4-1"],
      "effort": "high"
    }
  },
  "routes": [
    {
      "name": "bots-fast",
      "authors": ["@*bot*"],
      "model": "deepseek/deepseek-chat",
      "intensity": "light",
      "effort": "low"
    },
    {
      "name": "external-contributors",
      "authors": ["CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR"],
      "intensity": "heavy",
      "effort": "high"
    },
    {
      "name": "core-org",
      "repos": ["my-org/*", "!my-org/legacy-*"],
      "model": "@heavy"
    }
  ]
}
```

Inspect effective settings and rule attribution for any repository, author, and role combination:

```sh
margo config explain --repo my-org/service --author guest-dev --role CONTRIBUTOR
```

## Owner and repository settings and daily token budgets

In **Repositories**, select a user, organization or repository. The top-level `owners[]` array stores defaults for repositories owned by that GitHub login, including future repositories. `people[]` refers to PR authors. Only `watch.owners` selects accounts for automatic discovery. Setting or clearing owner overrides leaves that list and individual repositories intact. `owners[].include_forks` overrides `watch.include_forks` for discovery.

Use **Repositories → Add monitoring** to discover an owner’s repositories or watch a single repository. Edit ordered rules under **Review rules → Rules** and author defaults under **Review rules → PR authors**. In **Review rules → Test rules**, check a repository and author before enabling monitoring. Open **Assistant** from the sidebar for help.

The switch in **Publishing** changes `watch.auto_post` only. Explicit `repos[].auto_post`, `owners[].auto_post` and `routes[].auto_post` values survive both enabling and disabling that default. **Stop all now** disables the default and clears all explicit opt-ins. Explicit draft-only settings remain. Expanding automatic posting requires a verified GitHub account and confirmation of the scope.

For each supported field, the first matching rule that sets it wins, followed by `repos[]`, `owners[]`, author settings for model and effort, then global defaults. Explicit run flags take priority. Set `model`, `effort`, `intensity`, `plan`, `timeout`, `idle_timeout`, `language`, `max_lines`, `inline_min_severity`, `tokens_per_day`, `auto_review` and `auto_post` with `owners set` or `repos set`. Configure `generated_globs` in JSON. Patterns from all three scopes are combined.

`auto_review` chooses review or skip when explicit rules leave the decision open. `auto_post` controls publishing separately. Both flags and `--include-forks` accept `on`/`true`, `off`/`false`, or `inherit`/`default` to remove the override. An explicit value stays fixed when its parent changes. The owner’s daily token budget is shared across repositories. Global and individual repository budgets still apply.

```sh
margo owners set acme --include-forks off --auto-review off --auto-post off --tokens-per-day 2M
margo owners list --json
margo repos set acme/app --auto-review on
margo config explain --repo acme/app --author reviewer --requested=false --json
margo repos set acme/app --auto-review inherit
```

In this example, automatic reviews default to off for acme and on for acme/app. Compare `repo.auto_review` with `review.decision` and check `source` for the winning rule or setting. `owners list` shows only explicit overrides. To remove all of acme’s overrides, run `margo owners clear acme`.

```sh
# Configure per-repository model, review settings, daily token budget, and auto-post policy
margo repos set my-org/service --model @heavy --effort high --timeout 20m --idle-timeout 3m --language en --tokens-per-day 2M --auto-post false

# List configured repositories, clear one field with default/unlimited, or clear all review overrides
margo repos list
margo repos set my-org/service --tokens-per-day unlimited --auto-post default
margo repos clear my-org/service
```

Set global automatic watch limits (`watch.limits.per_hour`, `watch.limits.per_day`, and `watch.limits.tokens_per_day`) with `margo config limits`. Daily token budgets accept shorthand suffixes (`k`, `M`, `B`) or `unlimited`/`0` and apply to automatic watch reviews across the local calendar day (manual reviews still run). Inspect today's token usage and per-repository totals with `margo serve status`:

```sh
margo config limits --per-hour 5 --per-day 30 --tokens-per-day 10M
margo config limits --tokens-per-day unlimited
margo config explain --repo my-org/service
margo serve status
```

`max_lines` caps changed lines. A global `0` or omitted value means unlimited. For owners and repositories, `0`, `default` and `unlimited` restore inheritance. Negative values are invalid. The limit applies to watch reviews, single retries in the tray, batch retries and `margo jobs retry`. Starting a new manual review in the tray or with `margo pr` bypasses the limit. The count comes from the diff Margo will actually review (added plus deleted lines), so lockfiles, generated files, binaries and other excluded files do not count. An oversized pull request is skipped before any model call and recorded as `too_large`, which is not retried on the same head and is judged again after a new commit:

```sh
# Skip automatic reviews of pull requests above 5000 changed lines
margo repos set my-org/service --max-lines 5000

# Restore inheritance for this repository
margo repos set my-org/service --max-lines unlimited
margo config explain --repo my-org/service
```

A `too_large` attempt ID stays ineligible for `margo jobs retry` after a new commit or a limit change. Watch reviews reassess the new commit. To explicitly review the current head without the line limit, start a new manual review with `margo pr`.

With a global limit of 100, an owner limit of 500 and a repository limit of 5000, clearing the repository override restores 500. Clearing the owner limit as well restores 100.

GitHub shows five headings for three automation verdicts. `approved` displays “Ready to merge” or “Ready to merge with non-blocking comments” when the review publishes findings. `needs-decision` displays “Needs confirmation before merging” or “Unable to assess yet” for incomplete reviews. `changes-requested` always displays “Changes needed before merging”, even when coverage is incomplete.

The first two lines expose `Review:` and `Reviewer:` for automation. The localized recommendation follows. Each finding describes the trigger, actual behavior and available reproduction steps in its inline thread or the review body. An always-visible AI notice follows the recommendation. The overview and severity counts stay visible. Reproduction steps and past resolutions expand separately. Resolutions in existing threads count toward the total.

Set `inline_min_severity` to `none` to put all publishable findings, including critical ones, in a single review body per run. No inline threads are created for `/margo recheck`.

The same threshold controls visibility in the review body. Findings and pending rechecks below it stay collapsed, including errors. With `none`, all findings stay collapsed. The merge recommendation, AI disclaimer, PR introduction and counts remain visible. A decision question appears only when the final recommendation asks for confirmation.

`inline_min_severity` sets the lowest severity that still gets an inline review comment: `critical`, `error`, `warning`, `info` or `none`. The default is `warning`, so `info` findings go into a collapsible `<details>` block in the review summary instead of inline comments and notifications; `info` restores the previous behavior where every finding is an inline comment. Repository settings override owner settings, which override global defaults. `margo config explain --repo` reports the value and its source. The verdict still counts every finding, while local drafts, the tray detail view and `margo drafts preview` mark findings that will be folded. A published review keeps the threshold that was active when it was posted, so changing the setting later leaves existing history and reconciliation previews unchanged.

In **Global settings → Publishing**, set **Minimum inline severity**. To override it, select the owner or repository in **Repositories** and open **Model and review options**.

```sh
# Fold warning and info findings for one noisy repository
margo repos set my-org/service --inline-min-severity error

margo repos set my-org/service --inline-min-severity none

# Restore inheritance for this repository
margo repos set my-org/service --inline-min-severity default
margo config explain --repo my-org/service
```

`conservative_filter` controls the lightweight post-dedupe verification pass on `bug`, `security`, and `investigate` findings and defaults to `true`. It is a zero-LLM no-op when no findings exist, normally caps reasoning effort at `low`, fails open on error, vetoes deletion of core safety/compatibility categories, removes pure unverified external-dependency or binary-asset speculation (while hard-blocking external-dependency removal or downgrade on repository-grounded contradictions), and can downgrade partially external-dependent claims or untouched pre-existing claims to `investigate`. Set `"conservative_filter": false` in `config.json` to disable it (inspect with `margo config explain`).

GitHub credentials are required for `margo pr` and `margo post`; `margo serve` and `margo-tray` can start without credentials so you can sign in or import a dedicated Margo account from `margo-tray` (expand **GitHub connection** in **Settings**) or the CLI (`margo github login --web`, `margo github import [login]`, `printf '%s\n' "$TOKEN" | margo github login --token-stdin`). Dedicated credentials are stored in Margo's OS keyring namespace without modifying your terminal's default `gh` login, and switching accounts via `margo-tray` or `margo github use` applies live without restarting `margo serve`. When `github.user` is unset, Margo uses `GH_TOKEN`, `GITHUB_TOKEN`, or `gh auth token`; when `github.user` is set without a Margo keyring entry, Margo falls back to `gh auth token --hostname github.com --user <user>`.

For automatic screening, omitted or null `watch.authors` uses `OWNER`, `MEMBER` and `COLLABORATOR`. `CONTRIBUTOR` is valid but not a default. An explicit empty list matches nobody. An unknown role or surrounding whitespace pauses automatic screening until the list is corrected and confirmed; the tray never silently drops a role.

For large reviews, Margo checks whether a single planner turn reused at least 80% of its input. If compacting the survey saves little, reviewers on the same endpoint can reuse the original history. The per-worker context limits still apply. Other endpoints keep the compact handoff.

### Reading prompt-cache metrics

For each agent, `metrics.json` records `prompt_reuse` for completed model turns with reported input usage. Each bucket contains `input` (including cache writes) and `cache_read`. `first` is the first turn. For adjacent measured turns, `prior_sized` covers the smaller of their two input sizes and `growth` covers any increase. Cache reads count toward the earlier portion first. The size comparison cannot prove identical content. `unpaired` covers a resumed turn or a gap in usage data. Use `usage.json` for billed totals including failed requests.

For planners, `agents[].planner_outputs` records each tool-free reply in order. It shows acceptance, local normalization, the failing schema field or other rejection category without storing response text. Tool calls do not count as rejected plans.

Planner and direction tasks can refer to change hints and matching checklists already present in the inherited survey. Different or missing instructions are included in full.

## Review scope and planning

Margo counts added and deleted lines together. It excludes files over 3,000 changed lines. When the remaining changes exceed 20,000 lines, it prioritizes implementation code over tests, documentation, data and bulk removals. A deletion in a surviving implementation file keeps its priority unless it removes more than 400 lines and adds at most one line per ten removed. These limits apply to manual and automatic reviews. The separate `max_lines` setting controls automatic screening.

After a rebase, a new or changed size exclusion prevents Margo from skipping the review as unchanged. An identical excluded patch alone does not trigger a review. On either a regular push or a rebase, Margo runs a full review if a file that the last published review excluded for size now fits. An incremental review can cover a small edit while the full PR patch still exceeds the limit. Margo tracks the pending patch across published drafts, Git renames and temporary exclusions such as a generated-file label. The next eligible review includes the entire patch. If an older draft lacks reliable coverage information, Margo reviews the full PR to establish coverage. Incremental reviews resume after that review is published.

With all survey turn settings blank or zero, Margo asks for a handoff and then a tool-free summary after turns 2 and 5 for small changes, 4 and 8 for medium, 6 and 11 for large, and 10 and 15 for xlarge. The 20-turn ceiling includes the answer and corrections. Setting any positive survey turn value selects a fixed schedule for all change sizes. In the tray, expand **Advanced** in **Settings** to adjust these values. You can also set `"survey_turns": {"first_reminder": 10, "second_reminder": 15, "max": 20}` at the top level of the config file. Omitted or zero fields use defaults. Setting only the maximum schedules reminders near half and three quarters of the limit. The first reminder must precede the second, and the second must come at least three turns before the limit. The minimum limit is five. The final two turns are reserved for tool-free responses. Time or context limits can end the survey earlier.

Each reviewer gets a progress reminder after turn 10 and every 5 turns thereafter. These reminders leave tools available. There is no reviewer turn limit. Set the first turn and interval under **Advanced** in **Settings** or in the top-level `"reviewer_turns": {"first_reminder": 10, "interval": 5}` configuration. Omit a field or use zero for its default. Each direction resumes its own turn count from checkpoints. Time, context and cancellation safeguards still apply.

If the survey ends with an empty **Open questions** section or appears cut off, Margo allows one tool-free correction within the remaining turn and context limits. The last such heading must have content. An explicit `N/A` is valid. The correction reserves space for the provider’s actual output limit, including any required reasoning budget. If the correction cannot fit or the result is still incomplete, the review returns a retryable error before planning.

The planner normally uses `medium` reasoning effort, subject to explicit overrides. It lists directions before the assessment and splits the change into as many focused, independent directions as its subsystems, entry points and failure modes warrant, with no upper cap on direction count. Each direction should cover one risk with up to three focused questions.

Above 1,200 changed lines or 25 reviewed files, the plan must contain at least two distinct directions. Blank or repeated work does not count. An explicit `files` list takes priority over paths mentioned in the questions when at least one entry resolves. A unique filename, a rename alias and the full path to the same file identify one scope. Margo replans if a saved plan would need to drop or renumber directions. Only small and medium changes can fall back to a single **Full Change Review** after an invalid planner response. Cancellation, timeouts and provider errors never trigger this fallback.

## Inline Recheck Commands and Requirement Discussions

When `margo serve` publishes inline findings on a monitored open PR, authorized participants can ask Margo to verify a single finding on the current commit without pushing an empty commit. Reply in Margo's original inline thread with `/margo recheck` on its own line, optionally followed by counter-evidence or a code pointer on the next line:

```text
/margo recheck
Callers already acquire s.mu.Lock() before calling writeLocked.
```

- **Command and ownership scope**: Only inline review threads published by this local Margo instance under the current GitHub account on monitored open PRs are tracked. Ordinary discussion replies, `@`-mentions, Markdown quotes, fenced or inline code, other bots' or instances' threads, and general PR comments do not trigger a recheck.
- **Authorization**: Only human GitHub accounts (`type == "User"`) who are the current PR author or verified repository `maintain` or `admin` collaborators can trigger `/margo recheck`. Bot accounts, Margo's own replies and receipts, unauthorized users, and unverified permissions are ignored. Reply text is treated as untrusted investigation evidence only and never alters permissions or publishing settings.
- **Polling, budgets, and disabling**: Reply discovery polls only monitored repositories with active local Margo threads every 5 minutes via repository-level incremental listing (`GET /repos/{owner}/{repo}/pulls/comments` with conditional `ETag` reuse on empty windows) on a low-priority read queue that yields to normal review reads and stops when paused. Ordinary replies incur zero model calls. Explicit `/margo recheck` requests run only the targeted `Recheck` stage (not Survey, Planner, or full Reviewers), merge short-window triggers in the same thread, ignore edits to already-handled commands, and share automatic watch concurrency, hourly/daily review limits (`watch.limits.per_hour`, `watch.limits.per_day`), and daily token budgets (`watch.limits.tokens_per_day`, `owners[].tokens_per_day`, `repos[].tokens_per_day`). Set `{"watch":{"followup":false}}` in `config.json` (inspect with `margo config explain`) to disable follow-up polling and command execution while keeping normal push reviews and local history intact.
- **Publishing behavior**: Targeted rechecks update only the requested finding (`rebutted`, `resolved`, `open`, or `unclear` with current code/test evidence), leaving other open blockers and the whole-PR review baseline intact. Replies follow the effective auto-post policy (matching `routes[].auto_post`, then `repos[].auto_post`, `owners[].auto_post`, then global `watch.auto_post`), current publishing identity, and review language, and re-verify PR state, `HEAD`, identity, authorization, and thread status before running and before posting. When auto-post is disabled or the thread is already resolved, Margo keeps the pending reply draft locally (`margo drafts preview`, `margo post`, `margo discard`) and never closes or reopens GitHub threads automatically. Publish intents and markers reconcile after timeouts or restarts so each request produces at most one reply.
- **Requirement context**: PR reviews merge formal GitHub closing-issue links with same-repository description references into a bounded requirement catalog and expose a read-only `read_discussion` tool for paging through authorized linked issues and current PR comments on demand. Closing and requirement issues receive body space first. Background issue mentions share the rest of the 8,000-character budget. Related PR bodies remain available on demand. Omitted text does not indicate a read failure.

## Review deadlines and retries

The service limits each job to `watch.job_timeout` (45 minutes by default). Unless a flag, route, repository or global setting supplies `timeout`, the active review budget uses 80% of the time left after preparation. An explicit `0s` disables this inner timer. The job deadline still applies while waiting for workers.

New text, reasoning and tool call output reset the idle timer (`idle_timeout`, two minutes by default). Heartbeats and usage updates do not reset it. An active model turn can continue within the review and job budgets without a separate time limit. After two failed requests that together take at least one idle interval, the agent stops replaying that turn on the current endpoint.

Automatic attempts for one PR head share a wall-clock allowance of 1.5 times the job timeout. Only failed, timed-out and interrupted attempts count. A planned service handoff preserves the retry count and remaining time allowance. Tokens already used still count. A new manual request gets its own allowance. Failures lasting at least 30 minutes raise the usual retry delay to at least one sixth of that duration, capped at 15 minutes. Repeated HTTP 401 responses cool down the endpoint for 2, 4, 8 and then 16 minutes. A successful request clears the streak.

## CLI examples

```sh
# Local diff review (pass --fresh to ignore saved checkpoints)
margo
# Working tree (staged, unstaged and untracked changes) against merge-base(main, HEAD)
margo review --base main
margo review --base main --fresh
# Committed changes only: merge-base(main, HEAD)..HEAD
margo review --base main --head HEAD

# GitHub PR draft workflow
margo pr 'owner/repo#123'
margo pr 'owner/repo#123' --fresh
margo drafts
margo drafts preview <draft-id>
margo post <draft-id>
margo discard <draft-id>

# Background service and attempts
margo serve
margo serve status
margo jobs
margo pr 'owner/repo#123' --queue --json
margo jobs <request-id> --json
margo jobs wait <request-id> --timeout 2h --json
margo jobs retry <attempt-id>
```

A new `margo pr --queue` request keeps manual priority and follows the current auto-post rules for watched PRs. To keep the result local, use `--queue --draft-only`. Foreground reviews, manual retries, existing requests and previously saved drafts do not opt in. A newer CLI and service are both required.

`pr --queue --json` and `jobs retry --json` return a `request_id` even when `attempt_id` is still empty. Pass it to `jobs` to check the queue or to `jobs wait` to follow automatic retries. A repeated submission with the same options can reuse a pending request. Ctrl-C stops waiting for a reused request without canceling it. With an older service, the CLI can only follow an explicitly returned attempt ID.

When the service restarts, `margo pr` and `margo jobs wait <request-id>` spend up to one minute reconnecting to the same request. They check its PR and account without submitting another review. Once the service confirms the request is queued, normal waiting resumes. The original `--timeout` for `jobs wait` still applies. An attempt ID always refers to one attempt, including an interruption recorded during handoff.

Run `margo --help` for the command list, or `margo help <command> [<subcommand>]` for flags and examples, and `margo config explain` for effective defaults and precedence.

Key invariants:

- **Unified review pipeline**: Reviews use the unified pipeline: `Survey -> Planner -> Parallel Directions -> Recheck`. All agents in a review share byte-identical L0-L2 prompt cache prefixes (`prompts/system.md` + tools, `prompts/context-repo.md`, `prompts/context-change.md`), perform internal reasoning and intermediate handoffs in English, and write user-facing output in the configured language (`zh`, `en`, or `ja`). A deterministic context-window safety fuse trims oversized tool results and bounds wrap-up output when approaching the model context limit. Full review runs write structured `metrics.json`, `usage.json`, and `manifest.json` artifacts; `margo-tray` surfaces live worker streams and time-range usage telemetry via the local service API.
- **Resumable checkpoints**: Reviews persist two-tier checkpoints keyed by input fingerprint (`survey`, `planner`, per-direction `reviewer`, and `recheck` stages, plus intra-agent turn state on the same model endpoint). Interrupted runs, transient retries, `margo serve` restarts, and `@pool` failovers resume from completed work automatically; pass `--fresh` on `margo review`, `margo pr`, or `margo jobs retry` to start from scratch, and any diff change invalidates old checkpoints automatically. Legacy `plan: "groups"` and `intensity` settings remain accepted for config compatibility and run through the unified pipeline.
- With `watch.wait_for_checks` enabled, automatic reviews distinguish a confirmed empty CI result from an unreadable one (including 403/404). Failed or unreadable checks block the review. The same head is rechecked with exponential backoff for up to 24 hours in the running service, starting at the watch interval and doubling up to an hour. Longer configured intervals and rate-limit delays are respected. Pausing suspends these reads. After retries end, request a manual review or push a new commit. Confirmed pending CI retains its separate 30-minute wait from first seeing the head.
- `watch.who: requested` tracks individual reviewer requests, not team membership. If eligibility is lost before auto-post, the draft stays local. Restoring the request does not automatically repost an existing draft.
- Manual PR reviews keep drafts local. Watch and batch retries use the matching `routes[].auto_post`, then `repos[].auto_post`, `owners[].auto_post`, then `watch.auto_post`. Eligible watch failures can resume completed work from checkpoints up to `watch.max_retries` times (default 3).
- An upstream failure such as a provider rejection or stream idle timeout (`StreamIdle`) fails the attempt without a draft. If the active review budget expires before any direction finishes, the attempt fails. Otherwise, a time or turn limit can leave completed findings in a local draft. Failed or truncated rechecks cannot resolve findings. Incomplete drafts are never auto-posted. Even when posted manually, `partial` and `failed` reviews cannot be `approved`.
- If a draft is marked reconciliation pending after an interrupted publish, run `margo post <draft-id> --reconcile` to look up the original review without posting a duplicate.
- For a compatible update, run `margo serve restart` from the newly installed CLI. The replacement checks the configuration, waits for active writes, and takes ownership after the previous service closes its journal. The queue and discovery pause setting survive the switch. Running attempts are marked interrupted and resume from compatible saved checkpoints. An unfinished model call may repeat. The command waits for the new service to become ready. Check the running build with `margo serve status`.
- Local API 4 requires upgrading the `margo serve` daemon and `margo-tray` together using the same build. When upgrading from an earlier API, let active reviews finish, quit the tray, stop the service with `margo serve stop` and back up the state directory. Replace both executables, run `margo gui` and verify the running build with `margo serve status`. Older clients can lose owner and auto-review settings when saving.
- For compatible updates, restart the tray to load UI changes. For the first upgrade from a service without checkpoint restart, or when the API or state format changes, wait for work to finish, stop both processes and back up the state directory before upgrading.

## Filesystem backends and LayerFS

Git remains the only required external runtime. Configure the filesystem backend under the top-level `fs` block in `config.json`:

PR and committed range reviews default to `git-tree`. Git reads pinned objects directly. If preparation fails, Margo uses `local`. Local changes always use the current directory unless you explicitly request a snapshot with `margo review --fs layerfs`.

For committed reviews, `local` leases a private detached worktree. Clean checkouts can be reused across reviews. Concurrent reviews use separate directories. Idle checkouts retain source files in the private cache until eviction (one per repository, up to 16 or 5 GiB total, 24 hours idle, checked on release or pruning). These are eviction targets. Busy or unverified slots are skipped. Failed eviction attempts are logged and retried on subsequent sweeps. If all slots are unsafe, a separate temporary worktree is used.

With `layerfs`, preparation tries LayerFS, then Git objects, then a managed checkout. Regular imports with 128 or more changed asset paths use Git directly. A failed import can suppress further attempts for up to 30 minutes. Strict requests bypass this policy.

```json
{
  "fs": {
    "backend": "layerfs",
    "layerfs": {
      "command": "docker",
      "args": ["exec", "-i", "margo-layerfs", "layerfs"],
      "root": "/data/layerfs",
      "sync_timeout": "60s",
      "call_timeout": "15s"
    }
  }
}
```

Override the configured backend per command with `--fs` on `margo review` or `margo pr` (`local`, `git-tree`, `layerfs`, or CLI-only `layerfs-strict`). `layerfs-strict` fails immediately on backend errors instead of falling back. Strict PR reviews run in the foreground and print the result locally, with no service history or saved draft; the service API and `--queue` reject strict mode. Dependency searches prefer the pinned commit and label supplemental files from local installations. A truncated read needs a continuous byte offset and a proof from LayerFS to resume safely. Run `margo doctor` to check an enabled LayerFS configuration.

Build [LayerFS v2.0.0](https://github.com/Ephemeral-AI-Lab/layerfs/tree/1a8d46c24de70d217fa95e510c85beb2575ecfc6) from source. Margo invokes the 2.x JSON CLI directly, without MCP or FUSE. Set `fs.layerfs.command` to an executable path (or a wrapper such as `docker` with `fs.layerfs.args`, which requires `fs.layerfs.command`), or leave it empty for `PATH` lookup on Linux/macOS and WSL2 on Windows (`fs.layerfs.wsl_distro` selects the distribution). Use `fs.layerfs.root` to set the LayerFS store path; keep WSL stores on native Linux storage under `$HOME/.cache/margo/layerfs`, outside `/mnt`. When using `docker exec` or `podman exec` (`args[0] == "exec"`), Margo automatically injects `-e LAYERFS_CALLER=margo` and `-e LAYERFS_ROOT=<root>` right after `exec` (unless `LAYERFS_ROOT` is already passed via `-e`/`--env`) and initializes new projects inside the container via `/bin/sh` + `mktemp -d`. For `ssh`, Margo automatically forwards `LAYERFS_CALLER=margo` and `LAYERFS_ROOT=<root>` (unless already set in the remote command) with POSIX-quoted arguments. For other custom remote wrappers, set `LAYERFS_ROOT` in the remote command or remote environment if needed (automatic remote project initialization is supported for WSL2, `docker`/`podman exec`, and `ssh`). The managed `margo/layerfs` cache contains tracked file contents. Treat it as private and rebuildable from Git. SQLite WAL in NORMAL mode offers no power-loss durability guarantee.

For an external store, run `margo review --layerfs-root /home/me/layers --layerfs-project shop/api --layerfs-branch feature`. The comparison starts at the fork point unless you specify `--base`. Replace the branch option with `--base A --head B` to compare explicit refs. Only committed data is reviewed, and external projects have no Git fallback. LayerFS skips binary files in external searches and can omit large patches; Margo marks omitted patches as size exclusions. Managed snapshots skip blobs over 8 MiB, so snapshot searches can miss those files. Use `--fs local` or `--fs git-tree` for full Git search coverage.

## License

Copyright 2026 klarkxy. Licensed under the Apache License, Version 2.0. See [LICENSE](../LICENSE).
