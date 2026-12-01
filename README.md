# Margo

Margo has notes.

[简体中文](docs/README.zh-CN.md)

Margo is a local-first code review agent for diffs. It reviews uncommitted changes, a committed range, or a GitHub pull request with read-only repository tools, verifies candidate findings with a second agent pass, and writes local terminal, JSON, Markdown, or review-draft output.

Status: early development. Local review and GitHub PR drafts with confirmed posting are implemented; watch mode and the tray are not.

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
margo review -v --model klarkxy/deepseek-v4.1-flash --effort low --verify independent
```

`--verify` accepts `independent` (the default) or `fork`. With no command, `margo` behaves like `margo review`.

List tool-capable models visible through the local model provider:

```sh
margo models
```

Check which streaming protocol works for a model:

```sh
margo doctor [model]
```

## GitHub pull request reviews

Create a local draft for an open pull request:

```sh
margo pr owner/repo#123 --model klarkxy/deepseek-v4.1-flash
```

The argument can also be a pull request URL. Margo finds the local clone by first looking for a `repos` entry in `os.UserConfigDir()/margo/config.json` whose `name` is `owner/repo` (case-insensitive):

```json
{
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone" }
  ]
}
```

If there is no matching entry, Margo uses the current directory when one of its git remotes points at that GitHub repository. The command fetches `refs/pull/<number>/head` into `refs/margo/pull/<number>/head`, reviews the merge-base range in a temporary worktree, and saves a draft under `os.UserCacheDir()/margo/drafts/`. It never posts the review directly.

List drafts or show one draft's exact posting preview:

```sh
margo drafts
margo drafts <draft-id>
```

Post a draft after checking the preview:

```sh
margo post <draft-id>
margo post <draft-id> --drop <finding-id>[,<finding-id>...]
margo post <draft-id> --yes
```

When standard input is a terminal, `margo post` asks for confirmation. When it is not a terminal, `--yes` is required. Posting refuses drafts that were already posted, drafts with no postable findings after drops, closed pull requests, and drafts whose pull request head SHA has changed. A successful post creates one GitHub review with `event` fixed to `COMMENT`: inline findings become line comments and other posted findings go into the review body.

Only `bug` and `security` findings are posted. `investigate` findings are never posted; they remain visible in the local preview as not posted.

Discard a draft:

```sh
margo discard <draft-id>
```

## GitHub authentication

GitHub tokens are resolved in this order: `GH_TOKEN`, `GITHUB_TOKEN`, then `gh auth token`. `margo pr` uses the token to read pull request metadata, and `margo post` uses it to create the review. The token is used only inside the GitHub client and is not written to prompts, drafts, logs, or error messages.

## Model setup

Margo first looks for a local magpie gateway on `127.0.0.1` (default port `3425`, or the read-only `port` value in magpie's settings). When detected, it uses the gateway key `magpie-margo` and can list gateway models with `margo models`.

You can instead configure providers in `os.UserConfigDir()/margo/config.json`; API keys are read only from the environment variables named by `api_key_env`. The binary itself never stores plaintext keys.

If no doctor result exists for a model, Margo runs the protocol checks automatically before starting a review.

## License

Margo is distributed under the Star And Thank Author License (SATA) 2.1. See [LICENSE.txt](LICENSE.txt).
