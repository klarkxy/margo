# Margo

<p align="center">
  <img src="docs/assets/margo.png" alt="Margo, drawn in crayon, wearing a checkered hat with flowers" width="300">
</p>

[简体中文](docs/README.zh-CN.md) · [日本語](docs/README.ja.md)

Margo is a local-first, CLI-first code review agent for Git diffs and GitHub pull requests. Run reviews, inspect evidence-backed findings and coverage, publish drafts, and operate unattended background PR watch directly from the `margo` CLI and `margo serve` daemon—designed for developers, scripts, and coding agents. An optional desktop tray app (`margo-tray`) connects to the local service API as a monitoring dashboard.

## Install the CLI

You need Git on `PATH` and a Go toolchain matching [go.mod](go.mod) (no C compiler required).

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

Or build from a local checkout:

**macOS and Linux (POSIX shell)**

```sh
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo ./cmd/margo
```

**Windows (PowerShell)**

```powershell
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo.exe ./cmd/margo
```

Put the built binary on `PATH` (or invoke `./margo` / `.\margo.exe`). Run `margo --help` for the full command list.

## Quick start

1. **Configure a model provider.** Add a provider with a tool-capable default model and verify connectivity. Margo sends review context, including code excerpts, to the configured endpoint—choose one approved for your repository. See [provider setup and data flow](docs/guide.md#connect-a-model).

   ```sh
   margo providers add --preset deepseek --key-env DEEPSEEK_API_KEY --model deepseek-chat
   margo doctor --quick
   ```

   Check the probe output for `system=true tools=true` (`margo doctor --quick` can still exit `0` when a model probe fails, and may exit `1` if watch is configured and GitHub access checks fail). As an alternative to `--key-env`, pipe a key into `--key-stdin` to store it in the OS keyring (`printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin --model deepseek-chat`); use `--key-env` on headless hosts without a keyring, `--replace` when overwriting an existing provider, and `--url` for OpenRouter or custom gateways.

2. **Review local changes.** Run from any Git repository (results print locally and do not require GitHub auth):

   ```sh
   margo review --json                 # working tree vs HEAD
   margo review --base main --json     # working tree vs merge-base(main, HEAD)
   ```

3. **Review a GitHub PR and publish a draft.** Connect GitHub via `margo github login --web` or `margo github import` (both require `gh` and an OS keyring), or on headless hosts use `GH_TOKEN`/`GITHUB_TOKEN` (with `github.user` unset) or `gh auth login`. `margo pr` auto-starts the local service if needed and always saves a local draft first:

   ```sh
   margo github status --json          # verify identity_error is empty and verified_login matches
   margo pr owner/repo#123 --json
   margo drafts preview <draft-id> --json
   margo post <draft-id>               # interactive confirmation; scripts/agents use --yes --json
   ```

   Note that `margo github status --json` exits `0` even when `identity_error` is non-empty (and falls back to offline local auth if the daemon is unreachable). Inspect findings, coverage, and direction assessments before posting—leave the draft local without posting, or run `margo discard <draft-id>` to discard it.

4. **Run background PR watch (optional).** Add a repository to watch scope:

   ```sh
   margo repos set owner/repo --watch include
   ```

   If the local service is already running (for example, auto-started by `margo pr`), it reloads the updated config automatically—check it with `margo serve status`. Otherwise, start `margo serve` in a dedicated terminal or service manager (it runs in the foreground), then check status from another terminal:

   ```sh
   margo serve                         # foreground daemon
   # in another terminal:
   margo serve status
   ```

## Desktop review window (optional)

Local API 4 requires upgrading the `margo serve` daemon and `margo-tray` together using the same build. In **PR reviews**, handle pending decisions and preview the GitHub review before posting. **Repositories** shows the current watch status, lets you request a scan and holds per-repository review overrides. **Usage** shows trends. The CLI and automation work independently.

Open **Settings** for global defaults. Manage providers and pools under **Global settings → Models and providers**. Use **Global settings → Models and providers → Per-model settings** for one model’s limits. In **Repositories → Add monitoring**, enter an owner for discovery or a single repository. Select the owner or repository to edit its overrides. Forks are excluded by default.

Use **Review rules** for ordered rules, **Review rules → PR authors** for author defaults and **Review rules → Test rules** to check a PR. For model and effort, a run override wins, then a matching rule, repository, owner, PR author and global default, in that order. Open **Assistant** from the sidebar. Proposals take effect only after **Apply changes**.

The switch in **Publishing** changes only the default. Explicit owner, repository and rule overrides still apply. To turn off automatic posting everywhere and clear all opt-ins, choose **Stop all now**. Expanding automatic posting requires a verified GitHub account and your confirmation.

On Linux, the desktop app needs a graphical session and GTK 3; for a tray icon, install an AppIndicator library such as `libayatana-appindicator3-1` on Debian/Ubuntu. Run the build commands below from a Margo source checkout root (if you installed the CLI via `go install`, run `git clone https://github.com/klarkxy/margo.git && cd margo` first):

**Windows (PowerShell)**

```powershell
go build -ldflags=-H=windowsgui -o margo-tray.exe ./cmd/margo-tray
.\margo-tray.exe
```

**macOS and Linux (POSIX shell)**

```sh
go build -o margo-tray ./cmd/margo-tray
./margo-tray
```

Place both binaries in the same directory and run `margo gui` to open the window. Under **Active**, select a running PR and expand a task in **Live progress** to see its focus, files, reported usage and available worker stream. Closing the window hides it. The tray menu lets you quit and either stop the service or keep it running. Use `margo serve stop` to stop the service from a terminal.

## Offline model metadata snapshot

Margo embeds a compact, offline snapshot of official provider model limits and capabilities (`context`, `output`, `reasoning`, `tool_call`, `structured_output`) in `internal/llm/models_dev_snapshot.json`, generated from `https://models.dev/api.json`. Normal builds, tests, startup, and reviews never contact `models.dev`. Metadata resolves with strict precedence: explicit per-model `config.json` overrides (`models.<id>.context_window` / `max_output`) > valid provider metadata > embedded snapshot > unknown-model defaults. The snapshot never changes wire protocol, base URL, API key, model availability, billing, default request `max_tokens`, or reasoning effort.

- **Refresh from upstream:** run `go generate ./internal/llm` (or `go run ./internal/llm/cmd/genmodels -out internal/llm/models_dev_snapshot.json`).
- **Generate offline from a local file:** run `go run ./internal/llm/cmd/genmodels -in /path/to/api.json -out internal/llm/models_dev_snapshot.json`. Identical input produces byte-identical output, and invalid or empty input leaves an existing valid snapshot untouched.
- **When to refresh:** refresh manually when adding support for newly released official models or when upstream context/output limits change; review the snapshot diff and run `go test -race -count=1 ./...` before committing.
- **Rollback:** restore the previous snapshot with `git checkout <previous-commit> -- internal/llm/models_dev_snapshot.json` (or `git revert <commit>`), or override a specific model immediately in `config.json` under `models.<provider/model>.context_window` / `max_output`.

## Next steps

- [CLI for agents and scripts](docs/guide.md#cli-for-agents-and-scripts) — local diffs, queued PR reviews, draft publishing, and JSON output.
- [Headless Agent skill](skills/margo-cli/SKILL.md) — CLI installation, configuration, and background operation for coding agents.
- [User guide](docs/guide.md) — provider setup, review and publish workflow, automation, and troubleshooting.
- [Advanced reference](docs/reference.md) · [Documentation index](docs/README.md)

[Apache License 2.0](LICENSE)
