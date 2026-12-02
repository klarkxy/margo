# Margo

<p align="center">
  <img src="docs/assets/margo.jpg" alt="Margo, drawn in crayon: a girl with purple eyes in a checkered top hat with flowers, smiling with her chin on her gloved hands" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[简体中文](docs/README.zh-CN.md)

Margo is a local-first code review agent for diffs. It reviews uncommitted changes, a committed range, or a GitHub pull request with read-only repository tools, reports findings without filtering them for false positives, and writes local terminal, JSON, Markdown, or review-draft output.

Status: early development. Local review, GitHub PR drafts with confirmed posting, the background service (queue, PR polling, retries), incremental re-review, and the tray are implemented; the tray has not yet been tested by hand on a real desktop.

## Install

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

Margo requires `git` on `PATH`.

## Use

Review uncommitted changes in the current repository:

```sh
margo review
```

Review a committed range at its merge base:

```sh
margo review --base <revision> [--head <revision>]
```

Choose output and execution options:

```sh
margo review --json
margo review --md
margo review -v --model klarkxy/deepseek-v4.1-flash --effort low --plan survey --timeout 45m
```

`--plan` accepts `survey` (the default: survey first, then fork into direction reviewers) or `groups` (file-group reviewers). Findings are not filtered by a verification pass; the user or an agent working for the user judges whether each one is a false positive. With no command, `margo` behaves like `margo review`.

List tool-capable models visible through the local model provider, or save a selection without prompting:

```sh
margo models
margo models --set klarkxy/deepseek-v4.1-flash
margo models --set klarkxy/swe-2.1 --repo owner/repo
margo models --repo .
```

`--set` accepts only an ID present in the tool-capable model list. `--repo` targets a repository entry instead of the global default. An `owner/repo` value is matched by entry name case-insensitively and created if needed; `.` or another existing path is resolved to the git top-level, matched by path, and created with the first GitHub remote as its name when possible. Interactive selection saves the same target.

Check which streaming protocol works for a model:

```sh
margo doctor [model]
```

## Review configuration

`--timeout` is a wall-clock limit for the whole review. `idle_timeout` is the model-stream inactivity limit; SSE comment keepalives reset that idle timer. Model, effort, and timeout settings live in `os.UserConfigDir()/margo/config.json`:

```json
{
  "model": "klarkxy/deepseek-v4.1-flash",
  "effort": "high",
  "idle_timeout": "2m",
  "timeout": "45m",
  "models": {
    "klarkxy/grok-4.6": { "effort": "high", "idle_timeout": "5m" }
  },
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone", "model": "klarkxy/swe-2.1", "effort": "low" }
  ]
}
```

Selection precedence:

- model: `--model` > the matched repo entry's `model` > top-level `model`
- effort: `--effort` > the matched repo entry's `effort` > `models[model].effort` > top-level `effort`
- idle timeout: `models[model].idle_timeout` > top-level `idle_timeout` > 2 minutes
- timeout: `--timeout` > top-level `timeout` > no limit

Keys in `models` use the final selected model spelling, whether the model came from a flag, a repo entry, or the top-level config. Before running, Margo prints `model: <id> (<source>)` to stderr, where source is `flag`, `repo <name-or-path>`, or `config`.

For `margo pr`, the matched repo entry is the one whose `name` equals the pull request's `owner/repo` case-insensitively. For `margo review`, Margo first matches the git top-level path against repo entry paths, then falls back to matching entry names against the repository's git remotes. No model, effort, or timeout setting is read from the reviewed repository; its path and remotes are used only to find the entry in `config.json`.

## GitHub pull request reviews

Create a local draft for an open pull request:

```sh
margo pr owner/repo#123 --model klarkxy/deepseek-v4.1-flash
margo pr owner/repo#123 --full
```

The argument can also be a pull request URL. Margo finds the local clone by first looking for a `repos` entry in `os.UserConfigDir()/margo/config.json` whose `name` is `owner/repo` (case-insensitive):

```json
{
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone" }
  ]
}
```

