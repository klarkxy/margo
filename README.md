# Margo

<p align="center">
  <img src="docs/assets/margo.png" alt="Margo, drawn in crayon: a girl with purple eyes in a checkered top hat with flowers, smiling with her chin on her gloved hands" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[简体中文](docs/README.zh-CN.md)

Margo is a local-first code review agent for git diffs and GitHub pull requests. It inspects changes using read-only repository tools and outputs terminal text, JSON, Markdown, or local GitHub review drafts. Unverified hypotheses are marked `investigate` and kept in local results (including `margo drafts <draft-id> --json`), not posted to GitHub.

## Features

- **Local diff review**: Inspect uncommitted changes or committed revision ranges (`--base` / `--head`).
- **GitHub PR drafts & incremental re-review**: Fetch PRs into a temporary worktree, save drafts in the local file-based state store, preview before posting, and run incremental re-reviews on new commits.
- **Background service & desktop tray**: Poll watched repositories and run review attempts with `margo serve`, or manage drafts and attempts from the optional `margo-tray` desktop app.
- **Multi-provider streaming**: Supports `openai-chat`, `openai-responses`, and `anthropic` protocols over HTTPS (loopback HTTP allowed for explicitly configured or opt-in local `magpie` gateways).

## Install

There are no prebuilt binaries yet; Margo is installed from source with Go. You need:

- `git` on `PATH`.
- Go 1.27.3 or newer. Go 1.21 or newer downloads a matching toolchain itself unless `GOTOOLCHAIN=local` is set.
- An API key for a provider that speaks `openai-chat`, `openai-responses`, or `anthropic`.

No C compiler is needed.

### 1. Install the CLI

Pin a known revision so every machine builds the same code. The commit below is a tested `master` revision; to upgrade, replace it with a newer commit from `master` (`@latest` installs the current `master` tip):

```sh
go install github.com/klarkxy/margo/cmd/margo@e08ea908680dafe6fe9f9d5d22366780e2d8e2c0
```

### 2. Put the Go bin directory on `PATH`

`go install` writes to `$(go env GOBIN)` when it is set, otherwise to the `bin` directory of the first `GOPATH` entry (`~/go/bin` by default, `%USERPROFILE%\go\bin` on Windows).

On Linux and macOS (bash or zsh; use `~/.zshrc` for zsh):

```sh
gobin="$(go env GOBIN)"; [ -n "$gobin" ] || gobin="$(go env GOPATH | cut -d: -f1)/bin"
echo "export PATH=\"$gobin:\$PATH\"" >> ~/.bashrc
export PATH="$gobin:$PATH"
margo --help
```

On Windows, the Go installer already adds `%USERPROFILE%\go\bin` to the user `Path`. If you changed `GOBIN` or `GOPATH`, add the directory to the user `Path` and the current session in PowerShell:

```powershell
$gobin = go env GOBIN; if (-not $gobin) { $gobin = (go env GOPATH).Split(';')[0] + '\bin' }
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
[Environment]::SetEnvironmentVariable('Path', ((@($userPath, $gobin) | Where-Object { $_ }) -join ';'), 'User')
$env:Path += ";$gobin"
margo --help
```

Programs that are already running, such as Windows Terminal or Explorer, may keep the old `Path` for terminals they open; if a new terminal still cannot find `margo`, sign out and back in.

### 3. Configure a provider and model

Create `config.json` in Margo's config directory (`os.UserConfigDir()/margo`):

| OS | Config file |
| --- | --- |
| Linux | `~/.config/margo/config.json` (or `$XDG_CONFIG_HOME/margo/config.json`) |
| macOS | `~/Library/Application Support/margo/config.json` |
| Windows | `%AppData%\margo\config.json` (PowerShell: `$env:APPDATA\margo\config.json`) |

Name the provider, its protocol, its HTTPS base URL, and the environment variable that holds its key. Set `model` to `<provider name>/<model id>`:

