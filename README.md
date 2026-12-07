# Margo

<p align="center">
  <img src="docs/assets/margo.png" alt="Margo, drawn in crayon: a girl with purple eyes in a checkered top hat with flowers, smiling with her chin on her gloved hands" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[简体中文](docs/README.zh-CN.md)

Margo is a local-first code review agent for git diffs and GitHub pull requests. It inspects changes using read-only repository tools and outputs terminal text, JSON, Markdown, or local GitHub review drafts. Unverified hypotheses are marked `investigate` and kept in local results (including `margo drafts <draft-id> --json`), not posted to GitHub.

## Features

- **Local diff review**: Inspect uncommitted changes or committed revision ranges (`--base` / `--head`).
- **GitHub PR drafts & incremental re-review**: Fetch PRs into a temporary worktree, save drafts in SQLite, preview before posting, and run incremental re-reviews on new commits.
- **Background service & desktop tray**: Queue and poll watched repositories with `margo serve`, or manage drafts and jobs from the optional `margo-tray` desktop app.
- **Multi-provider streaming**: Supports `openai-chat`, `openai-responses`, and `anthropic` protocols over HTTPS (loopback HTTP allowed for explicitly configured or opt-in local `magpie` gateways).

## Install

Requires `git` on `PATH` and Go (toolchain `go1.27.4` pinned in `go.mod`):

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

Optional native desktop tray:

```sh
# Windows GUI executable
go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray

# Other desktop platforms
go build ./cmd/margo-tray
```

### Upgrade and roll back

1. Quit the tray and stop the background service (press Ctrl+C for a foreground `margo serve`, or stop the background `margo serve` / `margo-tray serve` process). Quitting the tray alone does not stop a detached service. Close any other Margo commands before taking the backup.
2. Back up the Margo cache's `state` directory, including `margo.db` and any `margo.db-wal` / `margo.db-shm` files, together while stopped. The cache is under `os.UserCacheDir()/margo` (typically `~/.cache/margo` on Linux).
3. Replace the CLI and, if installed, the tray with builds from the same release or commit. Restart the service with the updated `margo serve` or by launching the updated tray. Run `margo serve status` or open the tray window to check the **running service** build and schema. A reachable service may still be the old process.

The first database open by the new version, including by commands such as `margo drafts` or `margo jobs`, can migrate the schema. `margo serve status` queries the running service without opening the database. If the schema has advanced beyond what the old binary supports, stop Margo again and restore the pre-upgrade database and its sidecars as a set before running the old binaries. Do not leave newer WAL or SHM files next to the restored database. Restoring discards database changes made since that backup.

## Quick Start

```sh
# Review uncommitted changes (same as `margo review`)
margo

# Review a committed range against its merge base
margo review --base main

# Output JSON or Markdown, or choose model / effort / plan
margo review --json
margo review --md
margo review -v --model deepseek/deepseek-flash --effort low --plan survey

# List and select tool-capable models, or check streaming protocol
margo models
margo models --set deepseek/deepseek-flash
margo doctor [model]
```

### GitHub Pull Requests

```sh
# Create a local review draft (never posts automatically)
margo pr owner/repo#123
margo pr owner/repo#123 --full

# Inspect drafts and jobs
margo drafts
margo drafts <draft-id>
margo jobs

# Preview locally without contacting GitHub or changing the draft
margo drafts preview <draft-id> [--drop finding-id[,finding-id...]] [--json]

# Post a draft after previewing (optional --drop <finding-id>)
margo post <draft-id>
margo post <draft-id> --yes --json

# Run background polling/queue service, or enqueue a PR
margo serve
margo pr owner/repo#123 --queue
margo jobs wait <job-id> --timeout 10m
```

Preview JSON includes `owner`, `repo`, `number`, `head_sha`, `body`, and `comments`. Previewing an already published draft uses its recorded drops. The preview does not check the current PR head; posting still checks it and requires confirmation or `--yes`.

`jobs wait` prints the draft ID and a command to view it when a completed job has a draft. Its polling timeout defaults to 45 minutes; a timeout (exit `4`) or Ctrl-C (exit `3`) stops waiting without canceling the job. Use `--json` to get the job with `draft_id` and `next_step` when available. `jobs retry` and `jobs discard` also accept `--json` and return `id` and `status` on success. Jobs commands with a parsed `--json` flag report errors as JSON on stdout; flag syntax diagnostics and help go to stderr.

The tray's **Pause polling** control stops automatic discovery of new PR work. The service stays running and continues processing queued jobs, including already-queued discoveries, as well as accepting manual jobs.

Any previously published `critical`/`high` finding still `open` (or `unclear`) blocks approval, even when the PR head is unchanged: `open` yields `changes-requested`, while `unclear` yields `needs-decision` unless another finding already requires changes.

Exit codes: `0` success, `1` runtime failure (including unreadable, unparseable, or invalid `config.json` at startup), `2` invalid arguments or config validation errors (e.g. missing model or invalid duration), `3` refused or canceled, `4` job wait timed out.

## Configuration

Store settings in `os.UserConfigDir()/margo/config.json`. Non-loopback `providers` must use `https://`, cross-origin redirects and protocol downgrades are blocked, and API keys are read only from the environment variable named by `api_key_env`. When `providers` is empty, local `magpie` detection requires explicit opt-in (`"allow_local_magpie": true` or `MARGO_ALLOW_LOCAL_MAGPIE=1`) plus a local `magpie/settings.json` with a matching `instance_id`:

```json
{
  "model": "deepseek/deepseek-flash",
  "effort": "high",
  "idle_timeout": "2m",
  "timeout": "45m",
  "providers": [
    {
      "name": "deepseek",
      "protocol": "openai-chat",
      "base_url": "https://api.deepseek.com/v1",
      "api_key_env": "DEEPSEEK_API_KEY"
    }
  ],
  "repos": [
    {
      "name": "owner/repo",
      "path": "/path/to/local/clone"
    }
  ]
}
```

- **Precedence**: `model` uses `--model` > `repos[]` > `people[]` (`margo pr` only) > top-level; `effort` uses `--effort` > `repos[]` > `people[]` (`margo pr` only) > `models[<id>]` > top-level; `idle_timeout` uses `models[<id>]` > top-level > default `2m`; `timeout` uses `--timeout` > top-level (empty means no limit).
- **GitHub auth**: When `github.user` is unset, checks `GH_TOKEN`, `GITHUB_TOKEN`, then `gh auth token`; when `github.user` is set, uses only `gh auth token --hostname github.com --user <user>` (ignoring environment tokens). Tokens are never written to prompts, drafts, logs, or `.git/config`.

`margo serve` keeps its last valid runtime configuration if a reload fails. Changes to `github.user` take effect only after restarting the daemon. If a tray save reports that the configuration changed, reload it before saving again.
- **Optional automation**: Configure `watch.owners`, `watch.auto_post`, and `labels` for background service polling and PR labeling. Auto-post follows polling's watch rules: `repos[].watch: true` opts a repository in, and a repository settings entry with `watch: false` does not opt it out of owner discovery. Only watch jobs can auto-post; manual reviews, including `--queue`, only create drafts.

## Development & Testing

```sh
gofmt -l cmd internal prompts
go vet ./...
go test ./...
```

Run an evaluation case locally:

```sh
go run ./cmd/margo-eval run eval/cases/<case>.json --model <id>
```

## License

Copyright 2026 klarkxy. Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
