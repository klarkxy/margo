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

   Pass `--key-stdin` instead of `--key-env` to store keys in the OS keyring, or `--url` for OpenRouter and custom gateways.

2. **Review local changes.** Run from any Git repository (local diffs stay local and do not require GitHub auth):

   ```sh
   margo review --json                 # working tree vs HEAD
   margo review --base main --json     # working tree vs merge-base(main, HEAD)
   ```

3. **Review a GitHub PR and publish a draft.** Connect GitHub via `margo github login --web`, `margo github import` (requires `gh`), or `GH_TOKEN`/`GITHUB_TOKEN`. `margo pr` auto-starts the local service if needed and always saves a local draft first:

   ```sh
   margo github status --json
   margo pr owner/repo#123 --json
   margo drafts preview <draft-id> --json
   margo post <draft-id>
   ```

   Inspect findings, coverage, and direction assessments before posting, or run `margo discard <draft-id>` to leave it unpublished.

4. **Run background PR watch (optional).** Add a repository to watch scope and keep `margo serve` running:

   ```sh
   margo repos set owner/repo --watch include
   margo serve
   margo serve status
   ```

## Desktop monitoring dashboard (optional)

`margo-tray` is an optional desktop tray app that connects to `margo serve` strictly over the local HTTP API (`internal/api`). Use it as a lightweight monitoring dashboard to view service health, active and queued reviews, run history, token usage, and configuration at a glance—it is not required to run or automate Margo.

On Linux, the desktop app needs a graphical session and GTK 3; for a tray icon, install an AppIndicator library such as `libayatana-appindicator3-1` on Debian/Ubuntu.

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

The tray connects to an existing `margo serve` instance or starts one; choose **Open Margo** from the tray menu if the window is hidden.

## Next steps

- [CLI for agents and scripts](docs/guide.md#cli-for-agents-and-scripts) — local diffs, queued PR reviews, draft publishing, and JSON output.
- [Headless Agent skill](skills/margo-cli/SKILL.md) — CLI installation, configuration, and background operation for coding agents.
- [User guide](docs/guide.md) — provider setup, review and publish workflow, automation, and troubleshooting.
- [Advanced reference](docs/reference.md) · [Documentation index](docs/README.md)

[Apache License 2.0](LICENSE)
