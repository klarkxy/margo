# Margo

<p align="center">
  <img src="docs/assets/margo.png" alt="Margo, drawn in crayon: a girl with purple eyes in a checkered top hat with flowers, smiling with her chin on her gloved hands" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[简体中文](docs/README.zh-CN.md)

Margo is a local-first code review agent for git diffs and GitHub pull requests. It inspects changes through read-only repository tools and writes terminal text, JSON, Markdown, or local GitHub review drafts. Unverified hypotheses stay local as `investigate` entries (visible in `margo drafts <draft-id> --json`) and are never posted to GitHub.

## Features

- **Local diff review**: Inspect uncommitted changes or any committed range (`--base` / `--head`).
- **Draft-first GitHub PR reviews**: Check out PRs in temporary worktrees, save drafts in the local file-based state store, preview before posting, and run incremental re-reviews on new commits.
- **Background service and desktop tray**: Poll watched repositories and schedule reviews with `margo serve`, or inspect drafts, attempts, and telemetry from the optional native `margo-tray` app.
- **Multi-provider streaming**: Speak `openai-chat`, `openai-responses`, and `anthropic` over HTTPS, with opt-in loopback HTTP support for local `magpie` gateways.

## Install

Prebuilt binaries are not published yet. Build Margo from source with Go. You need:

- `git` on `PATH`
- Go 1.27.3 or newer (Go 1.21+ downloads a matching toolchain automatically unless `GOTOOLCHAIN=local` is set)
- An API key for a provider supporting `openai-chat`, `openai-responses`, or `anthropic`

No C compiler is required.

### 1. Install the CLI

Pin a tested `master` revision so every machine builds the same code. Replace the commit hash to upgrade, or use `@latest` to install the current `master` tip:

```sh
go install github.com/klarkxy/margo/cmd/margo@76dace79c635430cfac3bd062f5da263d8d05bc3
```

### 2. Add the Go bin directory to `PATH`

`go install` writes to `$(go env GOBIN)` when set, or to the `bin` directory of the first `GOPATH` entry (`~/go/bin` by default, `%USERPROFILE%\go\bin` on Windows).

On Linux and macOS (bash or zsh; replace `~/.bashrc` with `~/.zshrc` for zsh):

```sh
gobin="$(go env GOBIN)"; [ -n "$gobin" ] || gobin="$(go env GOPATH | cut -d: -f1)/bin"
echo "export PATH=\"$gobin:\$PATH\"" >> ~/.bashrc
export PATH="$gobin:$PATH"
margo --help
```

On Windows, the Go installer adds `%USERPROFILE%\go\bin` to your user `Path`. If you customized `GOBIN` or `GOPATH`, add it to the user `Path` and the current PowerShell session:

```powershell
$gobin = go env GOBIN; if (-not $gobin) { $gobin = (go env GOPATH).Split(';')[0] + '\bin' }
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
[Environment]::SetEnvironmentVariable('Path', ((@($userPath, $gobin) | Where-Object { $_ }) -join ';'), 'User')
$env:Path += ";$gobin"
margo --help
```

Already running apps such as Windows Terminal or Explorer may keep the previous `Path`. If a new terminal still cannot find `margo`, sign out and sign back in.

### 3. Configure a provider and model

Create `config.json` in Margo's config directory (`os.UserConfigDir()/margo`):

| OS | Config file |
| --- | --- |
| Linux | `~/.config/margo/config.json` (or `$XDG_CONFIG_HOME/margo/config.json`) |
| macOS | `~/Library/Application Support/margo/config.json` |
| Windows | `%AppData%\margo\config.json` (PowerShell: `$env:APPDATA\margo\config.json`) |

Define the provider name, protocol, HTTPS base URL, and the environment variable holding its API key. Set `model` to `<provider name>/<model id>`:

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

Margo never stores API keys. Export the key in your shell, then probe the model:

```sh
export DEEPSEEK_API_KEY=...
margo doctor
```

On Windows PowerShell:

```powershell
$env:DEEPSEEK_API_KEY = "..."
margo doctor
```

