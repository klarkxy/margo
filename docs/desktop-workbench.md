# Desktop PR workbench

Build the tray and service from the same checkout. The tray can start the
service if it is offline. A running service stays on its original build
until restarted. Check **Settings → About** and `margo serve status` when
a newly installed control is unavailable. The tray can read PR history
from the previous service. A warning appears when the service lacks
workbench support. Update it to enable guarded publication, rule testing,
follow-up and fork controls, and full trend data.

## Start a review

1. Open Margo from the tray. Connect a GitHub account, add a provider and
   choose a model, then select the accounts or individual repositories to
   monitor. Skipped steps are available again through **Settings → About**.
2. Save the provider before setting a key or fetching its models. The OS
   credential store holds keys. A provider test sends requests and can
   incur charges. You can type a model ID when a provider does not list
   its models. Use `provider/model` for a provider or `@name` for a pool.
3. Open **PRs**. Use **+** to request a review of a named repository and
   PR number. Requests initiated here produce a local draft. The inbox
   groups pending decisions by PR. **Active** shows reviews in progress,
   including queued and CI waits. **All** adds history in pages.
4. Select a PR to see its current revision, findings and timeline. Expand
   an attempt to inspect its failure or open its log directory. An older
   review is read-only. A single retry creates a local draft. The batch retry
   dialog previews failures matching the current filter and search. Uncheck
   rows to exclude them. Batch retries use watch rules, including automatic
   publication when enabled.
5. Choose which findings to include and inspect the rendered publication,
   account and inline comments. Publishing requires a separate click.
   If a previous write is uncertain, use **Check publication** before
   considering another submission. Discarding a draft requires confirmation.

## Edit safely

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

## Local API

| Request | Result |
| --- | --- |
| `GET /api/pulls?view=workbench` | The usual pull rows with a nested `review` object for state, attention, reason and draft ID. The GitHub state is unchanged. |
| `GET /api/pulls/{owner}/{repo}/{number}/timeline` | Current request and scheduled wait on the first page, plus attempts and publication records. Pass the returned `before` cursor for earlier attempts. |
| `GET /api/status` | The `workbench` capability and `direction_limits` for each intensity let the tray display limits from the running engine. |
| `GET /api/alerts` | Service problems also included in `GET /api/status`. The tray adds local conditions such as an unavailable service. |
| `POST /api/rules/test` | Accepts `config`, `ref` and optional `author`. Returns effective values with their sources. No GitHub request or configuration write. |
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
