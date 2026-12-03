# Margo

<p align="center">
  <img src="docs/assets/margo.png" alt="Margo, drawn in crayon: a girl with purple eyes in a checkered top hat with flowers, smiling with her chin on her gloved hands" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[简体中文](docs/README.zh-CN.md)

Margo is a local-first code review agent for diffs. It inspects uncommitted changes, committed ranges, and GitHub pull requests using read-only repository tools, reports findings without a false-positive filter, and outputs terminal text, JSON, Markdown, or local GitHub review drafts.

Status: early development. Local review, GitHub PR drafts with confirmed posting, the background service (queue, PR polling, retries), incremental re-review, and the native desktop tray are implemented; the tray UI has not yet been manually tested on a real desktop.

## Install

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

Margo requires `git` on `PATH`.

## Usage

Review uncommitted changes in the current repository:

```sh
margo review
```

Running `margo` with no subcommand is equivalent to `margo review`.

Review a committed range against its merge base:

```sh
margo review --base <revision> [--head <revision>]
```

Choose output format and execution options:

```sh
margo review --json
margo review --md
margo review -v --model deepseek/deepseek-flash --effort low --plan survey --timeout 45m
```

`--plan` accepts `survey` (the default: survey the change first, then fork into direction reviewers) or `groups` (file-group reviewers). Margo does not run a verification pass to suppress findings; whether a finding is a false positive is left to the reader or the agent invoking Margo.

List tool-capable models available from your configured providers, or save a selection non-interactively:

```sh
margo models
margo models --set deepseek/deepseek-flash
margo models --set openai/gpt-6.2-astra --repo owner/repo
margo models --repo .
```

`--set` accepts only IDs present in the tool-capable model list. `--repo` updates a repository entry instead of the global default: an `owner/repo` value matches by entry name (case-insensitively) and creates an entry if needed; `.` or another existing path resolves to the git top-level, matches by path, and creates an entry named after the first GitHub remote when available. Interactive selection saves to the same target.

Check which streaming protocol works best for a model:

```sh
margo doctor [model]
```

## Model setup

Configure model providers in `os.UserConfigDir()/margo/config.json`. Margo supports `openai-chat`, `openai-responses`, and `anthropic` streaming protocols. API keys are read only from the environment variables named by `api_key_env`; Margo never stores plaintext keys.

```json
{
  "providers": [
    {
      "name": "deepseek",
      "protocol": "openai-chat",
      "base_url": "https://api.deepseek.com/v1",
      "api_key_env": "DEEPSEEK_API_KEY"
    }
  ]
}
```

