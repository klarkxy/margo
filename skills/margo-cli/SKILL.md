---
name: margo-cli
description: Headless `margo` CLI installation, provider/model/pool configuration, local diff & PR review execution, draft publishing, and `margo serve` PR watch daemon setup without `margo-tray`.
---

# margo-cli (Headless Agent Runbook)

Target: install and operate `margo` without `margo-tray`. Final CLI authority is `margo --help` and `margo <cmd> --help` of the installed binary. Always prefer non-interactive flags (`--json`, `--yes`, `--set`, `--key-env`, `--queue`).

## Invariants & Hard Constraints

- **Secrets**: Never request raw API keys/tokens in chat, never place secrets in `config.json` or command literals, never run `env`/`printenv`/`gh auth token` to inspect secrets. Check env var presence only (without printing values); use `--key-env <ENV>` (headless) or pipe an existing env var into `--key-stdin`; if a new key must be entered, give the user the exact stdin command to run locally.
- **GitHub writes**: Never run `margo post` or enable `auto_post` (`watch.auto_post`, `repos[].auto_post`, `routes[].auto_post`) without explicit user approval. Confirm active identity via `margo github status --json` before writing.
- **No-keyring environments** (headless Linux, SSH, containers, systemd): OS keyring (`go-keyring`) fails without a Secret Service daemon. Use `--key-env <ENV>` for LLM providers and `GH_TOKEN`/`GITHUB_TOKEN` (or `gh auth login`) with `github.user` unset (`margo github use --default`).
- **Non-loopback provider URLs**: Must use `https://`.
- **Exit codes**: `0` ok; `1` runtime/provider/service error; `2` usage/invalid arg/config; `3` refused/canceled/superseded/already-posted/reconcile-pending; `4` `jobs wait` timeout (attempt remains running).

## 1. Install / Upgrade CLI

Requires `git` on `PATH` and Go matching `go.mod` (no C compiler; `GOTOOLCHAIN=auto` auto-fetches toolchain).

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
# Local checkout alternative: go install ./cmd/margo
```

Verify binary and config path (if `margo` is missing from `PATH`, locate via `$(go env GOBIN)` or `$(go env GOPATH)/bin`):

```sh
margo --help
margo config path
```

Upgrade when `margo serve` is active:
1. `margo serve status` -> note `Log file:` parent directory (state dir).
2. Stop `margo serve` cleanly (SIGTERM / OS service manager) and back up state dir.
3. Reinstall `margo`, restart `margo serve`, verify build via `margo serve status`.

## 2. Providers

Inspect existing state first: `margo providers list --json`.

Built-in `--preset` values (exhaustive in `cmd/margo/providers_command.go`):
- `deepseek` -> `openai-chat`, `https://api.deepseek.com/v1`, env `DEEPSEEK_API_KEY`
- `openai` -> `openai-responses`, `https://api.openai.com/v1`, env `OPENAI_API_KEY`
- `anthropic` -> `anthropic`, `https://api.anthropic.com`, env `ANTHROPIC_API_KEY`
- `gemini` -> `openai-chat`, `https://generativelanguage.googleapis.com/v1beta/openai`, env `GEMINI_API_KEY`
- `magpie` -> auto protocol, `http://127.0.0.1:3425/v1`

Any other provider (OpenRouter, xAI, custom OpenAI/Anthropic-compatible gateway) MUST pass `--url`:

```sh
# Built-in preset (headless env var)
margo providers add --preset deepseek --key-env DEEPSEEK_API_KEY

# Built-in preset (desktop OS keyring from already-exported env var)
printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin

# Custom gateway / OpenRouter (--protocol: auto | openai-chat | openai-responses | anthropic)
margo providers add openrouter --url https://openrouter.ai/api/v1 --key-env OPENROUTER_API_KEY
margo providers add upstream --url https://gateway.example.com/v1 --protocol auto --key-env GATEWAY_KEY
```

Flags: `--replace` updates existing provider; `--model <id>` also sets default model. Key management: `margo providers set-key <name> --key-stdin`, `margo providers clear-key <name>`, `margo providers remove <name> [--keep-key]`, `margo providers test [name] [--model ID]`. Keyring takes precedence over `api_key_env` if both exist.

## 3. Model Selection, Pools & Verification