`margo doctor` probes all three protocols and prints one line per protocol, such as `openai-chat: system=true tools=true cache=false`. It exits `0` even when a check fails. Check the line matching your configured `protocol`: `system=true tools=true` confirms streaming and tool calls work, and errors such as an invalid key or model ID appear in parentheses on that line.

`margo models` queries only the first provider's `/v1/models` endpoint and lists entries marked `tool_call: true`, which a local `magpie` gateway supplies. Most hosted providers omit that field and print `no tool-capable models found` (or the endpoint error); write `model` directly in `config.json` or pass `--model` instead. See [Configuration](#configuration) for all options.

### 4. Run your first local review

Run `margo` inside a git repository with uncommitted changes:

```sh
cd /path/to/your/repo
margo
```

Margo prints `model: <id> (config)` to stderr, notes that it is reviewing the live working tree, and prints the findings or `No findings.`.

A clean working tree prints `No findings.` immediately. Changes consisting solely of lockfiles, binaries, generated files, sensitive paths, or oversized files do the same and list those paths under `Not reviewed:`. Confirm `git status` shows modified source files first. Local reviews need no GitHub credentials; `margo pr`, `margo post`, and `margo serve` do (see **GitHub auth** under [Configuration](#configuration)).

### Optional: desktop tray

`margo-tray` is a companion desktop app that launches and talks to its own background service. Install it from the same revision as the CLI. Run only the command for your platform; on Windows, `-H=windowsgui` hides the console window.

Windows:

```sh
go install -ldflags=-H=windowsgui github.com/klarkxy/margo/cmd/margo-tray@76dace79c635430cfac3bd062f5da263d8d05bc3
```

macOS and Linux:

```sh
go install github.com/klarkxy/margo/cmd/margo-tray@76dace79c635430cfac3bd062f5da263d8d05bc3
```

From a local source checkout, `go build ./cmd/margo-tray` (Windows: `go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray`) produces the same binary. Launch it with `margo-tray`. On Linux, it requires GTK 3 (`libgtk-3-0` on Debian/Ubuntu) and a graphical session; the system tray icon also needs `libayatana-appindicator3-1`, without which only the main window opens.

Because the tray's background service polls GitHub like `margo serve`, it requires **GitHub auth** (see [Configuration](#configuration)); without it, the tray reports `Service failed to start`. Model API keys are read only when a review runs, so a missing key lets the service start while individual reviews fail.

App launchers, desktop shortcuts, and double-clicks do not inherit variables exported in a terminal. Either start `margo-tray` from that terminal or set your API key as a user environment variable. `gh auth login` satisfies GitHub auth without `GH_TOKEN`, but not model API keys.

### Upgrade and roll back

1. Quit the tray and stop the background service (press Ctrl+C for a foreground `margo serve`, or stop any background `margo serve` / `margo-tray serve` process). Quitting the tray alone leaves a detached service running. Wait for any other Margo commands to finish before backing up.
2. Back up the entire Margo state directory while stopped: `%LOCALAPPDATA%\margo\state` on Windows, `~/Library/Application Support/margo/state` on macOS, or `$XDG_DATA_HOME/margo/state` (`~/.local/share/margo/state`) on other platforms. If you are upgrading an older macOS or Linux install for the first time and `margo.db` still sits in the legacy cache path (`~/Library/Caches/margo/state` or `~/.cache/margo/state`), back up that directory as well.
3. Replace the CLI and, if installed, the tray with builds from the same commit or release. Restart the service with the updated `margo serve` or tray app. Run `margo serve status` or open **Config > Appearance & Storage** in the tray to verify the running service build; a reachable service may still be the old process.

Persistent state lives in that durable state directory, separate from the cache:

- `format.json`: state format version
- `prs/`: per-PR drafts, publish intents, and finding ledgers
- `attempts/`: monthly append-only attempt event logs
- `settings.json`: service runtime settings
- `watch-cache.json`: discardable watch discovery cache
- `serve.log`: background service log

Per-review run logs, worktrees, and cloned repositories stay in the cache directory. `margo serve status` queries the running service over its local API without opening the state directory.

On the first start with a legacy `margo.db`, Margo imports it once into the file-based store and renames the database set (including any WAL/SHM sidecars) to `margo.db.migrated*`. To roll back, stop Margo and restore the full pre-upgrade state-directory backup before launching the older binaries. The renamed legacy database alone does not reflect changes made after the import.

## Quick Start

```sh
# Review uncommitted changes (same as `margo review`)
margo

# Review a committed range against its merge base
margo review --base main

# Output JSON or Markdown, or override model, effort, and planning mode
margo review --json
margo review --md
margo review -v --model deepseek/deepseek-flash --effort low --plan survey

# List or set a model, or probe streaming protocols
margo models
margo models --set deepseek/deepseek-flash
margo doctor [model]
```

A bare model ID uses the first configured provider. Use `provider/model-id` to pick a provider explicitly (for example, `magpie/auto/grok-4.7`). If the model ID itself contains a slash, prefix it with `//` to target the first provider (for example, `//auto/grok-4.7`). `margo models --set` writes the selection without querying `/v1/models`; run `margo doctor [model]` to verify connectivity and tool support.

### GitHub Pull Requests

```sh
# Create a local review draft (never posts automatically)
margo pr owner/repo#123
margo pr owner/repo#123 --full

# Inspect drafts and review attempts
margo drafts
margo drafts <draft-id>
margo jobs

# Preview locally without contacting GitHub or modifying the draft
margo drafts preview <draft-id> [--drop finding-id[,finding-id...]] [--json]

# Post or discard a draft
margo post <draft-id>
margo post <draft-id> --yes --json
margo discard <draft-id>

# Run the background service, queue a PR, and wait for completion
margo serve
margo pr owner/repo#123 --queue
margo jobs wait <attempt-id> --timeout 10m
```

Preview JSON contains `owner`, `repo`, `number`, `head_sha`, `body`, and `comments`. Previewing an already posted draft replays its recorded drops. Previews do not check the PR's current head commit; `margo post` checks it and requires confirmation or `--yes`.

`margo jobs` lists immutable review attempts rather than a mutable queue. `margo jobs wait` prints the draft ID and next command when a completed attempt produces a draft. Its polling timeout defaults to 45 minutes; timing out (exit `4`) or pressing Ctrl+C (exit `3`) stops waiting without canceling the running attempt. Pass `--json` to include `draft_id` and `next_step` when available.

`margo jobs retry` accepts `--json` and preserves the original attempt's review parameters. `margo jobs discard` was removed because attempt history is immutable; discard unwanted drafts with `margo discard <draft-id>`. Once `--json` is parsed, `margo jobs` commands write errors as JSON to stdout, while flag syntax errors and help go to stderr.

The tray's **Pause polling** control stops automatic discovery of new PR work. The service stays online, finishes requested or running attempts, and still accepts manual review requests. Service-backed commands (`margo pr`, `margo jobs`, `margo drafts`, `margo post`, `margo discard`) start the service automatically when it is not running. `margo review` remains a standalone local command.

Any previously posted `critical` or `high` finding still `open` or `unclear` blocks approval, even when the PR head has not changed: `open` yields `changes-requested`, and `unclear` yields `needs-decision` unless another finding already requires changes.

| Exit code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Runtime failure (including unreadable, unparseable, or invalid `config.json` at startup) |
| `2` | Invalid arguments or config validation error (such as a missing model or invalid duration) |
| `3` | Refused or canceled |
| `4` | `margo jobs wait` timed out |

#### Reconciling interrupted posts

If `margo drafts` marks a draft **reconciliation pending**, run:

```sh
margo post <draft-id> --reconcile
```

This looks up the original GitHub review and repairs the local receipt and finding ledger without ever submitting a new review. After a GitHub 422 rejection, it can also delete a matching pending review and clear the rejected intent without posting.

- If reconciliation succeeds and reports that the intent was cleared without sending a review, run `margo post <draft-id>` to preview and confirm a fresh publish with the saved exclusions. To publish non-interactively after cleanup, pass both `--yes` and an explicit `--drop` list (`--drop=` keeps all findings).
- After an interrupted process, you may need to wait up to five minutes for its posting lease to expire before reconciling.
- If reconciliation finds no matching submitted review and still reports **reconciliation pending**, the intent remains locked and running `margo post` again will not send a duplicate review.

## Configuration

Store settings in `os.UserConfigDir()/margo/config.json`. Non-loopback `providers` must use `https://`, cross-origin redirects and protocol downgrades are blocked, and API keys are read only from the environment variable named by `api_key_env`. When `providers` is empty, local `magpie` detection requires explicit opt-in (`"allow_local_magpie": true` or `MARGO_ALLOW_LOCAL_MAGPIE=1`) and a local `magpie/settings.json` with a matching `instance_id`:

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

- **Precedence**: `model` resolves as `--model` > `repos[]` > `people[]` (`margo pr` only) > top-level. `effort` resolves as `--effort` > `repos[]` > `people[]` (`margo pr` only) > `models[<id>]` > top-level. `idle_timeout` resolves as `models[<id>]` > top-level > default `2m`. `timeout` resolves as `--timeout` > top-level (empty means no limit).
- **Time limits**: Three separate budgets apply. `timeout` caps active review time only (time spent waiting for a worker slot does not count). `watch.job_timeout` caps total wall-clock time for a single service-run attempt. `idle_timeout` caps the maximum silence tolerated on a single model stream.
- **Review intensity**: `intensity` accepts `light` (default), `medium`, or `heavy`. When a diff is too large for a single survey and falls back to file groups, `light` caps the review at 6 groups, `medium` at 12, and `heavy` has no cap. Groups above the cap are merged; files that still do not fit are reported as not reviewed and block approval. Override per PR with `--intensity` on `margo review` or `margo pr`, `"intensity"` on `POST /api/reviews`, or the tray's manual review and rerun controls.
- **Resource footprint**: `concurrency` (concurrent agent workers shared across all review attempts) defaults to `2`, replacing the deprecated `watch.max_jobs` setting. `watch.debounce` defaults to `5m`. `process_priority` defaults to `low` (`BELOW_NORMAL_PRIORITY_CLASS` on Windows; best-effort nice 10 elsewhere) or can be set to `normal`, and git subprocesses run with `-c grep.threads=4 -c pack.threads=2`. Child processes inherit the lowered priority class.
- **Observing local resource use**: The tray telemetry page shows a local-resources panel (last-hour system and Margo CPU, memory, subprocesses, worker slots, and process priority). `margo jobs <attempt-id>` prints per-attempt subprocess and tool CPU time, `margo serve status` prints a load summary, and `GET /api/perf` returns the raw snapshot.
- **GitHub auth**: When `github.user` is unset, Margo checks `GH_TOKEN`, then `GITHUB_TOKEN`, then `gh auth token`. When `github.user` is set, Margo uses only `gh auth token --hostname github.com --user <user>` and ignores environment tokens. Tokens are never written to prompts, drafts, logs, or `.git/config`.
- **Live reload**: `margo serve` keeps its last valid runtime configuration if a reload fails. Changes to `github.user` take effect only after restarting the service. If a tray save reports a conflict, reload before saving again.
- **Inspecting effective config**: `margo config path` prints the config path. `margo config validate [--json]` checks syntax, constraints, and unknown keys (with typo suggestions). `margo config explain [--repo owner/repo | --path DIR] [--author LOGIN] [--model ID] [--effort LEVEL] [--timeout DURATION] [--intensity LEVEL] [--json]` prints the effective value and source of every setting (flag, repo/person rule, `models[]`, config, default, or `deprecated` for `watch.max_jobs`).
- **Optional automation**: Configure `watch.owners`, `watch.auto_post`, and `labels` for background polling and PR labeling. Auto-post follows polling scope: `repos[].watch: true` (or `watch_mode: "include"`) opts a repository in, omitting `watch_mode` (or `watch: false`) inherits `watch.owners` discovery, and `watch_mode: "exclude"` opts a repository out of owner discovery. Only watch attempts can auto-post; manual reviews (including `--queue`) only save drafts. When `watch.wait_for_checks` is enabled (the default), watch reviews wait until the head commit's checks pass; failed checks are skipped, and checks still pending after 30 minutes are reviewed anyway. Manual, API-queued, and rerun attempts never wait.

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
