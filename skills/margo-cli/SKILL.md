---
name: margo-cli
description: Headless `margo` CLI installation, provider/model/pool configuration, local diff & PR review execution, draft publishing, and `margo serve` PR watch daemon setup without `margo-tray`.
---

# margo-cli (Headless Agent Runbook)

Target: install and operate `margo` without `margo-tray`. Inspect CLI surface via top-level `margo --help`, then leaf subcommand `--help` (e.g. `margo providers add --help`, `margo jobs wait --help`, `margo config limits --help`). Do NOT rely on group-level `--help` (`providers`/`pools`/`repos` print `list` help only; `github --help` prints `status` help; `margo config --help` exits `2` as unknown subcommand). Note that `margo config validate --help` and `margo config explain --help` print flags to stderr but exit `2` (inspect output text, not exit code). Always prefer non-interactive flags (`--json`, `--yes`, `--set`, `--key-env`, `--queue`).

## Invariants & Hard Constraints

- **Secrets**: Never request raw API keys/tokens in chat, never place secrets in `config.json`, launchd plists, or command literals, and never run `env`/`printenv`/`gh auth token` or dump service env blocks to inspect secrets. Check env var presence only (without printing values); use `--key-env <ENV>` (headless) or pipe an existing env var into `--key-stdin`; if a new key must be entered, give the user the exact stdin command to run locally.
- **GitHub writes**: Never run `margo post`, `margo github accept`, or enable `auto_post` (`watch.auto_post`, `repos[].auto_post`, `routes[].auto_post`) without explicit user approval (`github accept` mutates repository membership via `PATCH /user/repository_invitations/{id}` and triggers watch refresh). Before writing: first confirm the running daemon responds cleanly via `margo serve status` (because `margo github status --json` silently falls back to offline local auth if daemon discovery hits its 1.5s timeout or `/api/github/auth` errors), then verify `margo github status --json` has empty/absent `identity_error` and `verified_login` matching the target account (in default mode `active_user`/`configured_user` are omitted; command exits `0` even when `identity_error` is non-empty). If daemon responsiveness or identity is uncertain, restart the daemon cleanly with the target credentials before posting.
- **No-keyring environments** (headless Linux, SSH, containers, systemd): OS keyring (`go-keyring`) fails without a Secret Service daemon. Use `--key-env <ENV>` for LLM providers and `GH_TOKEN`/`GITHUB_TOKEN` (or `gh auth login`) with `github.user` unset, or `margo github use <login>` backed by `gh auth token --user <login>`. Do NOT use `margo github import`/`login` on keyring-less hosts.
- **Daemon process environment**: `api_key_env`, `GH_TOKEN`/`GITHUB_TOKEN`, and `PATH` (for `git` and `gh`) are read from `margo serve`'s own startup environment, NOT the caller's shell, and are NOT refreshed by `config.json` hot-reload. After changing env vars or `EnvironmentFile`, restart `margo serve` via its supervisor (or stop any unmanaged daemon and relaunch with the target env).
- **Non-loopback provider URLs**: Must use `https://`.
- **Exit codes**: `0` command finished (NOT a guarantee of healthy probes, complete review coverage, or posted review—always inspect JSON/stdout); `1` general fallback (runtime/network/service error, invalid `config.json`, `config validate` failure, missing draft/attempt ID / HTTP 404, some value validation errors, local config conflict); `2` flag parse error and explicit CLI arg validation (plus `config validate/explain --help`); `3` refused/canceled/superseded/already-posted/reconcile-pending/HTTP 409; `4` `jobs wait` timeout (attempt remains running). Never classify solely by `1` vs `2`—inspect JSON (`valid`/`problems`, `outcome`, `error`) and stderr.

## 1. Install / Upgrade CLI

