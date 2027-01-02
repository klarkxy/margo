# Margo user guide

[Getting started](../README.md) · [Advanced reference](reference.md) · [简体中文](guide.zh-CN.md) · [日本語](guide.ja.md)

- [Connect a model](#connect-a-model)
- [Review and publish a PR](#review-and-publish-a-pr)
- [Set up automatic reviews](#set-up-automatic-reviews)
- [CLI for agents and scripts](#cli-for-agents-and-scripts)
- [Troubleshoot](#troubleshoot)

## Connect a model

Install `margo` and `margo-tray` together. Run `margo gui` to open the window. The tray connects to a running service or starts one. Closing the window hides it. The first quit option stops a service started by this tray and leaves an independently started service running. Choose the other option to override this behavior. `margo serve stop` preserves queued requests and compatible checkpoints. An unfinished model call may repeat on the next start.

Local API 4 requires upgrading the `margo serve` daemon and `margo-tray` together using the same build. When upgrading from an earlier API, let active reviews finish, quit the tray, stop the service with `margo serve stop` and back up the state directory. Replace both executables, run `margo gui` and verify the running build with `margo serve status`. Older clients can lose owner and auto-review settings when saving.

Select **Settings** in the sidebar to open **Global settings**. Search for a field or expand several rows to compare their values.

Manage providers and pools under **Global settings → Models and providers**. To change one model’s concurrency, context window or output limit, open **Global settings → Models and providers → Per-model settings**. Choose the model or pool used by default under **Default model**.

1. Expand **Global settings → Models and providers** and select **Add provider**. Enter the provider details, including the variable name if you use an environment variable for the key. Choose **Done**.
2. To store a key in the OS credential store, wait for the provider settings to take effect, then select **API key** on its row and confirm separately. Choose **More → Test provider**, then select a tool-capable model under **Default model**.
3. Choose the display language in **General** and the review language in **Default review**.

Press Enter or leave an ordinary text field to apply it. Switches and selections apply immediately. For providers, pools and rules, confirm the dialog with **Done** or **Add**. Credentials require separate confirmation in their own forms.

Open **Assistant** from the sidebar. It has its own page, and the former drawer and in-page shortcuts have been removed. Check the context, describe your goal and choose **Send**. The assistant previews changes based on your current edits. Choose **Dismiss proposal** to leave settings alone or **Apply changes** to run the same checks and automatic updates as a direct edit. The selected model can receive the conversation and tool results, including pending settings. Keep credentials out of chat.

| Built-in preset | Base URL | Protocol |
| --- | --- | --- |
| `openai` | `https://api.openai.com/v1` | `openai-responses` |
| `anthropic` | `https://api.anthropic.com` | `anthropic` |
| `deepseek` | `https://api.deepseek.com/v1` | `openai-chat` |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta/openai` | `openai-chat` |

For another provider or gateway, such as OpenRouter, use a custom base URL and select its protocol. Remote endpoints require HTTPS; HTTP is allowed for loopback. Check where any custom gateway forwards requests.

**Where your data goes:** The tray talks to the service over a local API. Margo reads Git data locally; for PRs it also reads from GitHub using the active GitHub account, which needs access to the repository. Margo sends review prompts and the context needed for inference to the selected model endpoint. That can include diff content, source excerpts from read-only tool calls, repository instructions, the opening of the root README from the Git base (up to 4 KiB), and PR or linked-issue discussion. Model pools and gateway routing may send context to more than one endpoint; approve every destination that could receive it. Drafts, run history and review artifacts are stored locally. Turning off auto-post controls GitHub writes, not model requests.

**Where the keys go:** The API key itself is stored in the OS credential store or supplied through an environment variable; `config.json` carries the reference, not the secret. The key authenticates model requests to the selected endpoint. GitHub credentials are separate and authenticate GitHub reads and authorized writes. The service must receive any environment variables you rely on; a GUI launcher or an already running service may have a different environment from your terminal.

## Review and publish a PR

1. In **Settings**, expand **GitHub connection** and sign in or import an existing `gh` login. Use an account with access to the PR and permission to post if you plan to publish. A dedicated Margo login leaves your default `gh` account unchanged.
2. In **PR reviews → Review a PR**, paste a GitHub PR URL or `owner/repo#123`, or enter the repository and number separately. Check the target before starting. The repository can be outside your watch scope.
3. Select a running PR under **Active**. **Live progress** lists current tasks first, followed by queued and completed tasks. Expand a row with an arrow to see the review focus, questions, files and reported usage. When available, choose **View stream** to switch workers, filter steps or copy output. Scroll up to pause following. The service normally retains up to 32 finished workers for 90 seconds. Later, use **Runs** or open a draft to inspect findings, directions and the design assessment. Unverified `investigate` entries stay local. Publishable findings below the inline threshold appear in the summary.
4. Preview the outgoing review. Omit any finding you do not want to publish, verify the target and account, and confirm posting to GitHub. To keep the draft off GitHub, leave it open or choose **Discard draft**. If publication was interrupted and its outcome is unknown, reconcile it instead of publishing again.

## Set up automatic reviews

Start with one repository. Check that reviews will stay local before enabling monitoring.

1. In **Review rules → Rules**, check **Default review scope** and the ordered rules. New configurations select PRs by the connected account. Use **Review rules → PR authors** for an author’s model and reasoning effort across repositories. Check **Global settings → Publishing** and any exceptions. In **Review rules → Test rules**, enter a PR URL or a repository and author to preview the decision before monitoring.
2. In **Repositories → Add monitoring**, enter a user or organization for discovery, or `owner/repo` to watch one repository. Select an owner to edit defaults for its current and future repositories. Select a repository to override a field or restore inheritance. Explicit exclusions override discovery.
3. Keep the service running. Use **Repositories** to check actual watch status, choose **Scan now** or adjust per-repository review overrides. Check **PR reviews** and **Runs** for results. **Usage → Breakdown** shows repeated reviews, failure streaks and missing reports.

For example, suppose `@reviewer` opens a PR in `acme/app`. The owner is `acme`. Its model takes priority over the author’s model. A model set for `acme/app` wins over the owner’s, a matching model rule wins over the repository’s, and a one-run override wins over all of them. Unspecified fields fall back independently to global defaults.

For automatic review, the first explicit review or skip decision wins. Otherwise Margo checks the repository’s **Auto-review**, then the owner’s, then **Default review scope**. Open **Effective settings** on a PR to see the sources. **Review rules → Test rules** previews the selected case without changing settings, starting a review or publishing.

After a timeout, choose **Try a time limit**. Select a scope, enter a duration such as `15m` and choose **Preview**.

- For **Repository default** or **Matching rule**, choose **Apply changes** to update the setting for future reviews. The same checks apply as for direct edits. A rule can override the repository limit. Applying a change does not start a retry.
- For **This retry only**, select **Review retry options**, check the target and click **Start review**. The retry uses the applied settings with a temporary time limit. The job deadline still applies. The draft stays local with no automatic posting.

| How the review starts | What happens when it finishes |
| --- | --- |
| `margo pr --queue` | Watched PRs follow the configured automatic posting rules. Use `--draft-only` to keep the result local. |
| Tray or foreground `margo pr` | Drafts stay local until explicitly posted. |
| Background watch, auto-post off for that PR | The service can run the review and save a local draft. |
| Background watch, auto-post on for that PR | Eligible reviews post automatically if the account can publish. Upstream failures, including a stalled model stream (`StreamIdle`), fail the attempt without a draft. If active review time runs out after some directions finish, Margo may keep an incomplete draft locally. |

**Global settings → Publishing** changes only `watch.auto_post`. For a given PR, Margo checks `routes[].auto_post`, `repos[].auto_post`, `owners[].auto_post`, then `watch.auto_post`. An explicit opt-in can still publish when the global default is off. Choose **Stop all now** to turn off the default and clear all opt-ins. Any change that could expand automatic posting requires a verified GitHub identity and your confirmation of the scope. `margo config explain` can show effective settings and their sources. Targeted replies triggered by `/margo recheck` have separate eligibility checks. See the [advanced reference](reference.md#inline-recheck-commands-and-requirement-discussions).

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
- **Settings did not apply.** Validation errors, an offline service or a version conflict leave your input intact. Correct the field or choose **Retry** once the service is ready. If settings changed elsewhere, note the edits you want to keep before choosing **Discard** to load the latest version. Then reapply those edits.
- **A PR has no result.** Open the attempt in **Runs** (or `margo jobs REQUEST_ID --json`). Check GitHub access and, for automatic work, watch scope, matching rules, CI gates, and budgets. For an incomplete attempt, inspect the coverage and failure details before deciding whether to retry or publish.
- **Posting may already have happened.** Reconcile the existing publication from the draft instead of sending a second review.

See the [advanced reference](reference.md) for model pools, routing, limits, checkpoints, and filesystem backends.