If there is no matching entry, Margo uses the current directory when one of its git remotes points at that GitHub repository. The command fetches `refs/pull/<number>/head` into `refs/margo/pull/<number>/head`, reviews the merge-base range in a temporary worktree, and saves a draft in the SQLite database `os.UserCacheDir()/margo/state/margo.db`. It never posts the review directly. Drafts from older versions in `drafts/*.json` are imported on first use and moved to `drafts.migrated/`. Saving a new draft marks older unposted drafts of the same pull request `stale`.

After a review is posted, later `margo pr` runs for the same pull request are incremental when the new head is a linear descendant of the previously reviewed head: reviewers see only the new commits, while the file list and line anchoring still cover the whole pull request. Previously published findings are not reported again; Margo rechecks the open ones and replies in the original thread when they are fixed. Force pushes, merge commits, a changed merge base, or `--full` force a complete review. Draft JSON output includes `since` and `rechecks` when incremental information is present.

Each `margo pr` run is recorded as a job; `Job: <id>` is printed to stderr. With `--json`, stdout carries `draft_id`, `job_id`, `findings`, and the same `metadata` as `margo review --json`.

List drafts or show one draft's exact posting preview, and list recorded jobs:

```sh
margo drafts [--json]
margo drafts <draft-id> [--json]
margo jobs [job-id] [--json]
margo jobs wait <job-id> [--json]
margo jobs retry <job-id>
margo jobs discard <job-id>
```

Run the local service to poll watched repositories and execute queued reviews. Queue a pull request instead of reviewing it in the foreground with `--queue`:

```sh
margo serve
margo pr owner/repo#123 --queue [--json]
```

Post a draft after checking the preview:

```sh
margo post <draft-id>
margo post <draft-id> --drop <finding-id>[,<finding-id>...]
margo post <draft-id> --yes
margo post <draft-id> --yes --json
```

When standard input is a terminal, `margo post` asks for confirmation. When it is not a terminal, `--yes` is required; `--json` also requires `--yes` and prints `review_id` and `html_url`. A draft can be posted by only one process at a time. Posting refuses drafts that were already posted, drafts that are not open, drafts with no postable findings after drops, closed pull requests, and drafts whose pull request head SHA has changed; the last two mark the draft `stale`. A successful post creates one GitHub review with `event` fixed to `COMMENT`: inline findings become line comments and other posted findings go into the review body.

Only `bug` and `security` findings are posted. `investigate` findings are never posted; they remain visible in the local preview as not posted.

Discard a draft (it is kept with status `discarded`):

```sh
margo discard <draft-id>
```

Exit codes: `0` success, with or without findings; `1` runtime failure; `2` invalid arguments or configuration; `3` refused or canceled (for example a stale or already posted draft, an aborted confirmation, or Ctrl-C).

## Tray application

`margo-tray` is the optional native desktop tray UI. It talks to the local `margo serve` API, starts the service automatically when it is not running, shows review-ready drafts and job failures as notifications, and lets you inspect, drop, publish, retry, or trigger reviews. Closing the window only hides it; use the tray menu's quit item to exit the tray. The service keeps running when the tray exits.

Build it on Windows as a GUI executable:

```sh
go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray
```

On other desktops, build it without the Windows-specific flag:

```sh
go build ./cmd/margo-tray
```

## GitHub authentication

GitHub tokens are resolved in this order: `GH_TOKEN`, `GITHUB_TOKEN`, then `gh auth token`. `margo pr` uses the token to read pull request metadata, and `margo post` uses it to create the review. The token is used only inside the GitHub client and is not written to prompts, drafts, logs, or error messages.

## Model setup

Margo first looks for a local magpie gateway on `127.0.0.1` (default port `3425`, or the read-only `port` value in magpie's settings). When detected, it uses the gateway key `magpie-margo` and can list gateway models with `margo models`.

You can instead configure providers in `os.UserConfigDir()/margo/config.json`; API keys are read only from the environment variables named by `api_key_env`. The binary itself never stores plaintext keys.

If no doctor result exists for a model, Margo runs the protocol checks automatically before starting a review.

## License

Copyright 2026 klarkxy. Margo is licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