Requires `git` on `PATH` and Go matching `go.mod` (no C compiler; `GOTOOLCHAIN=auto` auto-fetches toolchain). `margo github import`, `margo github login --web`, and `gh auth token` fallback additionally require `gh` on `PATH` (including inside `margo serve`'s `PATH` when the daemon executes `import` or `gh` token lookups).

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
# Local checkout alternative: go install ./cmd/margo
```

Verify binary and config path (if `margo` is missing from `PATH`, locate via `$(go env GOBIN)` or `$(go env GOPATH)/bin`):

```sh
margo --help
margo config path
```

Upgrade when `margo serve` (or `margo-tray`) is active:
1. Run `margo serve status` -> record old `Service build:` and `Log file:` parent directory (state dir).
2. Stop every running `margo serve` (and `margo-tray` if present):
   - Managed service: stop via supervisor so it cannot auto-restart (`systemctl --user stop margo.service`; macOS `launchctl bootout <domain>/com.klarkxy.margo.serve`, NOT `launchctl stop`/SIGTERM; Windows `schtasks /End /TN "MargoServe"`).
   - Unmanaged or tray-spawned daemon: terminate the `margo` process directly (e.g. POSIX `pkill -TERM -x margo`, Windows `Stop-Process -Name margo`).
3. Wait until all `margo` PIDs have actually exited (`serve.json` disappears before graceful drain releases `serve.lock`; on Windows a live `margo.exe` blocks `go install`). Do NOT run `pr`/`drafts`/`jobs`/`post`/`discard` during downtime (they auto-spawn an unmanaged daemon).
4. Back up state dir, reinstall `margo`, and inspect the installed binary build via `go version -m <abs-margo-path>` (POSIX: `command -v margo`; PowerShell: `(Get-Command margo).Source`) checking module version or `vcs.revision` (`git-<first-12-hex>`).
5. Restart `margo serve` and verify `margo serve status` reports the expected `Service build:` matching step 4.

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
# Built-in preset (headless env var; ensure margo serve also starts with this env var)
margo providers add --preset deepseek --key-env DEEPSEEK_API_KEY

# Built-in preset (desktop OS keyring from already-exported env var)
# Note: writes provider with api_key_env="" to config.json before keyring set; if keyring fails (exit 1), retry with --key-env requires --replace
printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin

# Custom gateway / OpenRouter (--protocol: auto | openai-chat | openai-responses | anthropic)
margo providers add openrouter --url https://openrouter.ai/api/v1 --key-env OPENROUTER_API_KEY
margo providers add upstream --url https://gateway.example.com/v1 --protocol auto --key-env GATEWAY_KEY
```

Flags:
- `--replace` overwrites the ENTIRE `ProviderConfig` (not a partial patch): re-pass `--url`, `--protocol`, and `--key-env`/`--key-stdin` or omitted fields are cleared/reset. To change only the default model, use `margo models --set <provider/model>`.
- `--replace --key-env` does NOT delete an existing OS keyring secret for that provider name; because keyring takes precedence over `api_key_env`, run `margo providers clear-key <name>` when switching from keyring to `--key-env` (or rotating away from keyring).
- `--model <id>` also sets global default model.
- Key management: `margo providers set-key <name> --key-stdin`, `margo providers clear-key <name>`, `margo providers remove <name> [--keep-key]`, `margo providers test [name] [--model ID]`.

## 3. Model Selection, Pools & Verification

Pipeline is `Survey -> Planner -> Parallel Directions -> Recheck` with shared L0-L2 prompt cache prefixes. Selection criteria:
1. Tool-calling required (`margo models --json` already excludes `tool_call: false`).
2. `context_window >= 128000` preferred; strong coding/reasoning tier.
3. Prompt caching (`cache=true` in `margo doctor`) strongly preferred for cost/latency.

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
margo config validate --json    # require valid == true (note: may persist legacy rule migration to config.json)
margo doctor --quick            # fast live probe across default model or all @pool members
margo doctor                    # includes 260-line prompt cache double-probe
```

Doctor verification rules:
- Exit code alone does NOT prove model health: `system=false`/`tools=false`, skipped probe (no model configured), or paused repo access can still exit `0`; missing GitHub credentials when watch is configured causes exit `1` (`GitHub repository access undetermined` on stderr) even when all model probes pass. Always parse stdout and require `system=true tools=true` (and `cache=true` for full `doctor`) on the selected protocol, with no skipped-probe message.
- Full `margo doctor` reuses cached results in `<StateDir>/doctor.json` for 7 days keyed by `(provider, model, protocol)` (ignoring `base_url` or key changes); `--quick` skips the cache probe and does not refresh cached `cache` entries. After changing `base_url` or rotating keys (or if `doctor.json` is corrupt), delete `<StateDir>/doctor.json` (or its matching entry) before running `margo doctor` to force a fresh cache probe.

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
margo pr <owner/repo#N|PR_URL> --queue --json    # async enqueue; returns {"pr","attempt_id"} (attempt_id may be empty if queued/coalesced -> poll `margo jobs --json`)

margo jobs --json
margo jobs <attempt-id> --json                   # exits 0 for running/failed/timed_out records; check finished_at, outcome=="succeeded", draft_id
margo jobs wait <attempt-id> --timeout 45m --json # preferred; exit 4/interrupt outputs {"id","status","error"} instead of AttemptView
margo jobs retry <attempt-id> [--fresh] --json   # async enqueue (exit 3 if still running); returns NEW attempt_id (or empty if queued -> check `margo jobs --json`)

margo drafts [--all] --json
margo drafts <draft-id> --json
margo drafts preview <draft-id> [--drop f1,f2] --json
margo post <draft-id> [--drop f1,f2] --yes --json    # --yes required when stdin is non-TTY; requires user approval
margo post <draft-id> --reconcile --json             # reconcile display_status=="reconciliation pending" without duplicating
margo discard <draft-id>
```

Result & reconcile checks:
- **Coverage check**: `margo review`, `margo pr`, and `margo jobs wait` exit `0` even when `coverage.status` is `"partial"` or `"failed"`. Require `metadata.coverage.status` (draft JSON: `coverage.status`) in `{"complete", "skipped"}`, empty `incomplete_directions`, and empty `coverage.failures` before treating a review as complete or posting it.
- **`post --reconcile --json` check**: Exit `0` with `review_id == 0` / `reconciled == false` means the stale publish intent was cleared and NO review was posted (re-run `margo post` if publishing is still wanted). A non-zero exit or non-empty `warnings` with `review_id != 0` can indicate partial publication—require exit `0`, `review_id != 0`, empty `warnings`, and verify `margo drafts <draft-id> --json` (`display_status`, `posted`). On non-zero exit (e.g. exit `3` when no intent or within grace window), stdout may be empty (read stderr).

## 5. GitHub Auth & PR Watch Service (`margo serve`)

### GitHub auth

```sh
margo github status --json
```

- **Headless / env default mode**: Leave `github.user` unset (`margo github use --default --json` resolves `GH_TOKEN` -> `GITHUB_TOKEN` -> `gh auth token`).
  - **Daemon caveat**: When `margo serve` is running, `margo github use --default` executes inside the daemon against the daemon's own env, ignores token-resolution failure (can clear the daemon's active GitHub client or fall back to daemon `gh`), and still exits `0`. Ensure `margo serve` is started with the target `GH_TOKEN`/`GITHUB_TOKEN` before running `use --default`, confirm daemon responsiveness with `margo serve status`, and check `verified_login` / `identity_error` in returned JSON.
