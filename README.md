# Margo

<p align="center">
  <img src="docs/assets/margo.png" alt="Margo, drawn in crayon: a girl with purple eyes in a checkered top hat with flowers, smiling with her chin on her gloved hands" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[简体中文](docs/README.zh-CN.md)

Margo is a local-first code review agent for git diffs and GitHub pull requests. It inspects repositories with read-only tools and outputs terminal text, JSON, Markdown, or local GitHub review drafts. Unverified hypotheses stay local as `investigate` entries and are never posted to GitHub.

## Install

Requirements:

- `git` on `PATH`
- Go toolchain matching `go.mod` (no C compiler required)
- An API key for an `openai-chat`, `openai-responses`, or `anthropic` provider

Install the CLI:

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

Optional desktop tray app (`margo-tray` starts and talks to its own background service; build CLI and tray from the same revision):

```sh
# Windows
go install -ldflags=-H=windowsgui github.com/klarkxy/margo/cmd/margo-tray@latest

# macOS and Linux
go install github.com/klarkxy/margo/cmd/margo-tray@latest
```

From a local checkout, `go build ./cmd/margo` and `go build ./cmd/margo-tray` (on Windows add `-ldflags -H=windowsgui`) produce the same binaries. On Linux, `margo-tray` requires GTK 3 and a graphical session; the tray icon also requires `libayatana-appindicator3-1`. GUI launchers do not inherit shell variables, so set model API keys as user environment variables or start `margo-tray` from a configured shell.

## Setup

Run `margo config path` to locate `config.json`. Add a provider and default model (`<provider>/<model-id>`, or `//<model-id>` when a model ID on the first provider contains a slash):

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

Margo never stores API keys. Non-loopback providers must use `https://`. Export the key in your environment and check connectivity and effective settings:

```sh
export DEEPSEEK_API_KEY=...
margo doctor
margo config validate
margo config explain
```

GitHub credentials are required only for `margo pr`, `margo post`, `margo serve`, and `margo-tray`. When `github.user` is unset, Margo uses `GH_TOKEN`, `GITHUB_TOKEN`, or `gh auth token`. When `github.user` is set, Margo uses only `gh auth token --hostname github.com --user <user>`, and changing `github.user` requires restarting the service.

## Usage

```sh
# Local diff review
margo
margo review --base main

# GitHub PR draft workflow
margo pr owner/repo#123
margo drafts
margo drafts preview <draft-id>
margo post <draft-id>
margo discard <draft-id>

# Background service and attempts
margo serve
margo serve status
margo jobs
```

Run `margo --help` for subcommands and flags, and `margo config explain` for effective defaults and precedence.

Key invariants:

- Manual reviews save local drafts only. Only watch-triggered reviews auto-post when `watch.auto_post` is enabled.
- If a draft is marked reconciliation pending after an interrupted publish, run `margo post <draft-id> --reconcile` to look up the original review without posting a duplicate.
- Stop `margo serve` and `margo-tray` and back up the state directory before upgrading. Verify the running build with `margo serve status`.

## Development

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