Pipeline is `Survey -> Planner -> Parallel Directions -> Recheck` with shared L0-L2 prompt cache prefixes. Selection criteria:
1. Tool-calling required (`margo models --json` already excludes `tool_call: false`).
2. `context_window >= 128000` preferred; strong coding/reasoning tier.
3. Prompt caching (`CacheOK=true` in `margo doctor`) strongly preferred for cost/latency.

```sh
# Discover tool-capable models (non-interactive)
margo models --json
margo models --provider <name> --filter <substr> --json

# Set global default concrete model
margo models --set <provider/model> [--protocol auto|openai-chat|openai-responses|anthropic] [--effort low|medium|high]

# Create failover or round_robin pool (@<name>) and set default
margo pools add daily <provA/model1> <provB/model2> --strategy failover --set-default [--effort medium] [--idle-timeout 2m] [--overflow] [--replace]
margo pools list --json

# Per-model concurrency cap without changing global @pool (0 = unlimited)
margo models --model <provider/model> --max-concurrency 4
```

Mandatory verification sequence:

```sh
margo config validate --json
margo doctor --quick            # verifies system=true tools=true across default or all @pool members
margo doctor                    # also runs 260-line prompt cache double-probe (cache=true)
margo config explain --json
```

If an aggregator model fails protocol auto-detection in `doctor`, pin its protocol and re-probe:

```sh
margo models --model <provider/model> --protocol anthropic
margo doctor --quick <provider/model>
```

## 4. Local Diff & Manual PR Review

```sh
# Local diff (no subcommand implies review)
margo review --json                              # working tree (staged+unstaged+untracked) vs HEAD
margo review --base main --json                  # working tree vs merge-base(main, HEAD)
margo review --base main --head HEAD --json      # committed only: merge-base(main, HEAD)..HEAD
# Flags: --json | --md, -v, --model <id|@pool>, --effort low|medium|high, --timeout 20m, --fresh, --fs local|git-tree|layerfs|layerfs-strict
```

Manual PR review auto-spawns a detached `margo serve` if none is running (except `--fs=layerfs-strict`, which runs foreground-only with no saved draft), uses express `+1` priority over background watch jobs, and ALWAYS saves a local draft without auto-posting:

```sh
margo pr <owner/repo#N|PR_URL> --json [--model ID] [--effort LEVEL] [--full] [--fresh]
margo pr <owner/repo#N|PR_URL> --queue --json    # enqueue and return {pr, attempt_id}

margo jobs --json
margo jobs <attempt-id> --json
margo jobs wait <attempt-id> --timeout 45m --json
margo jobs retry <attempt-id> [--fresh] --json

margo drafts [--all] --json
margo drafts <draft-id> --json
margo drafts preview <draft-id> [--drop f1,f2] --json
margo post <draft-id> [--drop f1,f2] --yes --json    # --yes required when stdin is non-TTY; requires user approval
margo post <draft-id> --reconcile --json             # reconcile interrupted publish (display_status="reconciliation pending") without duplicating
margo discard <draft-id>
```

## 5. GitHub Auth & PR Watch Service (`margo serve`)

### GitHub auth

```sh
margo github status --json
```

- **Headless / env default mode**: `margo github use --default --json` -> resolves `GH_TOKEN` -> `GITHUB_TOKEN` -> `gh auth token`.
- **Dedicated keyring account** (isolated from terminal `gh`, hot-reloads into running `margo serve`):
  - `margo github import [login] --json` (copies from local `gh`)
  - `margo github login --web --json` (prints device code + URL to stderr for user to authorize)
  - User runs privately: `printf '%s\n' "$PAT" | margo github login --token-stdin`
  - Switch/remove: `margo github use <login> --json`, `margo github logout [login] --json`
  - Accept repo collaborator invite: `margo github accept <owner/repo> --json`
- Switching GitHub accounts automatically disables all `auto_post` flags.

### Watch scope, routes & limits

CLI-configurable:

```sh
margo repos set <owner/repo> --watch include     # or exclude
margo repos set <owner/repo> --model @daily --effort medium --language en --tokens-per-day 2M --max-lines 5000 --inline-min-severity warning --auto-post false
margo repos list --json
margo repos clear <owner/repo>
margo config limits --per-hour 5 --per-day 30 --tokens-per-day 10M --json
```