- **Dedicated account (`github.user` set)**:
  - `margo github use <login> --json`: works WITH OS keyring OR headless without keyring (falls back to `gh auth token --hostname github.com --user <login>`). Hot-reloads into running `margo serve` when reachable; if daemon discovery times out, the offline write to `config.json` does NOT switch a running daemon's active client (restart daemon or re-run when reachable).
  - Keyring-only onboarding commands (fail with exit `1` without working OS keyring):
    - `margo github import [login] --json` (requires `gh` on daemon `PATH` when `margo serve` is running, or caller `PATH` when offline)
    - `margo github login --web --json` (requires `gh` on caller `PATH`; prints device code + URL to stderr for user to authorize)
    - User runs privately: `printf '%s\n' "$PAT" | margo github login --token-stdin`
  - Remove stored dedicated account: `margo github logout [login] --json`
  - Accept repo collaborator invite (requires explicit user approval): `margo github accept <owner/repo> --json`
- **Auto-post safety**: Switching `github.user` via Margo (`use`/`login`/`import`/`logout`) automatically disables all `auto_post` flags. Swapping `GH_TOKEN` or active `gh` login while staying in default mode (`github.user` unset) does NOT disable `auto_post`—disable `auto_post` explicitly before changing default-mode tokens.

### Watch scope, routes & limits

CLI-configurable:

```sh
margo repos set <owner/repo> --watch include     # or exclude
margo repos set <owner/repo> --model @daily --effort medium --language en --tokens-per-day 2M --max-lines 5000 --inline-min-severity warning --auto-post false
margo repos list --json
margo repos clear <owner/repo>
margo config limits --per-hour 5 --per-day 30 --tokens-per-day 10M --json
```