```json
{
  "model": "deepseek/deepseek-flash",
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

Margo never stores the key; set it in the shell that runs Margo, then probe the model:

```sh
export DEEPSEEK_API_KEY=...
margo doctor
```

On Windows PowerShell:

```powershell
$env:DEEPSEEK_API_KEY = "..."
margo doctor
```

`margo doctor` tries all three protocols and prints one line per protocol, such as `openai-chat: system=true tools=true cache=false`. It exits 0 even when checks fail, so read the line for your configured `protocol`: `system=true tools=true` means streaming and tool calls work; errors such as a wrong key or model id appear in parentheses on that line.

`margo models` queries only the first provider's `/v1/models` and lists models marked `tool_call: true`, which a local `magpie` gateway reports. Most other providers return no such field, so it prints `no tool-capable models found` (or the listing error); write `model` in `config.json` or pass `--model` instead. See [Configuration](#configuration) for all settings.

### 4. Run a first local review

Run `margo` inside a git repository that has uncommitted changes:

```sh
cd /path/to/your/repo
margo
```

It prints `model: <id> (config)` to stderr, a note that the live working tree is being reviewed, and then the findings or `No findings.`. A clean working tree also prints `No findings.` without reviewing anything, and so does a change made only of lockfiles, binaries, generated, sensitive, or oversized files, which are listed under `Not reviewed:` instead. Make sure `git status` shows changes to source files. Local reviews do not need GitHub credentials; `margo pr`, `margo post`, and `margo serve` do (see **GitHub auth** under [Configuration](#configuration)).

### Optional: desktop tray

`margo-tray` is a separate program that starts and talks to its own background service. Install it from the same revision as the CLI. Run only the command for your platform; on Windows `-H=windowsgui` builds a GUI executable without a console window.

Windows:

```sh
go install -ldflags=-H=windowsgui github.com/klarkxy/margo/cmd/margo-tray@e08ea908680dafe6fe9f9d5d22366780e2d8e2c0
```

macOS and Linux:

```sh
go install github.com/klarkxy/margo/cmd/margo-tray@e08ea908680dafe6fe9f9d5d22366780e2d8e2c0
```

From a source checkout, `go build ./cmd/margo-tray` (Windows: `go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray`) builds the same program. Launch it with `margo-tray`. On Linux it needs GTK 3 (`libgtk-3-0` on Debian/Ubuntu) and a graphical session; the tray icon also needs `libayatana-appindicator3-1`, without which only the window is shown.

The tray's service watches GitHub like `margo serve`, so it needs **GitHub auth** (see [Configuration](#configuration)); without it the tray shows `Service failed to start`. The model key is read only when a review calls the model, so a missing key does not stop the service, but the reviews it runs fail. A launcher, desktop shortcut, or double-click does not see variables exported in a terminal: start `margo-tray` from that terminal, or set `DEEPSEEK_API_KEY` as a user environment variable. `gh auth login` covers GitHub auth without `GH_TOKEN`, but not the model key.

### Upgrade and roll back

1. Quit the tray and stop the background service (press Ctrl+C for a foreground `margo serve`, or stop the background `margo serve` / `margo-tray serve` process). Quitting the tray alone does not stop a detached service. Close any other Margo commands before taking the backup.
2. Back up the whole Margo state directory while stopped. The state directory is `%LOCALAPPDATA%\margo\state` on Windows, `~/Library/Application Support/margo/state` on macOS, and `$XDG_DATA_HOME/margo/state` (or `~/.local/share/margo/state`) on other platforms. On older macOS or Linux installs upgrading for the first time, back up the legacy cache-side state directory (`~/Library/Caches/margo/state` or `~/.cache/margo/state`) as well if `margo.db` still lives there.
3. Replace the CLI and, if installed, the tray with builds from the same release or commit. Restart the service with the updated `margo serve` or by launching the updated tray. Run `margo serve status` or open the tray's settings page (**Appearance & Storage**) to check the **running service** build. A reachable service may still be the old process.

Persistent state lives in that durable state directory, separate from the cache. It is file-based: `format.json` records the format version, `prs/` stores per-PR draft and finding documents, `attempts/` stores monthly attempt event logs, `settings.json` stores service settings, and `watch-cache.json` stores watch discovery state. Per-review run logs, worktrees, and cloned repos stay in the cache, while `serve.log` is written in the state directory. `margo serve status` queries the running service without opening the state store.

On the first start with a legacy `margo.db`, Margo automatically imports it once into the file-based store and renames the database set to `margo.db.migrated*` (including any WAL/SHM sidecars). To roll back, stop Margo and restore the complete pre-upgrade state-directory backup before running the old binaries; the renamed legacy database alone does not contain changes made after the import.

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

A bare model ID uses the first provider. Use `provider/model-id` to select a provider explicitly (for example, `magpie/auto/grok-4.7`). If the ID itself contains a slash, use `//model-id` to select it on the first provider (for example, `//auto/grok-4.7`). `margo models --set` saves the selection without querying the model directory; use `margo doctor [model]` to check connectivity and capabilities.

### GitHub Pull Requests

```sh
# Create a local review draft (never posts automatically)
margo pr owner/repo#123
margo pr owner/repo#123 --full

# Inspect drafts and review attempts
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
margo jobs wait <attempt-id> --timeout 10m
```

Preview JSON includes `owner`, `repo`, `number`, `head_sha`, `body`, and `comments`. Previewing an already published draft uses its recorded drops. The preview does not check the current PR head; posting still checks it and requires confirmation or `--yes`.

`margo jobs` lists review attempts rather than a mutable job queue. `jobs wait` prints the draft ID and a command to view it when a completed attempt has a draft. Its polling timeout defaults to 45 minutes; a timeout (exit `4`) or Ctrl-C (exit `3`) stops waiting without canceling the attempt. Use `--json` to get the attempt with `draft_id` and `next_step` when available. `jobs retry` accepts `--json`; `jobs discard` has been removed because attempts are immutable history — discard unwanted review drafts with `margo discard <draft-id>` instead. Jobs commands with a parsed `--json` flag report errors as JSON on stdout; flag syntax diagnostics and help go to stderr.

