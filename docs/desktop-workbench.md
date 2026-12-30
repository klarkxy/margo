# Desktop PR workbench

Build the tray and service from the same checkout. The tray can start the
service if it is offline. A running service stays on its original build
until restarted. If a new control is missing, expand **About** in **Settings**
and check `margo serve status`. The tray can read PR history
from the previous service. A warning appears when the service lacks
workbench support. Update it to enable guarded publication, rule testing,
follow-up and fork controls, and full trend data.

## Window and service

Place `margo-tray` beside `margo`. Run `margo gui` to open the window or bring
the existing one forward. The tray connects to the current local service,
starting one only when necessary. Closing the window hides it in the tray.

The first quit option stops the service if this tray started it. For a
service started separately, the first option leaves it running. You can
choose the other action explicitly. Stopping a shared service disconnects
other clients. A confirmation shows active and queued work. Pausing polling
only prevents discovery of new work.

Use `margo serve stop` to stop the local service without starting a
replacement. The service waits for writes, preserves queued requests and
marks interrupted work for recovery. A later start can reuse compatible
checkpoints. Incomplete model calls may repeat. A stop leaves the running
tray offline until you start or reconnect the service.

## Start a review

1. The setup wizard uses the same GitHub and model editors as **Settings**.
   In **Settings**, expand **GitHub connection** to sign in or **Default model**
   to configure a provider. To reopen the wizard, expand **About** and
   choose **Setup**.
2. Choose **Add provider**. Enter the provider details, including the API key
   variable if you use one, then choose **Done**. Once the provider is
   applied, you can set a key in its credential dialog or fetch models.
   **More** offers testing, editing, changing an existing key and removal.
   A provider test sends requests and can incur charges. You can type a
   model ID if the provider does not list its models. Use `provider/model`
   for a provider or `@name` for a pool.
3. Open **PR reviews → Review a PR**. Paste a GitHub PR URL or
   `owner/repo#123`, or enter the repository and number separately.
   Requests initiated here produce a local draft. The inbox
   groups pending decisions by PR. The footer summarizes automatic work.
   A complete initial scan opens this inbox. With no pending PR decisions,
   it shows the latest completed reviews. A partial scan keeps available
   rows visible and labels their data as stale.
   **Active** includes scheduled budget checks and verification retries.
   An indefinite hold or an access problem still needs attention. Select
   a waiting state to filter ready work, CI waits, failed CI, verification
   or other waits. **All** adds history in pages. The states
   under the search box narrow the chosen view. Choose one again to clear it.
4. Select a PR to see its current revision, findings and timeline. Expand
   an attempt to inspect its failure or open its log directory. An older
   review is read-only. A single retry creates a local draft. The batch retry
   dialog previews failures matching the current filter and search. Uncheck
   rows to exclude them. Batch retries use watch rules, including automatic
   publication when enabled.
5. Choose which findings to include and inspect the rendered publication,
   account and inline comments. Publishing requires a separate click.
   If a previous write is uncertain, use **Check publication** before
   considering another submission. **Discard draft** requires
   confirmation. Select **Open on GitHub** to view the PR in your browser.

## Follow a review

Select a running PR under **Active**. **Live progress** lists current tasks
first, followed by queued and completed work. More than three waiting tasks
are grouped under **Queued**. Expand **Completed** to see finished tasks
and directions reused from checkpoints.

Select a row with an arrow to see the review focus, questions, relevant
files and reported token usage when available. A planned direction can
remain visible after its worker's stream expires. If the worker is still
available, choose **View stream** in the expanded row. Use the picker to
switch workers in the same attempt. **Steps only** hides model text.
Scroll up to pause following and choose **Jump to bottom** to resume.
**Copy transcript** copies the displayed mode. Reported input cache rates
use all input tokens for the selected worker or turn, including new input
and cache writes.

Replay uses the service's in-memory buffer of up to 250 events or about
64 KiB per worker. The service normally retains up to 32 finished workers
for 90 seconds. Closing the stream or hiding the window unsubscribes without
canceling a review. After expiry, the timeline and draft remain available.
New review drafts list planned directions separately from the design assessment.