`config.json`-only fields (path from `margo config path`):
- Top-level: `language` (`zh`|`en`|`ja`, default `zh`), `concurrency` (default `2`), `worker_concurrency` (default `8`), `max_lines` (`0` = unlimited globally; per-repo `0`/`default`/`unlimited` reverts to global), `inline_min_severity` (`critical`|`error`|`warning`|`info`, default `warning`), `conservative_filter` (`true`|`false`, default `true`), `process_priority` (`low`|`normal`), `fs` (`{backend: "local"|"git-tree"|"layerfs"}`).
- `watch`: `owners` (`["org"]`, no `@` prefix), `interval` (`"2m"`), `debounce` (`"5m"`), `wait_for_checks` (`true`), `followup` (`true`, enables `/margo recheck` polling on active local Margo inline threads), `auto_post` (`false`), `job_timeout` (`"45m"`), `limits` (`per_hour` default `3`, `per_day` default `20`, `tokens_per_day` default `0`).
  - **`watch.followup` persistence caveat**: `WatchConfig.MarshalJSON` currently omits `followup`, so any subsequent typed CLI write (`providers add`, `models`, `repos set`, `config limits`) silently drops `"followup": false` and reverts it to `true`. If disabling `followup`, re-apply `"followup": false` after CLI config writes, verify `config validate --json` + `config explain --json`, and confirm the running daemon loaded the updated config (no reload error in `serve.log`).
- `routes`: Ordered rules matching `repos` (globs + `!` exclusions), `authors` (`@login*` or GitHub roles `OWNER`/`MEMBER`/`COLLABORATOR`/`CONTRIBUTOR`/`FIRST_TIME_CONTRIBUTOR`), and `who` (`me`|`requested`|`!me`|`!requested`).
  - Run settings (`model`, `effort`, `intensity`, `plan`, `timeout`): evaluated top-to-bottom per field across matching routes (including local `margo review` and manual `margo pr`), overriding `repos[]`/`people[]`.
  - Watch screening (`action`: `review`|`skip`, or omit `action` for field-only overrides): applies after watch scope gating (`watch.owners` and `repos[].watch_mode`); first matching rule with an `action` decides whether automatic watch reviews or skips the PR.
  - `auto_post`: evaluated against matching rules (up to the deciding `action` rule when one matches), falling back to `repos[].auto_post` -> `watch.auto_post` and gated by publish-time eligibility (`ShouldAutoPost`).

**Omitting `routes` & `rules_migrated` (3 states)**:
1. `config.json` does not exist yet -> defaults to `[{"name":"default","who":["me"],"action":"review"}]` (matches ONLY PRs authored by active GitHub user).
2. `config.json` has `"rules_migrated": true` (automatically written by typed CLI writes such as `providers add`, `repos set`, `config limits`) -> omitting `routes` means **0 routes** (all PRs skipped as `no_rule_matched`, even though `config validate` returns `valid: true`). Always write `routes` explicitly.
3. Legacy `config.json` without `rules_migrated: true` -> first load/validate migrates legacy `watch.who`/`watch.authors` by appending a fallback rule (even if `routes` already exists) and may rewrite `config.json`. Include `"rules_migrated": true` when hand-authoring modern `routes` in `config.json`.

Deep-merge example (merge individual keys inside `watch` without wiping existing `watch.limits`/`watch.job_timeout`, and preserve `providers`/`pools`/`model`; omit `model` on a route to inherit global default or set an already-configured model/`@pool`):

```json
{
  "rules_migrated": true,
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
    { "name": "team-prs", "authors": ["OWNER", "MEMBER", "COLLABORATOR"], "action": "review" }
  ]
}
```

Use `"who": ["requested"]` to restrict to PRs requesting the active account as reviewer. Always validate and test static rule matching on disk (`--me <verified_login>` is required when `github.user` is unset so `who` rules resolve; `review.decision` does not evaluate watch inclusion/exclusion, draft-PR skips, or `HasPostedDraft`):

```sh
margo config validate --json
margo config explain --repo my-org/repo --author alice --role COLLABORATOR --me <verified_login> --requested --json
margo config explain --repo my-org/repo --author alice --role COLLABORATOR --me <verified_login> --requested=false --json
```

### Run & supervise `margo serve`

Single instance enforced via `serve.lock` in state dir.

**Mutual exclusion with CLI auto-spawn**: Before enabling/starting/restarting any OS-managed service, stop and confirm exit of ALL running `margo serve` processes (including unmanaged instances spawned by `margo pr`/`drafts`/`jobs`/`post`/`discard` or `margo-tray`); otherwise the managed unit fails `serve.lock` with exit `1` and enters a restart loop while `margo serve status` keeps reporting the old unmanaged process as healthy.