The tray's **Pause polling** control stops automatic discovery of new PR work. The service stays running, continues requested or running review attempts, and accepts manual review requests. Commands that need the service (such as `margo pr`, `margo jobs`, `margo drafts`, and `margo post`) start it automatically when it is not running; `margo review` remains a local one-shot command.

Any previously published `critical`/`high` finding still `open` (or `unclear`) blocks approval, even when the PR head is unchanged: `open` yields `changes-requested`, while `unclear` yields `needs-decision` unless another finding already requires changes.

Exit codes: `0` success, `1` runtime failure (including unreadable, unparseable, or invalid `config.json` at startup), `2` invalid arguments or config validation errors (e.g. missing model or invalid duration), `3` refused or canceled, `4` attempt wait timed out.

If `margo drafts` shows **reconciliation pending**, run `margo post <draft-id> --reconcile` to look up the original GitHub review and repair its local receipt and finding records. This command never sends a new review. After a GitHub 422 rejection, it can remove a matching pending review and clear the rejected intent without posting. Only if reconciliation succeeds and reports that the intent was cleared without sending a review, run `margo post <draft-id>` to preview and confirm a fresh publish with the saved exclusions. To publish non-interactively after cleanup, specify both `--yes` and an explicit `--drop` list (use `--drop=` to keep all findings). After an interrupted process, you may need to wait for its five-minute posting lease to expire before reconciling. If reconciliation cannot find a matching submitted review and still reports **reconciliation pending**, the intent remains and running `margo post` again will not send a new review.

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

- **Precedence**: `model` uses `--model` > `repos[]` > `people[]` (`margo pr` only) > top-level; `effort` uses `--effort` > `repos[]` > `people[]` (`margo pr` only) > `models[<id>]` > top-level; `idle_timeout` uses `models[<id>]` > top-level > default `2m`; `timeout` uses `--timeout` > top-level (empty means no limit). `timeout` limits active review time: time spent waiting for a worker slot does not count, while `watch.job_timeout` bounds total wall-clock time per service-run attempt.
- **Review intensity**: `intensity` is `light` (default), `medium`, or `heavy`. When a diff is too large for a single survey and Margo falls back to file groups, light caps a review at 6 reviewer groups, medium at 12, and heavy is uncapped. Over the cap, groups are merged; anything that still does not fit is reported as not reviewed and blocks approval. Override it per PR with `--intensity` on `margo review` / `margo pr`, `"intensity"` on `POST /api/reviews`, or the tray's enqueue and rerun controls.
- **Resource footprint**: `concurrency` (concurrent agent workers across all review attempts) defaults to 2, the older `watch.max_jobs` setting is deprecated in favor of it, and `watch.debounce` defaults to `5m`; `process_priority` is `low` (the default, Windows: `BELOW_NORMAL_PRIORITY_CLASS`; other platforms: best-effort nice 10) or `normal`, and git subprocesses are capped with `-c grep.threads=4 -c pack.threads=2`. Child processes inherit the lowered priority class.
- **Observing local resource use**: the tray telemetry page shows a local-resources panel (system and margo CPU over the last hour, memory, subprocesses, worker slots, process priority); `margo jobs <attempt-id>` prints per-attempt subprocess and tool CPU time, `margo serve status` prints a load line, and `GET /api/perf` returns the raw snapshot.
- **GitHub auth**: When `github.user` is unset, checks `GH_TOKEN`, `GITHUB_TOKEN`, then `gh auth token`; when `github.user` is set, uses only `gh auth token --hostname github.com --user <user>` (ignoring environment tokens). Tokens are never written to prompts, drafts, logs, or `.git/config`.

`margo serve` keeps its last valid runtime configuration if a reload fails. Changes to `github.user` take effect only after restarting the daemon. If a tray save reports that the configuration changed, reload it before saving again.
- **Inspecting the effective configuration**: `margo config path` prints the config file location, `margo config validate [--json]` checks syntax, validation and unknown keys (with typo suggestions), and `margo config explain [--repo owner/repo | --path DIR] [--author LOGIN] [--model ID] [--effort LEVEL] [--timeout DURATION] [--intensity LEVEL] [--json]` prints the effective value of every setting with its source (flag, repo/person rule, models[] entry, config, default, or `deprecated` for `watch.max_jobs`). Three distinct time limits apply: `timeout` bounds active review time only (waiting for a worker slot does not count), `watch.job_timeout` bounds the total wall-clock time of one service-run attempt, and `idle_timeout` bounds the maximum silence tolerated on one model stream.
- **Optional automation**: Configure `watch.owners`, `watch.auto_post`, and `labels` for background service polling and PR labeling. Auto-post follows polling's watch rules: `repos[].watch: true` (or `watch_mode: "include"`) opts a repository in, omitting `watch_mode` (or `watch: false`) inherits `watch.owners` discovery, and `watch_mode: "exclude"` explicitly opts a repository out of owner discovery. Only watch attempts can auto-post; manual reviews, including `--queue`, only create drafts. When `watch.wait_for_checks` is enabled (the default), watch reviews start only after the head commit checks finish without failure; a head whose checks fail is skipped, and one still pending after 30 minutes is reviewed anyway. Manual, API-queued and rerun attempts never wait.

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