`config.json`-only fields (path from `margo config path`; `margo serve` hot-reloads disk edits automatically):
- Top-level: `language` (`zh`|`en`|`ja`, default `zh`), `concurrency` (default `2`), `worker_concurrency` (default `8`), `max_lines` (`0` = unlimited globally; per-repo `0`/`default`/`unlimited` reverts to global), `inline_min_severity` (`critical`|`error`|`warning`|`info`, default `warning`), `process_priority` (`low`|`normal`), `fs` (`{backend: "local"|"git-tree"|"layerfs"}`).
- `watch`: `owners` (`["org"]`), `interval` (`"2m"`), `debounce` (`"5m"`), `wait_for_checks` (`true`), `followup` (`true`, enables `/margo recheck` polling on active local Margo inline threads), `auto_post` (`false`), `job_timeout` (`"45m"`), `limits` (`per_hour` default `3`, `per_day` default `20`, `tokens_per_day` default `0`).
- `routes`: evaluated top-to-bottom per field (`repos` globs + `!` exclusions, `authors` `@login*` or GitHub roles `OWNER`/`MEMBER`/`COLLABORATOR`/`CONTRIBUTOR`/`FIRST_TIME_CONTRIBUTOR`, `who` `me`|`requested`|`!me`|`!requested`, `action` `review`|`skip`, `auto_post`, `model`, `effort`, `intensity`, `timeout`). Takes precedence over `repos[]`/`people[]`.

**Default-route gotcha**: Omitted `routes` defaults to `[{"name":"default","who":["me"],"action":"review"}]`, matching ONLY PRs authored by the active GitHub user. To watch teammates' PRs, reviewer-requested PRs, or when using a dedicated bot account, add explicit `routes`:

```json
{
  "watch": {
    "owners": ["my-org"],
    "interval": "2m",
    "debounce": "5m",
    "wait_for_checks": true,
    "followup": true,
    "auto_post": false
  },
  "routes": [
    { "name": "skip-bots", "authors": ["@*bot*"], "action": "skip" },
    { "name": "team-prs", "authors": ["OWNER", "MEMBER", "COLLABORATOR"], "action": "review", "model": "@daily" }
  ]
}
```

Use `"who": ["requested"]` to restrict to PRs requesting the active account as reviewer. Always validate and verify effective matching:

```sh
margo config validate --json
margo config explain --repo my-org/repo --author alice --role COLLABORATOR --requested --json
```

### Run & supervise `margo serve`

Single instance enforced via `serve.lock` in state dir.

- **Foreground / tmux / container**: `margo serve`
- **Linux (`systemd --user`)**: write `~/.config/systemd/user/margo.service`:
  ```ini
  [Unit]
  Description=Margo PR review service
  After=network-online.target
  [Service]
  Type=simple
  ExecStart=%h/go/bin/margo serve
  # EnvironmentFile=%h/.config/margo/env   # chmod 600 if using --key-env / GH_TOKEN
  Restart=on-failure
  RestartSec=5
  [Install]
  WantedBy=default.target
  ```
  Run `systemctl --user daemon-reload && systemctl --user enable --now margo.service` (add `loginctl enable-linger "$USER"` on headless servers).
- **macOS (`launchd`)**: write `~/Library/LaunchAgents/com.klarkxy.margo.serve.plist` invoking `<abs-margo-path>` with `ProgramArguments: ["<abs-margo-path>", "serve"]`, `RunAtLoad: true`, `KeepAlive: true`, then `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.klarkxy.margo.serve.plist`.
- **Windows (without tray)**:
  ```powershell
  schtasks /Create /TN "MargoServe" /SC ONLOGON /TR "`"$((Get-Command margo).Source)`" serve" /RL LIMITED /F
  schtasks /Run /TN "MargoServe"
  ```
  (Auto-spawned `margo serve` from CLI commands may exit with parent inside restricted Windows job objects; use Scheduled Task for persistent watching.)

### Runtime verification

```sh
margo serve status
```

Confirm `Readiness: ready`, `Discovery: enabled`, `Repo <owner/repo>: read pulls ..., write review ...`, and check `Log file:` on errors. Invalid `config.json` edits keep last-good config active and log to `serve.log`.