If no providers are explicitly configured, Margo also checks for a local `magpie` gateway on `127.0.0.1` (default port `3425`, or the `port` value read from magpie's settings). When detected, it uses the gateway key `magpie-margo` and lists gateway models via `margo models`.

A provider with `protocol` set in the configuration is used as-is without probing. Otherwise, for magpie models that advertise `native_endpoints`, Margo chooses the protocol from those endpoints without running doctor; otherwise, if no doctor result is cached for a model, Margo runs protocol checks automatically before starting a review. If the magpie model list itself cannot be fetched even after a retry, the review fails with an error instead of falling back to doctor unless the provider protocol is configured; with a configured protocol the review continues, warning that the context window is unknown.

## Review configuration

`--timeout` sets a wall-clock limit for the entire review. `idle_timeout` sets the model-stream inactivity limit; SSE comment keepalives reset the idle timer. Model, effort, and timeout settings live in `os.UserConfigDir()/margo/config.json`:

```json
{
  "model": "deepseek/deepseek-flash",
  "effort": "high",
  "idle_timeout": "2m",
  "timeout": "45m",
  "models": {
    "anthropic/claude-sonnet-5-5": { "effort": "high", "idle_timeout": "5m" }
  },
  "github": { "user": "margorita114514" },
  "watch": { "auto_post": false, "owners": ["klarkxy"] },
  "labels": {
    "approved": "review/approved",
    "changes_requested": "review/changes-requested",
    "needs_decision": "review/needs-decision",
    "re_review": "review/re-review",
    "reviewer": "reviewed-by/other"
  },
  "repos": [
    {
      "name": "owner/repo",
      "path": "/path/to/local/clone",
      "model": "openai/gpt-6.2-astra",
      "effort": "low"
    }
  ]
}
```

Selection precedence:

- `model`: `--model` > matched repo entry's `model` > top-level `model`
- `effort`: `--effort` > matched repo entry's `effort` > `models[model].effort` > top-level `effort`
- `idle_timeout`: `models[model].idle_timeout` > top-level `idle_timeout` > `2m`
- `timeout`: `--timeout` > top-level `timeout` > no limit

Keys under `models` match the final selected model ID, whether it came from a flag, a repo entry, or the top-level config. Before running, Margo prints `model: <id> (<source>)` to stderr, where `<source>` is `flag`, `repo <name-or-path>`, or `config`.

`watch.auto_post` defaults to `false`. When it is `true`, successful service jobs (queued and polled reviews) post their drafts through the same path as manual posting, without additional content filtering; direct `margo pr` runs are unchanged. If automatic posting fails, the draft remains open for manual posting and the failure is written to the service log.

The `labels` values shown above are the DS-Bot convention as an example. The block is optional and empty by default; when all fields are empty Margo makes no label API calls. After a successful post, Margo removes the configured verdict and re-review labels except the current verdict's label, then adds the verdict and reviewer labels that already exist in the repository. It never creates labels, and label API failures become warnings rather than posting failures.

`watch.owners` enables owner-wide discovery for the service: at most once per hour per owner Margo lists the owner's repositories, skips forks, archived and disabled repositories, and watches them together with explicit `repos[]` entries. Explicit entries keep their path/model/effort settings. Discovered repositories without a configured path are cloned lazily under the Margo cache in `repos/<owner>/<repo>` when a job first needs them; `margo pr` uses the same fallback for owners in `watch.owners`.

For `margo pr`, Margo matches the repo entry whose `name` equals the pull request's `owner/repo` (case-insensitively). For `margo review`, Margo first matches the git top-level path against repo entry paths, then falls back to matching entry names against the repository's git remotes. No model, effort, or timeout setting is ever read from the reviewed repository; its path and remotes are used only to locate the matching entry in `config.json`.

## GitHub pull request reviews

Create a local review draft for an open pull request:

```sh
margo pr owner/repo#123 --model deepseek/deepseek-flash
margo pr owner/repo#123 --full
```

The argument can also be a pull request URL. Margo locates the local clone by looking up a `repos` entry in `os.UserConfigDir()/margo/config.json` whose `name` matches `owner/repo` (case-insensitively):

```json
{
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone" }
  ]
}
```

If no entry matches, Margo uses the current directory when one of its git remotes points to that GitHub repository. The command fetches `refs/pull/<number>/head` into `refs/margo/pull/<number>/head`, reviews the merge-base range in a temporary worktree, and saves a draft to the SQLite database at `os.UserCacheDir()/margo/state/margo.db`. A direct `margo pr` run never posts a review automatically. Legacy drafts in `drafts/*.json` are imported on first use and moved to `drafts.migrated/`. Saving a new draft marks older unposted drafts for the same pull request as `stale`.

After a review has been posted, subsequent `margo pr` runs for the same pull request perform an incremental re-review whenever the new head is a linear descendant of the previously reviewed head: reviewers see only the new commits, while the file list and line anchoring still cover the full pull request. Previously published findings are not reported again; Margo rechecks open ones and replies in the original thread once they are fixed. Force pushes, merge commits, a changed merge base, or `--full` trigger a full review. When incremental data is present, JSON output includes `since` and `rechecks`.

Each `margo pr` run is recorded as a job and prints `Job: <id>` to stderr. With `--json`, stdout includes `draft_id`, `job_id`, `findings`, and the same `metadata` as `margo review --json`.

Inspect drafts, preview exact posting output, and manage recorded jobs:

```sh
margo drafts [--json]
margo drafts <draft-id> [--json]
margo jobs [job-id] [--json]
margo jobs wait <job-id> [--json]
margo jobs retry <job-id>
margo jobs discard <job-id>
```

Run the local background service to poll watched repositories and execute queued reviews, or enqueue a pull request instead of reviewing it in the foreground:

```sh
margo serve
margo pr owner/repo#123 --queue [--json]
```

Post a draft after inspecting its preview:

```sh
margo post <draft-id>
margo post <draft-id> --drop <finding-id>[,<finding-id>...]
margo post <draft-id> --yes
margo post <draft-id> --yes --json
```

When standard input is a terminal, `margo post` prompts for confirmation. In non-interactive environments, `--yes` is required; `--json` also requires `--yes` and outputs `review_id` and `html_url`. A draft can only be posted by one process at a time. Posting refuses drafts that were already posted, drafts that are not `open`, closed pull requests, and drafts whose pull request head SHA has changed (the last two mark the draft `stale`). A successful post creates a single GitHub review with `event` fixed to `COMMENT`: attachable findings become inline comments and remaining findings go into the review body. Even a draft with zero postable findings and zero resolved rechecks is posted as a body-only review, which becomes the baseline for the next incremental review.

The review body starts with Margo's hidden head metadata, then `Review: <verdict>` and ``Reviewer: [Margo](https://github.com/klarkxy/margo) (<model>, effort <level>) @ `<sha7>` ``. In this line, Margo is a Markdown link to https://github.com/klarkxy/margo; the parentheses list the model name without its provider prefix (the part after the last `/`) and the reasoning effort as `effort <level>`, comma-separated, omitting either part when it is not recorded and omitting the parentheses entirely when both are empty. These two header lines are always English; the remaining sections use the configured language. The verdict is `changes-requested` when any posted new finding is critical or high severity or any critical/high-severity recheck remains `open`; otherwise it is `needs-decision` when the review has incomplete directions, files excluded because of the size limit or an agent failure, or any critical/high-severity recheck is `unclear`; otherwise it is `approved`. Resolved rechecks and `open`/`unclear` rechecks for findings at medium severity or below do not affect the verdict. Findings at medium severity or below are still posted, and zero new findings do not by themselves prevent `approved`.

Only `bug` and `security` findings are posted. Legacy `investigate` findings are never posted and appear in local previews as not posted.

Discard a draft (the record is retained with status `discarded`):

```sh
margo discard <draft-id>
```

Exit codes:

- `0`: success, with or without findings
- `1`: runtime failure
- `2`: invalid arguments or configuration
- `3`: refused or canceled (for example, a stale or already-posted draft, declined confirmation, or Ctrl-C)

## Desktop tray

`margo-tray` is an optional native desktop tray application. `margo-tray.exe` is self-contained: double-clicking it starts its own background service in a separate process through the hidden `margo-tray serve` subcommand, so tray use does not require `margo.exe`. The tray UI communicates exclusively with the local service API, sends notifications for review-ready drafts and failed jobs, and lets you inspect, drop, post, retry, or manually trigger reviews. Closing the window hides it; use the tray menu's quit action to exit the tray. The background service continues running after the tray exits. `margo.exe` is still required for command-line use.

Build as a GUI executable on Windows:

```sh
go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray
```

Build on other desktop platforms:

```sh
go build ./cmd/margo-tray
```

## GitHub authentication

When `github.user` is empty, GitHub tokens are resolved in order: `GH_TOKEN`, `GITHUB_TOKEN`, then `gh auth token`. When `github.user` is set, the token comes only from `gh auth token --hostname github.com --user <user>`; before the first write Margo verifies `GET /user` and refuses to write if the login does not match, so reviews cannot be posted under the wrong account. `margo pr` uses the token to read pull request metadata and `margo post` uses it to publish reviews. The token stays strictly inside the GitHub client and is never written to prompts, drafts, logs, command lines, `.git/config`, or error messages; for cached clones it is injected into git subprocess environments only. `github.user` is read once at service startup; changes need a service restart. Note that `watch.who` compares PR authors against the token account: with `github.user` set, the default `who` of `mine` matches the bot account, not you, so set `who` to `requested` or `all` (the service warns at startup about this combination).

## License

Copyright 2026 klarkxy. Margo is licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
