# Desktop PR workbench

Build the tray and service from the same checkout. The tray can start the
service if it is offline. A running service stays on its original build
until restarted. Check **Settings → About** and `margo serve status` when
a newly installed control is unavailable. The tray can read PR history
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

1. Connect a GitHub account and configure a provider and default model.
   Skipped steps are available again through **Settings → About**.
2. Save the provider before setting a key or fetching its models. Use
   **More** on the provider row for testing, editing, changing an existing
   key or removing the provider. A missing key has a direct action. The OS
   credential store holds keys. A provider test sends requests and can
   incur charges. You can type a model ID when a provider does not list
   its models. Use `provider/model` for a provider or `@name` for a pool.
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
   considering another submission. **More → Discard draft** requires
   confirmation. **Open on GitHub** is also available under **More**.

## Follow a review

Select **Active** and a running PR. **Directions and workers** shows the plan,
including pending directions and work reused from checkpoints. Expand
**Review focus** for the questions and relevant paths. Progress counts
completed and reused directions from the review engine. A finished
worker can disappear from the recent list while its direction remains.

Choose **View stream** beside a worker and use the picker to switch workers
in the same attempt. **Steps only** hides model text. Scroll up to pause
following and choose **Jump to bottom** to resume. **Copy transcript**
copies the displayed mode. Reported input cache rates use all input tokens
for the selected worker or turn, including new input and cache writes.

Replay uses the service's in-memory buffer of up to 250 events or about
64 KiB per worker. The service normally retains up to 32 finished workers
for 90 seconds. Closing the stream or hiding the window unsubscribes without
canceling a review. After expiry, the timeline and draft remain available.
New review drafts list planned directions separately from the design assessment.

## Edit safely

**Settings → Overview** summarizes the working draft. Choose a PR to
check the model, review decision, time limit and publication policy before
saving. **More → Effective settings** opens the same preview from a PR. Expand
the sources to see which rule supplied each value. A model override and
a review decision can come from different rules. Up to three PRs illustrate
the change. They do not enumerate every affected repository. The preview
uses current facts, so it cannot establish which settings a past run used.

For a timeout, compare **This retry only**, **Repository default** and the
rule supplying the time limit, when one applies. A repository change can
leave this particular PR unchanged. One-off overrides use saved settings
and open the existing retry form. Check the target and select **Start**
to run it. The job deadline may end the attempt sooner. Persistent edits
remain in the settings draft. Neither previewing nor saving starts a retry.

## Ask from the current page

Open the assistant beside a PR, finding, run, repository, settings section
or usage window. Check the pinned target and edit the question before
selecting **Send**. Opening a panel or choosing a suggestion does not
contact a model. **Full chat** shows the same conversation, including other
targets. The selected model can receive conversation history, identifiers
and tool results, including settings from the unsaved draft. Keep credentials
in the account and provider forms.

Each assistant turn can combine several edits into one proposal. Select
**Add to settings draft** to keep editing, or **Dismiss proposal**. Review
the diff with **Preview changes**. A new local edit or saved revision
prevents a stale proposal from replacing it. Unaccepted proposals expire
when the service restarts. The conversation can retain tool results and
the proposed changes. Queue suggestions open native controls. Publication,
discarding a review and accepting an invitation require a separate approval.
Services without desktop drafts require an update before sending.

The service configuration has one unsaved draft across pages. **Done** in an
editor updates this draft. **Save** sends the revision it was based on. A
conflicting change leaves local edits intact. To use the newer revision,
discard the local edits and apply the desired changes again.

**Repositories** supports owner discovery, per-repository overrides,
ordered rules and author settings. `watch.include_forks` defaults to false.
Explicit repository exclusions take precedence over owner discovery.
**Test rules** evaluates the draft against a known PR URL or a repository
and author. Unknown reviewer or role facts stay unknown. **Preview impact**
uses the service inventory and flags partial discovery.

Changes that can expand automatic publication show the account and known
scope before saving. **Stop all now** disables global, rule and repository
opt-ins using the saved revision, preserving unrelated draft edits. A failed
stop leaves the saved state visible. Credentials, GitHub account changes and
local display preferences take effect independently of the draft.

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
PR detail, rules, setup, model dialogs and the shared save bar.