## Edit safely

In **Settings**, expand several rows at once. Search by label or a setting
such as `watch.auto_post` to open matching fields in place. Shortcuts open
the same editors. Row summaries update as you type, even before the
service accepts a change.

| Row | What to change |
| --- | --- |
| **Watch scope** | Users and organizations to scan, whether to include forks, and each repository's monitoring mode. |
| **Which PRs** | Ordered review rules and author overrides. |
| **Default model** | Providers, pools, per-model settings and the default model. |
| **Default review** | Review intensity, language, time limit and change size limit. |
| **When to start** | Polling, delay after a push, parallel reviews and CI checks. |
| **Publishing** | Default automatic posting, minimum inline severity and labels. |
| **Review limits** | Hourly and daily review limits and the daily token budget. |

Other rows cover **GitHub connection**, **General**, **File system**,
**Advanced** and **About**. Expand **File system** to choose between the
`local`, `git-tree` and `layerfs` review backends (LayerFS options appear
when `layerfs` is selected and remain visible while any LayerFS option is
configured so existing overrides can be reviewed or cleared), or expand
**Advanced** to adjust worker concurrency, turn reminders or the background
job deadline.

- Press Enter or leave an ordinary text field to apply it. Switches and
  selections apply immediately.
- In a dialog, finish editing a provider, model pool or rule with **Done**.
  Use **Add** when offered to confirm a new entry. Confirm credentials
  separately in the account or API key form.
- If validation fails, correct the retained input. If the service is
  offline, reconnect and choose **Retry**. A version conflict keeps local
  input and protects the newer settings. Note the edits you want to keep
  before choosing **Discard** to load the latest version, then reapply them.

## Choose what to watch and publish

In **Watch scope**, choose users and organizations for discovery. Forks
are excluded unless you enable `watch.include_forks`. For one repository,
select or enter `owner/repo`. Selecting a name alone leaves monitoring
unchanged. Choose **Follow discovery**, **Always watch** or **Excluded**.
Explicit exclusions take precedence over discovery.

Edit rules and author settings in **Which PRs**. **Preview impact** checks
the service inventory and flags incomplete discovery. Use **Repositories**
to check actual watch status, run **Scan now** or edit review overrides.
**Edit watch scope** and the repository's monitoring mode open **Watch scope**
in **Settings**. **Rules and people** opens **Which PRs**.

The **Publishing** switch changes only the global default. An explicit
rule setting takes precedence over a repository setting, which takes
precedence over the default. Turning off the default leaves those exceptions
in effect. **Stop all now** turns off the default and clears all rule and
repository opt-ins while preserving other edits. A failed stop leaves the
previous settings in effect. Any change that could expand automatic posting
requires a verified GitHub identity. Check the account, known scope and any
gaps in discovery before confirming.

## Preview a rule or time limit

Use **Repositories → Test rules** to test a known PR URL or a repository
and author. Missing reviewer and role information stays unknown. When
there are known PRs, **Settings** also offers **Try a PR**. Choose one and
select **Preview**. On a PR, choose **Effective settings**.

Expand **Settings and sources** to check the review decision, model, time
limit and publication policy. Different rules can supply different values.
The preview uses current local facts for up to three example PRs. It
cannot reconstruct a past run or list every affected repository. Previewing
alone changes no settings, starts no review and posts nothing to GitHub.

After a timeout, choose **Try a time limit**. Select a scope, enter a
duration such as `15m` and choose **Preview** to check the effect.

- **Repository default** and **Matching rule** change future reviews only
  after you select **Apply changes**. A rule can override the repository
  limit. Applying a change uses the same checks as a direct edit and
  does not start a retry.
- **This retry only** uses the applied settings with a one-time limit.
  Choose **Review retry options**, check the target, then select **Start review**.
  The job deadline still applies. The retry keeps its draft local and
  never posts automatically.

## Ask from the current page

