# Margo user guide

[Getting started](../README.md) · [Advanced reference](reference.md) · [简体中文](guide.zh-CN.md) · [日本語](guide.ja.md)

- [Connect a model](#connect-a-model)
- [Review and publish a PR](#review-and-publish-a-pr)
- [Set up automatic reviews](#set-up-automatic-reviews)
- [CLI for agents and scripts](#cli-for-agents-and-scripts)
- [Troubleshoot](#troubleshoot)

## Connect a model

Install `margo` and `margo-tray` together. Run `margo gui` to open the window. The tray connects to a running service or starts one. Closing the window hides it. The first quit option stops a service started by this tray and leaves an independently started service running. Choose the other option to override this behavior. `margo serve stop` preserves queued requests and compatible checkpoints. An unfinished model call may repeat on the next start.

In **Settings → Models**, add and save a provider. Set its API key or key environment variable, choose **More → Test provider**, then select a default model with tool support. Choose the interface language in **Settings → General** and the review language in **Settings → Review**.

Use **Settings → Overview** to describe your goals or try the rules on a PR. **Ask Assistant** opens a message for you to check before sending. Proposed changes build on your current edits. Choose **Add to settings draft**, check the effects on sample PRs and save when ready. A sample only covers known facts about that PR. The selected model can receive the conversation and tool results, including unsaved settings. Enter credentials in the dedicated forms.

| Built-in preset | Base URL | Protocol |
| --- | --- | --- |
| `openai` | `https://api.openai.com/v1` | `openai-responses` |
| `anthropic` | `https://api.anthropic.com` | `anthropic` |
| `deepseek` | `https://api.deepseek.com/v1` | `openai-chat` |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta/openai` | `openai-chat` |

For another provider or gateway, such as OpenRouter, use a custom base URL and select its protocol. Remote endpoints require HTTPS; HTTP is allowed for loopback. Check where any custom gateway forwards requests.

**Where your data goes:** The tray talks to the service over a local API. Margo reads Git data locally; for PRs it also reads from GitHub using the active GitHub account, which needs access to the repository. Margo sends review prompts and the context needed for inference to the selected model endpoint. That can include diff content, source excerpts from read-only tool calls, repository instructions, and PR or linked-issue discussion. Model pools and gateway routing may send context to more than one endpoint; approve every destination that could receive it. Drafts, run history and review artifacts are stored locally. Turning off auto-post controls GitHub writes, not model requests.

**Where the keys go:** The API key itself is stored in the OS credential store or supplied through an environment variable; `config.json` carries the reference, not the secret. The key authenticates model requests to the selected endpoint. GitHub credentials are separate and authenticate GitHub reads and authorized writes. The service must receive any environment variables you rely on; a GUI launcher or an already running service may have a different environment from your terminal.

## Review and publish a PR

1. In **Settings → GitHub**, sign in or import an existing `gh` login. Use an account with access to the PR and permission to post if you plan to publish. A dedicated Margo login leaves your default `gh` account unchanged.
2. In **PR reviews → Review a PR**, paste a GitHub PR URL or `owner/repo#123`, or enter the repository and number separately. Check the target before starting. The repository can be outside your watch scope.
3. Select a running PR under **Active** (or filter by **Reviewing**). Expand **Review focus** to see questions and paths. Use **View stream** to switch workers, filter steps or copy output. Scroll up to pause following. The service normally retains up to 32 finished workers for 90 seconds. Later, use **Runs** or open a draft to inspect findings, directions and the design assessment. Unverified `investigate` entries stay local. Publishable findings below the inline threshold appear in the summary.
4. Preview the outgoing review. Omit any finding you do not want to publish, verify the target and account, and confirm posting to GitHub. To keep the draft off GitHub, leave it open or choose **More → Discard draft**. If publication was interrupted and its outcome is unknown, reconcile it instead of publishing again.

## Set up automatic reviews

On a PR, **More → Effective settings** shows where each value comes from. **Try a time limit** compares a one-off retry, repository defaults and matching rules. A one-off change opens the retry form and still requires confirmation. The background job deadline still applies. **Usage → Breakdown** identifies repeated reviews, failure streaks and missing reports.

Start with one repository and local drafts. In **Repositories**, include that repository in the watch scope and check the review rules that determine which PRs are eligible. On a fresh configuration the default rule selects PRs authored by your connected account. Pick a matching PR for your first watch run, and check the effective auto-post policy before including the repository. Keep the background service running to discover and review eligible PRs. Monitor initial results in **Review** and **Runs**; use **Usage** to check model consumption.

| How the review starts | What happens when it finishes |
| --- | --- |
| `margo pr --queue` | Watched PRs follow the configured automatic posting rules. Use `--draft-only` to keep the result local. |
| Tray or foreground `margo pr` | Drafts stay local until explicitly posted. |
| Background watch, auto-post off for that PR | The service can run the review and save a local draft. |
| Background watch, auto-post on for that PR | Eligible reviews post automatically if the account can publish. Upstream failures, including a stalled model stream (`StreamIdle`), fail the attempt without a draft. If active review time runs out after some directions finish, Margo may keep an incomplete draft locally. |

Enable auto-post only after confirming the scope and publishing identity. Where applicable, a matching rule's `auto_post` overrides the repository setting (`repos[].auto_post`), which overrides the global default (`watch.auto_post`). To stay draft-only, check all three levels. `margo config explain` can show effective settings and their sources. Targeted replies triggered by `/margo recheck` have separate eligibility checks; see the [advanced reference](reference.md#inline-recheck-commands-and-requirement-discussions).

## CLI for agents and scripts

Build the CLI from the same checkout as the tray. On Windows (PowerShell), run `go build -o margo.exe ./cmd/margo`, then invoke `./margo.exe` or put it on `PATH`. On macOS/Linux, run `go build -o margo ./cmd/margo`, then invoke `./margo` or put it on `PATH`. The examples below assume `margo` is on `PATH`.

Use `margo --help` for the command list, `margo help <command> [<subcommand>]` for task-specific help (for example `margo help drafts preview`), or `margo <command> --help` (for example `margo pr --help`). Pass `--json` where supported. Parse the command's JSON on stdout, check the exit code and capture stderr for diagnostics. Treat JSON shapes as command-specific; some errors only produce diagnostics on stderr. Avoid parsing human-readable tables, progress output, or suggested command strings.

`MARGO_UI_LANG` selects CLI help in `en` (default), `zh`, or `ja`, independently of the desktop and review report language. Command names, flags, and JSON field names stay the same.

**PowerShell**

```powershell
$env:MARGO_UI_LANG = 'zh'
margo help drafts preview
```

**POSIX**

```sh
MARGO_UI_LANG=ja margo help drafts preview
```

### Configure and check the model

Use `--key-env` to refer to a variable already supplied by your shell or secret manager. Alternatively, pipe the value into `--key-stdin` to save it in the OS credential store. These are alternatives; add the provider once. Replace the example model with an ID available on your account.

```sh
margo providers add --preset deepseek --key-env DEEPSEEK_API_KEY --model deepseek-chat
margo providers list --json
margo config validate --json
margo doctor --quick
```

To use the credential store instead, pipe the key as follows:

```powershell
$env:DEEPSEEK_API_KEY | margo providers add --preset deepseek --key-stdin --model deepseek-chat
```

```sh
printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin --model deepseek-chat
```

For a custom endpoint, use `margo providers add gateway --url https://gateway.example.com/v1 --protocol openai-chat --key-env GATEWAY_KEY`, then select a model with `margo models --set gateway/MODEL_ID`. Omit `--protocol` for auto selection. For GitHub, use `margo github login --web` or `margo github import` (requires `gh`), then verify with `margo github status --json`. For unattended runs with no dedicated account selected, Margo also checks `GH_TOKEN`, then `GITHUB_TOKEN`, then `gh auth token`.

### Review local changes or a GitHub PR

Run local diff reviews from the repository you want to review. Replace `main` with your base branch. The first command compares the working tree (staged, unstaged, and untracked files) with `HEAD`. The next two use the merge base with the chosen branch; the last limits the review to committed changes. Local diff reviews print results and do not create a GitHub draft.

```sh
margo review --json
margo review --base main --json
margo review --base main --head HEAD --json
```

For a manual PR review, `margo pr 'owner/repo#123' --json` waits for the attempt. For a queue-based workflow, run the commands below. Substitute the returned `request_id` for `REQUEST_ID`, then the completed attempt's `draft_id` for `DRAFT_ID`. A successful attempt can have no draft (for example, a no-op incremental review). `jobs wait` exit code `4` means the wait expired, not that the job stopped; inspect or wait on the same ID rather than enqueueing again.

```sh
margo pr 'owner/repo#123' --queue --draft-only --json
margo jobs wait REQUEST_ID --timeout 20m --json
margo drafts preview DRAFT_ID --json
```

The preview JSON includes the target (`owner`, `repo`, `number`, `head_sha`), the review `body`, and `comments`. Preview is read-only. Run `margo post DRAFT_ID` to preview and confirm interactively. For an explicitly authorized noninteractive write, use `margo post DRAFT_ID --yes --json`; keep any `--drop` exclusions consistent between preview and post. `margo discard DRAFT_ID` discards a local draft. For an interrupted publish with a pending intent, use `margo post DRAFT_ID --reconcile --json` to check the original outcome without posting another review.

For automation setup or diagnosis, `margo repos set owner/repo --watch include --auto-post false` adds the repository to watch scope and disables auto-post at the repository level; check for matching rule overrides. Use `margo config explain --repo owner/repo --author octocat --role MEMBER --json` with the actual PR author and role, and `margo serve status` for service health.

## Troubleshoot

- **The tray is hidden or offline.** Open Margo from the tray menu. If the service cannot start, run `margo serve status` to check the running build and locate the service log. Build the tray and CLI at the same revision. For an upgrade, stop both the tray and the service and back up state before replacing binaries.
- **The provider check fails.** Verify the base URL, protocol and model ID. Check that the service sees the key and that the model supports tool calls. Use `margo doctor --quick` for connectivity or `margo doctor` for the fuller probe. Use `margo config path` to locate settings and `margo config validate` to check them.
- **A PR has no result.** Open the attempt in **Runs** (or `margo jobs REQUEST_ID --json`). Check GitHub access and, for automatic work, watch scope, matching rules, CI gates, and budgets. For an incomplete attempt, inspect the coverage and failure details before deciding whether to retry or publish.
- **Posting may already have happened.** Reconcile the existing publication from the draft instead of sending a second review.

See the [advanced reference](reference.md) for model pools, routing, limits, checkpoints, and filesystem backends.