- **Foreground / tmux / container**: `margo serve`
- **Linux (`systemd --user`)**:
  1. Resolve absolute binary path via `command -v margo` (do not hardcode `%h/go/bin/margo`). Ensure `PATH` inside the unit includes directories containing `git` (and `gh` if used).
  2. If using `--key-env` or `GH_TOKEN`, create `~/.config/margo/env` (`chmod 600`, `KEY=VALUE` lines without shell expansion) locally and load via `EnvironmentFile`.
  3. Write `~/.config/systemd/user/margo.service` (do not rely on system-level `After=network-online.target` in a `--user` unit):
     ```ini
     [Unit]
     Description=Margo PR review service
     [Service]
     Type=simple
     Environment=PATH=/usr/local/bin:/usr/bin:/bin
     ExecStart=<abs-margo-path> serve
     EnvironmentFile=-%h/.config/margo/env
     Restart=on-failure
     RestartSec=5
     [Install]
     WantedBy=default.target
     ```
  4. Run `systemctl --user daemon-reload && systemctl --user enable --now margo.service` (add `loginctl enable-linger "$USER"` on headless servers; run `systemctl --user restart margo.service` after any env file change).
  5. Verify unit health (no restart loop): `systemctl --user is-active margo.service` and `systemctl --user status margo.service`.
- **macOS (`launchd`)**:
  1. Store API keys and GitHub credentials in macOS Keychain (`--key-stdin` / `margo github import`), NOT plaintext inside the plist (and never run `launchctl print` against a plist containing secrets, as it prints `EnvironmentVariables`).
  2. Write `~/Library/LaunchAgents/com.klarkxy.margo.serve.plist` with `ProgramArguments: ["<abs-margo-path>", "serve"]`, `RunAtLoad: true`, `KeepAlive: true`, `StandardErrorPath` (e.g. `/tmp/margo-serve.err.log`), and non-secret `EnvironmentVariables.PATH` covering `git`/`gh` (e.g. `/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin`).
  3. Probe domain: `launchctl print gui/$(id -u) >/dev/null 2>&1` -> use `gui/$(id -u)` if present, otherwise fallback to `user/$(id -u)` on headless SSH.
  4. Load: `launchctl bootstrap <domain> ~/Library/LaunchAgents/com.klarkxy.margo.serve.plist`. After plist edits, always run `launchctl bootout <domain>/com.klarkxy.margo.serve` then re-`bootstrap` (do not rely on `kickstart -k` to reload plist changes). Verify state with `launchctl list com.klarkxy.margo.serve` (or `launchctl print <domain>/com.klarkxy.margo.serve` when plist holds no secrets).
- **Windows (without tray)**:
  - Prefer Windows Credential Manager (`--key-stdin` / `margo github import`) so the scheduled task needs no env-var propagation. If using `--key-env`/`GH_TOKEN`, persist user-level env vars locally (`[Environment]::SetEnvironmentVariable('VAR', $env:VAR, 'User')`) and note Task Scheduler may require a fresh logon/session to pick up newly persisted user env vars.
  - Register via PowerShell (`New-ScheduledTaskAction` avoids `schtasks /TR` quoting breakage on paths with spaces; `/OnLogon` triggers at user logon and does not auto-restart on failure unless `RestartCount`/`RestartInterval` is set in `New-ScheduledTaskSettingsSet`):
    ```powershell
    $action = New-ScheduledTaskAction -Execute (Get-Command margo).Source -Argument 'serve'
    $trigger = New-ScheduledTaskTrigger -AtLogOn
    $settings = New-ScheduledTaskSettingsSet -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1)
    Register-ScheduledTask -TaskName 'MargoServe' -Action $action -Trigger $trigger -Settings $settings -Force
    Start-ScheduledTask -TaskName 'MargoServe'
    Get-ScheduledTaskInfo -TaskName 'MargoServe'
    ```

### Runtime & Hot-Reload Verification

```sh
margo serve status
margo github status --json
```

Verify ALL of:
1. Supervisor confirms the managed process is active and not restart-looping.
2. `margo serve status` shows `Readiness: ready`, `Discovery: enabled`, expected `Repo <owner/repo>: read pulls available, ...` lines, and progressing `Last successful poll:` (do not rely on `Readiness: ready` / `Discovery: enabled` alone).
3. `margo github status --json` (after confirming daemon reachability via step 2) shows `verified_login` non-empty and `identity_error` empty (if `VerifyIdentity` fails at startup—e.g., before network is up—the daemon's GitHub client stays `nil` without auto-retry; recover via `margo github use <login> --json` or restarting the service).
4. **Hot-reload boundary**: `margo serve` keeps `lastGood` (and logs `reload config.json failed` to `serve.log`) on missing `config.json` (when one previously existed), JSON parse errors, `validateConfig` errors, or `ValidateModelTransition` errors. `ConfigIssues` (duplicate `repos`, `@`-prefixed `watch.owners`) and unknown keys are NOT rejected by hot-reload and can silently disable watching—always gate manual `config.json` edits on `config.json` existing and `margo config validate --json` returning `valid == true`.