For general PR questions, open **Assistant** from the sidebar. You can also open the assistant beside a finding, run, repository, settings section
or usage window. Check the pinned target and edit the question before
selecting **Send**. Opening a panel or choosing a suggestion does not
contact a model. **Full chat** shows the same conversation, including other
targets. The selected model can receive conversation history, identifiers
and tool results, including any pending settings. Keep credentials in the
account and provider forms.

A turn can propose several edits. Inspect the changes in the proposal.
**Dismiss proposal** leaves settings untouched. Only **Apply changes** sends
the proposed edits through the same validation and automatic application
process as a direct edit, including the identity and scope check for
expanded automatic posting. A newer edit or revision blocks a stale
proposal. Request a fresh proposal if that happens.

Unaccepted proposals expire when the service restarts. The conversation
can retain tool results and proposed changes. Queue suggestions open
native controls. Publication, discarding a review and accepting an
invitation require separate approval. Services without desktop draft
support require an update before sending.

## Inspect usage

**Usage** computes token and review trends over the selected range. Tooltips
show individual buckets. The review count and success rate cover completed
and failed attempts. Token totals include all reported usage. A repository
row opens the corresponding PRs.

**Breakdown** shows reported usage, timeouts and up to five revisions
reviewed more than once in the selected period. Each row totals all finished
attempts on that revision for one reviewer, including the first. Repetition
can be intentional. At least three consecutive failures among completed
reviews on a model trigger a notice. A later success clears that streak.
For 7- and 30-day windows, a comparison needs a complete day and at least
three prior consecutive days with reported activity. Missing usage prevents
the comparison. These observations require no background model calls.

## Local API

| Request | Result |
| --- | --- |
| `GET /api/pulls?view=workbench` | The usual pull rows with a nested `review` object for state, attention, reason and draft ID. The GitHub state is unchanged. |
| `GET /api/pulls/{owner}/{repo}/{number}/timeline` | Current request and scheduled wait on the first page, plus attempts and publication records. Pass the returned `before` cursor for earlier attempts. |
| `GET /api/status` | Reports daemon readiness, health, watch limits, active counts and the `workbench` capability for the tray. |
| `GET /api/live` | Running PRs with planned directions, active workers and recent workers, linked by attempt ID. |
| `GET /api/live/workers/{id}/stream` | Replays the retained events and streams live updates over SSE until the worker finishes. |
| `POST /api/serve/stop` | When `can_stop` is true, send the current `handoff_id` from status. An accepted request drains the identified service. |
| `GET /api/alerts` | Service problems also included in `GET /api/status`. The tray adds local conditions such as an unavailable service. |
| `POST /api/rules/test` | Accepts `config`, `ref` and optional `author`. Returns effective values with their sources. No GitHub request or configuration write. |
| `POST /api/rules/compare` | With `rule_previews`, compare `before` and `after` against up to eight examples on one inventory snapshot. Optional `once_timeout` affects the first example only. |
| `POST /api/assistant/compose` | With `assistant_drafts`, send a turn with optional focus, revision and draft. Configuration tools produce a proposal. The separate legacy `messages` endpoint still applies low-risk writes directly. |
| `POST /api/assistant/proposal` | Resolve a proposal ID. Accepting requires a matching draft and revision and returns an unsaved candidate. |
| `GET /api/metrics` | Includes the bounded `trend` series computed from the same window as the summary. |

## Verify

Run `go test ./internal/tray ./cmd/margo-tray ./internal/api ./internal/watch`.
The desktop tests drive the native widget tree with an in-memory client.
API tests run against a loopback fixture. They require no GitHub credentials.

For visual review, set `MARGO_SHOTS` and `MARGO_WORKBENCH_SHOTS` to a
temporary directory and run
`go test ./internal/tray -run 'TestShots|TestWorkbenchShots' -count=1`.
Inspect light and dark screenshots at 1180 × 760 and 800 × 560, including
expanded task rows, settings search, setup, model dialogs and recovery
controls for edits that could not be applied.
