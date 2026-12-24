# Margo

<p align="center">
  <img src="docs/assets/margo.png" alt="Margo, drawn in crayon, wearing a checkered hat with flowers" width="300">
</p>

[简体中文](docs/README.zh-CN.md) · [日本語](docs/README.ja.md)

Margo is a local-first code review agent for Git diffs and GitHub pull requests. Use the desktop app to run reviews, inspect evidence-backed findings and coverage, and decide what to post. The [CLI](docs/guide.md#cli-for-agents-and-scripts) is a fully supported interface for agents, scripts, and reviewing local changes.

## Get started on the desktop

You need Git on `PATH` and a Go toolchain matching [go.mod](go.mod) to build from source. On Linux, the desktop app needs a graphical session and GTK 3; for a tray icon, install an AppIndicator library such as `libayatana-appindicator3-1` on Debian/Ubuntu.

**Windows (PowerShell)**

```powershell
git clone https://github.com/klarkxy/margo.git
cd margo
go build -ldflags=-H=windowsgui -o margo-tray.exe ./cmd/margo-tray
.\margo-tray.exe
```

**macOS and Linux (POSIX shell)**

```sh
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo-tray ./cmd/margo-tray
./margo-tray
```

Already cloned Margo? Run the last two commands from the checkout. The tray starts or connects to the local service; choose **Open Margo** from its tray menu if the window is hidden.

## Run your first PR review

1. **Connect a model.** In **Models**, add a provider and its API key, then select a tool-capable default model. Margo sends review context, including code excerpts, to the configured endpoint. Choose one approved for your repository. See [provider setup and data flow](docs/guide.md#connect-a-model).
2. **Connect GitHub.** In **Settings → Publishing**, sign in or import your existing `gh` login. Start with manual reviews and keep auto-post off.
3. **Review one PR.** In **Review**, choose **Review a PR** and enter the GitHub PR URL or `owner/repo#123`. Follow progress in **Runs**, then open the local draft in **Review**.
4. **Decide what to share.** Read the findings, verification summary, and direction assessment. Preview the GitHub review, omit findings as needed, and confirm to post—or leave the draft local.

## Next steps

- [User guide](docs/guide.md) — connect providers, review and publish, enable automation, or troubleshoot.
- [CLI for agents and scripts](docs/guide.md#cli-for-agents-and-scripts) — build the CLI, review local diffs, queue PR reviews, and consume JSON.
- [Advanced reference](docs/reference.md) · [Documentation index](docs/README.md)

- [Headless Agent skill](skills/margo-cli/SKILL.md) — CLI installation, configuration, and background operation for coding agents.

[Apache License 2.0](LICENSE)
