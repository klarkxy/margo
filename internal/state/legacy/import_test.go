package legacy

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/state/legacy/legacytest"
	"github.com/klarkxy/margo/internal/store"
)

var base = time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)

func ms(t time.Time) int64 {
	return t.UnixMilli()
}

// writableDSN mirrors store.sqliteDSN without journal pragmas; it is used
// only to fill the fixture database.
func writableDSN(path string) string {
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: query.Encode()}
	return u.String()
}

func draftData(t *testing.T, draft store.Draft) string {
	t.Helper()
	if draft.Findings == nil {
		draft.Findings = []finding.Finding{}
	}
	if draft.RetryDrops == nil {
		draft.RetryDrops = []string{}
	}
	data, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func execRaw(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// buildFixtureDB creates an empty schema-13 database from the frozen DDL
// fixture and fills it with rows covering every importer mapping rule.
func buildFixtureDB(t *testing.T) string {
	t.Helper()
	stateDir := t.TempDir()
	dbPath := filepath.Join(stateDir, "margo.db")
	legacytest.CreateFixtureDB(t, dbPath)
	raw, err := sql.Open("sqlite", writableDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}

	insertDraft := func(id, owner, repo string, number int, status string, posting int, createdAt time.Time, data string) {
		t.Helper()
		execRaw(t, raw, `INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, strings.ToLower(owner), strings.ToLower(repo), number, "aaaaaaa1", status, posting, ms(createdAt), data)
	}

	d1 := store.Draft{ID: "testrepo-1-aaaaaaa-1", Owner: "TestOwner", Repo: "TestRepo", Number: 1, Title: "t1", Status: store.DraftOpen, CreatedAt: base}
	insertDraft(d1.ID, d1.Owner, d1.Repo, 1, store.DraftOpen, 1, base, draftData(t, d1))

	d2 := store.Draft{ID: "testrepo-1-aaaaaaa-2", Owner: "TestOwner", Repo: "TestRepo", Number: 1, Title: "t2", Status: store.DraftPosted, CreatedAt: base.Add(time.Hour),
		Posted:        &store.PostRecord{ReviewID: 42, HTMLURL: "https://github.test/x", PostedAt: base.Add(2 * time.Hour)},
		PublishIntent: &store.PublishIntent{ID: "pub-1", Rechecks: []finding.Recheck{}}}
	insertDraft(d2.ID, d2.Owner, d2.Repo, 1, store.DraftPosted, 0, base.Add(time.Hour), draftData(t, d2))

	d3 := store.Draft{ID: "testrepo-2-bbbbbbb-1", Owner: "TestOwner", Repo: "TestRepo", Number: 2, Title: "t3", Status: store.DraftStale, CreatedAt: base.Add(2 * time.Hour)}
	insertDraft(d3.ID, d3.Owner, d3.Repo, 2, store.DraftStale, 0, base.Add(2*time.Hour), draftData(t, d3))

	// The status column disagrees with the data JSON: the column must win.
	d4 := store.Draft{ID: "testrepo-2-bbbbbbb-2", Owner: "TestOwner", Repo: "TestRepo", Number: 2, Title: "t4", Status: store.DraftOpen, CreatedAt: base.Add(3 * time.Hour)}
	insertDraft(d4.ID, d4.Owner, d4.Repo, 2, store.DraftStale, 0, base.Add(3*time.Hour), draftData(t, d4))

	insertFinding := func(repo string, number int, id, status string, commentID int64, postedDraft, head string, updatedAt time.Time, reviewID int64) {
		t.Helper()
		findingJSON, err := json.Marshal(finding.Finding{ID: id, Kind: finding.KindBug, Severity: finding.SeverityHigh, Path: "x.go", StartLine: 1, EndLine: 2, Title: "t", Scenario: "s", Evidence: []finding.Ref{}, Status: "open"})
		if err != nil {
			t.Fatal(err)
		}
		execRaw(t, raw, `INSERT INTO pr_findings(repo, number, finding_id, finding, status, comment_id, posted_draft_id, last_checked_head, updated_at, last_review_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			repo, number, id, string(findingJSON), status, commentID, postedDraft, head, ms(updatedAt), reviewID)
	}
	insertFinding("testowner/testrepo", 1, "f-1", store.PRFindingOpen, 100, "testrepo-1-aaaaaaa-2", "aaaaaaa1", base.Add(4*time.Hour), 7)
	insertFinding("testowner/testrepo", 1, "f-2", store.PRFindingResolved, 101, "", "aaaaaaa1", base.Add(5*time.Hour), 8)
	insertFinding("testowner/testrepo", 2, "f-3", store.PRFindingDismissed, 0, "", "", base.Add(6*time.Hour), 0)

	insertJob := func(id int64, kind, repo string, number int, head, status, stage, errText, model, modelSource, draftID, logDir any, createdAt time.Time, startedAt, finishedAt any, request string) {
		t.Helper()
		execRaw(t, raw, `INSERT INTO jobs(id, kind, repo, number, head_sha, status, stage, error, model, model_source, draft_id, log_dir, created_at, started_at, finished_at, request) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, kind, repo, number, head, status, stage, errText, model, modelSource, draftID, logDir, ms(createdAt), startedAt, finishedAt, request)
	}

	// j1: done watch job with usage, perf, publication and request params.
	insertJob(1, jobKindWatch, "testowner/testrepo", 1, "aaaaaaa1", jobStatusDone, "save", nil, "m1", "config", "testrepo-1-aaaaaaa-2", "/logs/1", base.Add(10*time.Minute), ms(base.Add(11*time.Minute)), ms(base.Add(12*time.Minute)), `{"model":"x","effort":"high"}`)
	execRaw(t, raw, `UPDATE jobs SET publish_status = ?, publish_error = ?, publish_warnings = ? WHERE id = 1`, jobPublishPosted, "", `["w1"]`)
	execRaw(t, raw, `UPDATE jobs SET usage_uncached_input = 100, usage_cache_read = 200, usage_cache_write = 300, usage_output = 400, usage_reasoning = 500, usage_recorded = 1 WHERE id = 1`)
	execRaw(t, raw, `UPDATE jobs SET perf_subprocs = 3, perf_subproc_cpu_ms = 1500, perf_peak_subprocs = 2, perf_tool_calls = 9, perf_tool_ms = 800, perf_samples = 4, perf_sys_cpu_sum = 120.5, perf_sys_cpu_peak = 55.5, perf_margo_cpu_peak = 12.5, perf_recorded = 1 WHERE id = 1`)

	// j2: error job without usage/perf.
	insertJob(2, jobKindQueued, "testowner/testrepo", 2, "bbbbbbb1", jobStatusError, "review", "boom", nil, nil, nil, nil, base.Add(19*time.Minute), ms(base.Add(20*time.Minute)), ms(base.Add(21*time.Minute)), "")
	// j3: discarded watch job.
	insertJob(3, jobKindWatch, "testowner/testrepo", 2, "bbbbbbb1", jobStatusDiscarded, nil, nil, nil, nil, nil, nil, base.Add(29*time.Minute), ms(base.Add(30*time.Minute)), ms(base.Add(31*time.Minute)), "")
	// j4: canceled after starting.
	insertJob(4, jobKindQueued, "testowner/testrepo", 2, "bbbbbbb1", jobStatusCanceled, nil, nil, nil, nil, nil, nil, base.Add(39*time.Minute), ms(base.Add(40*time.Minute)), ms(base.Add(41*time.Minute)), "")
	// j5: canceled before starting.
	insertJob(5, jobKindQueued, "testowner/testrepo", 3, nil, jobStatusCanceled, nil, nil, nil, nil, nil, nil, base.Add(49*time.Minute), nil, ms(base.Add(50*time.Minute)), "")
	// j6: still running at import time.
	insertJob(6, jobKindWatch, "testowner/testrepo", 3, "ccccccc1", jobStatusRunning, "review", nil, nil, nil, nil, nil, base.Add(59*time.Minute), ms(base.Add(60*time.Minute)), nil, "")
	// j7: queued watch job, dropped.
	insertJob(7, jobKindWatch, "testowner/testrepo", 4, "ddddddd1", jobStatusQueued, nil, nil, nil, nil, nil, nil, base.Add(69*time.Minute), nil, nil, "")
	// j8 + j9: two queued manual jobs for the same PR; the newer request wins.
	// The case difference keeps the partial unique index satisfied.
	insertJob(8, jobKindQueued, "testowner/testrepo", 5, nil, jobStatusQueued, nil, nil, nil, nil, nil, nil, base.Add(70*time.Minute), nil, nil, `{"model":"old"}`)
	insertJob(9, jobKindQueued, "TestOwner/testrepo", 5, nil, jobStatusQueued, nil, nil, nil, nil, nil, nil, base.Add(80*time.Minute), nil, nil, `{"model":"new","full":true}`)
	// j10: a direct job.
	insertJob(10, jobKindDirect, "testowner/testrepo", 1, "aaaaaaa1", jobStatusDone, nil, nil, nil, nil, nil, nil, base.Add(89*time.Minute), ms(base.Add(90*time.Minute)), ms(base.Add(91*time.Minute)), "")
	// j11: queued yet started, and finished_at missing on a non-running job.
	insertJob(11, jobKindQueued, "testowner/testrepo", 7, "eeeeeee1", jobStatusQueued, nil, nil, nil, nil, nil, nil, base.Add(99*time.Minute), ms(base.Add(100*time.Minute)), nil, "")
	// j12: never-started direct job in an unexpected state.
	insertJob(12, jobKindDirect, "testowner/testrepo", 8, nil, jobStatusQueued, nil, nil, nil, nil, nil, nil, base.Add(110*time.Minute), nil, nil, "")

	execRaw(t, raw, `INSERT INTO pulls(repo, number, tracked, state) VALUES ('testowner/testrepo', 1, 1, 'open')`)
	execRaw(t, raw, `INSERT INTO pulls(repo, number, state) VALUES ('testowner/testrepo', 2, 'open')`)
	execRaw(t, raw, `INSERT INTO pulls(repo, number, tracked, state) VALUES ('testowner/testrepo', 99, 1, 'open')`)
	execRaw(t, raw, `INSERT INTO etags(repo, cache) VALUES ('testowner/testrepo', '{}')`)
	execRaw(t, raw, `INSERT INTO watch_attempts(job_id, started_at) VALUES (6, ?)`, ms(base.Add(60*time.Minute)))

	execRaw(t, raw, `INSERT INTO service_state(key, value) VALUES ('paused', '1') ON CONFLICT(key) DO UPDATE SET value = excluded.value`)
	snapshot, err := json.Marshal(store.OwnerWatchSnapshot{Private: []string{"testowner/priv"}, UnknownUntil: map[string]time.Time{"x/y": base}})
	if err != nil {
		t.Fatal(err)
	}
	execRaw(t, raw, `INSERT INTO service_state(key, value) VALUES ('owner_watch:testowner', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, string(snapshot))

	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func hashFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func runImportFixture(t *testing.T) (Report, *state.Store, string, time.Time) {
	t.Helper()
	dbPath := buildFixtureDB(t)
	dst, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2024, 1, 15, 15, 0, 0, 0, time.UTC)
	report, err := Import(context.Background(), dbPath, dst, now)
	if err != nil {
		t.Fatal(err)
	}
	return report, dst, dbPath, now
}

func scanAll(t *testing.T, dst *state.Store) []state.AttemptEvent {
	t.Helper()
	var events []state.AttemptEvent
	_, err := dst.ScanAttempts(func(ev state.AttemptEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func TestImportReportCounts(t *testing.T) {
	report, _, _, _ := runImportFixture(t)
	if report.Rows["drafts"] != 4 || report.Rows["pr_findings"] != 3 || report.Rows["jobs"] != 12 {
		t.Errorf("rows = %#v", report.Rows)
	}
	if report.Rows["pulls"] != 3 || report.Rows["etags"] != 1 || report.Rows["watch_attempts"] != 1 {
		t.Errorf("dropped rows = %#v", report.Rows)
	}
	if report.Rows["service_state"] == 0 {
		t.Errorf("service_state rows missing in %#v", report.Rows)
	}
	if report.TrackedMarked != 1 {
		t.Errorf("tracked marked = %d, want 1", report.TrackedMarked)
	}
	if report.JobsStarted != 7 {
		t.Errorf("jobs started = %d, want 7", report.JobsStarted)
	}
	if report.PullsDropped != 3 || report.EtagsDropped != 1 || report.WatchAttemptsDropped != 1 {
		t.Errorf("dropped = %d %d %d", report.PullsDropped, report.EtagsDropped, report.WatchAttemptsDropped)
	}
	wantDrafts := map[string]int{store.DraftOpen: 1, store.DraftPosted: 1, store.DraftStale: 2}
	for status, want := range wantDrafts {
		if report.DraftsImported[status] != want {
			t.Errorf("drafts imported %s = %d, want %d (%#v)", status, report.DraftsImported[status], want, report.DraftsImported)
		}
	}
	if len(report.DraftsImported) != 3 {
		t.Errorf("drafts imported = %#v", report.DraftsImported)
	}
	wantFindings := map[string]int{store.PRFindingOpen: 1, store.PRFindingResolved: 1, store.PRFindingDismissed: 1}
	for status, want := range wantFindings {
		if report.FindingsImported[status] != want {
			t.Errorf("findings imported %s = %d, want %d", status, report.FindingsImported[status], want)
		}
	}
	wantOutcomes := map[string]int{state.OutcomeSucceeded: 2, state.OutcomeFailed: 1, state.OutcomeStopped: 2, state.OutcomeInterrupted: 2}
	for outcome, want := range wantOutcomes {
		if report.AttemptsByOutcome[outcome] != want {
			t.Errorf("outcome %s = %d, want %d (%#v)", outcome, report.AttemptsByOutcome[outcome], want, report.AttemptsByOutcome)
		}
	}
	wantStatuses := map[string]int{jobStatusDone: 2, jobStatusError: 1, jobStatusDiscarded: 1, jobStatusCanceled: 1, jobStatusRunning: 1, jobStatusQueued: 1}
	for status, want := range wantStatuses {
		if report.AttemptsByLegacyStatus[status] != want {
			t.Errorf("legacy status %s = %d, want %d (%#v)", status, report.AttemptsByLegacyStatus[status], want, report.AttemptsByLegacyStatus)
		}
	}
	if report.RequestsImported != 2 {
		t.Errorf("requests imported = %d, want 2", report.RequestsImported)
	}
	if report.QueuedWatchDropped != 1 {
		t.Errorf("queued watch dropped = %d", report.QueuedWatchDropped)
	}
	if report.NeverStartedCanceled != 1 {
		t.Errorf("never started canceled = %d", report.NeverStartedCanceled)
	}
	if report.NotStartedSkipped != 1 {
		t.Errorf("not started skipped = %d", report.NotStartedSkipped)
	}
	if report.PostingClaimsDropped != 1 {
		t.Errorf("posting claims dropped = %d", report.PostingClaimsDropped)
	}
	if report.PRDocsWritten != 4 {
		t.Errorf("PR docs written = %d, want 4", report.PRDocsWritten)
	}
}

func TestImportWarnings(t *testing.T) {
	report, _, _, _ := runImportFixture(t)
	joined := strings.Join(report.Warnings, "\n")
	for _, want := range []string{"testrepo-2-bbbbbbb-2", "status column", "job 11", "no finished_at", "job 12"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q:\n%s", want, joined)
		}
	}
}

func TestImportPRDocs(t *testing.T) {
	_, dst, _, _ := runImportFixture(t)
	key1 := state.NewPRKey("testowner", "testrepo", 1)
	doc, found, err := dst.LoadPR(key1)
	if err != nil || !found {
		t.Fatalf("PR1 found=%v err=%v", found, err)
	}
	if len(doc.Drafts) != 2 {
		t.Fatalf("PR1 drafts = %d", len(doc.Drafts))
	}
	if !doc.Tracked {
		t.Errorf("PR1 tracked bit missing")
	}
	if doc.Drafts[0].ID != "testrepo-1-aaaaaaa-1" || doc.Drafts[1].ID != "testrepo-1-aaaaaaa-2" {
		t.Errorf("draft order = %q, %q", doc.Drafts[0].ID, doc.Drafts[1].ID)
	}
	if doc.Drafts[0].Owner != "TestOwner" || doc.Drafts[0].Repo != "TestRepo" {
		t.Errorf("draft casing changed: %q %q", doc.Drafts[0].Owner, doc.Drafts[0].Repo)
	}
	if doc.Drafts[0].Status != store.DraftOpen || doc.Drafts[1].Status != store.DraftPosted {
		t.Errorf("draft statuses = %q %q", doc.Drafts[0].Status, doc.Drafts[1].Status)
	}
	posted := doc.Drafts[1]
	if posted.PublishIntent == nil || posted.PublishIntent.ID != "pub-1" {
		t.Errorf("publish intent = %#v", posted.PublishIntent)
	}
	if posted.Posted == nil || posted.Posted.ReviewID != 42 {
		t.Errorf("posted record = %#v", posted.Posted)
	}
	if len(doc.Findings) != 2 || doc.Findings[0].Finding.ID != "f-1" || doc.Findings[1].Finding.ID != "f-2" {
		t.Fatalf("findings = %#v", doc.Findings)
	}
	f1 := doc.Findings[0]
	if f1.Status != store.PRFindingOpen || f1.CommentID != 100 || f1.PostedDraftID != "testrepo-1-aaaaaaa-2" || f1.LastCheckedHead != "aaaaaaa1" || f1.LastReviewID != 7 {
		t.Errorf("f1 = %#v", f1)
	}
	if !f1.UpdatedAt.Equal(base.Add(4 * time.Hour)) {
		t.Errorf("f1 updated at = %v, want %v", f1.UpdatedAt, base.Add(4*time.Hour))
	}
	if f1.Finding.Severity != finding.SeverityHigh || f1.Finding.Path != "x.go" {
		t.Errorf("f1 finding = %#v", f1.Finding)
	}

	doc2, found, err := dst.LoadPR(state.NewPRKey("testowner", "testrepo", 2))
	if err != nil || !found {
		t.Fatalf("PR2 found=%v err=%v", found, err)
	}
	if len(doc2.Drafts) != 2 || doc2.Drafts[1].Status != store.DraftStale {
		t.Errorf("PR2 drafts = %#v", doc2.Drafts)
	}
	if len(doc2.Findings) != 1 || doc2.Findings[0].Finding.ID != "f-3" {
		t.Errorf("PR2 findings = %#v", doc2.Findings)
	}

	// The newer of the two queued manual requests wins.
	doc5, found, err := dst.LoadPR(state.NewPRKey("testowner", "testrepo", 5))
	if err != nil || !found {
		t.Fatalf("PR5 found=%v err=%v", found, err)
	}
	if doc5.Request == nil {
		t.Fatal("PR5 request missing")
	}
	if doc5.Request.Via != "legacy" {
		t.Errorf("via = %q", doc5.Request.Via)
	}
	if !doc5.Request.RequestedAt.Equal(base.Add(80 * time.Minute)) {
		t.Errorf("requested at = %v", doc5.Request.RequestedAt)
	}
	if doc5.Request.Params.Model != "new" || !doc5.Request.Params.Full {
		t.Errorf("params = %#v", doc5.Request.Params)
	}

	// A retried manual job (queued + started_at non-NULL) must also import as a pending request.
	doc7, found, err := dst.LoadPR(state.NewPRKey("testowner", "testrepo", 7))
	if err != nil || !found {
		t.Fatalf("PR7 found=%v err=%v", found, err)
	}
	if doc7.Request == nil || doc7.Request.Via != "legacy" || !doc7.Request.RequestedAt.Equal(base.Add(99*time.Minute)) {
		t.Errorf("PR7 request = %#v", doc7.Request)
	}

	// PRs that only ever had jobs get no document.
	if _, found, err := dst.LoadPR(state.NewPRKey("testowner", "testrepo", 3)); err != nil || found {
		t.Errorf("PR3 found=%v err=%v", found, err)
	}
}

func TestImportEvents(t *testing.T) {
	_, dst, _, now := runImportFixture(t)
	events := scanAll(t, dst)
	if len(events) != 15 {
		t.Fatalf("events = %d, want 15", len(events))
	}
	for i := 1; i < len(events); i++ {
		if events[i].At.Before(events[i-1].At) {
			t.Errorf("events not sorted at %d: %v before %v", i, events[i].At, events[i-1].At)
		}
	}
	byID := map[string]map[string]state.AttemptEvent{}
	for _, ev := range events {
		if byID[ev.ID] == nil {
			byID[ev.ID] = map[string]state.AttemptEvent{}
		}
		byID[ev.ID][ev.Ev] = ev
	}
	pair := func(id string) (state.AttemptEvent, state.AttemptEvent) {
		t.Helper()
		parts := byID[id]
		if parts == nil || parts[state.EvStarted].ID == "" || parts[state.EvFinished].ID == "" {
			t.Fatalf("event pair %s incomplete: %#v", id, parts)
		}
		return parts[state.EvStarted], parts[state.EvFinished]
	}

	started1, finished1 := pair("legacy-1")
	if started1.Trigger != "watch" || started1.PR != "testowner/testrepo#1" || started1.Head != "aaaaaaa1" {
		t.Errorf("started1 = %#v", started1)
	}
	if started1.Params == nil || started1.Params.Model != "x" || started1.Params.Effort != "high" {
		t.Errorf("started1 params = %#v", started1.Params)
	}
	if !started1.At.Equal(base.Add(11 * time.Minute)) {
		t.Errorf("started1 at = %v", started1.At)
	}
	if finished1.Outcome != state.OutcomeSucceeded {
		t.Errorf("finished1 outcome = %q", finished1.Outcome)
	}
	if finished1.Usage == nil || finished1.Usage.UncachedInput != 100 || finished1.Usage.CacheRead != 200 || finished1.Usage.CacheWrite != 300 || finished1.Usage.Output != 400 || finished1.Usage.Reasoning != 500 {
		t.Errorf("finished1 usage = %#v", finished1.Usage)
	}
	if finished1.Perf == nil || finished1.Perf.Subprocs != 3 || finished1.Perf.SubprocCPUMs != 1500 || finished1.Perf.ToolCalls != 9 || finished1.Perf.SysCPUPeak != 55.5 || finished1.Perf.Samples != 4 {
		t.Errorf("finished1 perf = %#v", finished1.Perf)
	}
	if finished1.Legacy == nil {
		t.Fatal("finished1 legacy missing")
	}
	legacy1 := finished1.Legacy
	if legacy1.JobID != 1 || legacy1.Kind != jobKindWatch || legacy1.Status != jobStatusDone || legacy1.TimesUnreliable {
		t.Errorf("legacy1 = %#v", legacy1)
	}
	if legacy1.PublishStatus != jobPublishPosted || len(legacy1.PublishWarnings) != 1 || legacy1.PublishWarnings[0] != "w1" {
		t.Errorf("legacy1 publication = %#v", legacy1)
	}
	if !legacy1.CreatedAt.Equal(base.Add(10 * time.Minute)) {
		t.Errorf("legacy1 created at = %v", legacy1.CreatedAt)
	}
	if finished1.Model != "m1" || finished1.ModelSource != "config" || finished1.DraftID != "testrepo-1-aaaaaaa-2" || finished1.LogDir != "/logs/1" || finished1.Stage != "save" {
		t.Errorf("finished1 = %#v", finished1)
	}
	pub1, ok := byID["legacy-1"][state.EvPublished]
	if !ok || pub1.Publish == nil {
		t.Fatalf("legacy-1 missing EvPublished: %#v", byID["legacy-1"])
	}
	if pub1.DraftID != "testrepo-1-aaaaaaa-2" || pub1.Publish.Status != jobPublishPosted || len(pub1.Publish.Warnings) != 1 || pub1.Publish.Warnings[0] != "w1" {
		t.Errorf("pub1 = %#v (publish=%#v)", pub1, pub1.Publish)
	}

	_, finished2 := pair("legacy-2")
	if finished2.Outcome != state.OutcomeFailed || finished2.Error != "boom" || finished2.Stage != "review" {
		t.Errorf("finished2 = %#v", finished2)
	}
	if finished2.Usage != nil || finished2.Perf != nil {
		t.Errorf("unrecorded usage/perf present: %#v %#v", finished2.Usage, finished2.Perf)
	}

	started3, finished3 := pair("legacy-3")
	if finished3.Outcome != state.OutcomeStopped || !finished3.Legacy.TimesUnreliable {
		t.Errorf("finished3 = %#v legacy %#v", finished3, finished3.Legacy)
	}
	if !finished3.At.Equal(started3.At) {
		t.Errorf("discarded job duration not zeroed: started=%v finished=%v", started3.At, finished3.At)
	}

	_, finished4 := pair("legacy-4")
	if finished4.Outcome != state.OutcomeStopped {
		t.Errorf("finished4 outcome = %q", finished4.Outcome)
	}

	_, finished6 := pair("legacy-6")
	if finished6.Outcome != state.OutcomeInterrupted {
		t.Errorf("finished6 outcome = %q", finished6.Outcome)
	}
	if !finished6.At.Equal(now) {
		t.Errorf("running job finish time = %v, want now %v", finished6.At, now)
	}

	started10, _ := pair("legacy-10")
	if started10.Trigger != "manual" {
		t.Errorf("direct job trigger = %q", started10.Trigger)
	}
	if started10.Params != nil {
		t.Errorf("empty request produced params: %#v", started10.Params)
	}

	started11, finished11 := pair("legacy-11")
	if finished11.Outcome != state.OutcomeInterrupted {
		t.Errorf("finished11 outcome = %q", finished11.Outcome)
	}
	if !finished11.At.Equal(started11.At) {
		t.Errorf("missing finished_at did not fall back to started_at: %v vs %v", finished11.At, started11.At)
	}

	// Same-job events must keep started -> finished -> published order even at equal timestamps.
	orderRank := map[string]int{state.EvStarted: 1, state.EvFinished: 2, state.EvPublished: 3}
	lastRank := map[string]int{}
	for i, ev := range events {
		rank := orderRank[ev.Ev]
		if rank <= lastRank[ev.ID] {
			t.Errorf("event %s (%s) out of lifecycle order at %d", ev.ID, ev.Ev, i)
		}
		lastRank[ev.ID] = rank
	}
}

func TestImportSettingsAndWatchCache(t *testing.T) {
	_, dst, _, _ := runImportFixture(t)
	settings, err := dst.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !settings.Paused {
		t.Error("paused not imported")
	}
	cache, err := dst.LoadWatchCache()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, ok := cache.OwnerWatch["testowner"]
	if !ok {
		t.Fatalf("owner watch = %#v", cache.OwnerWatch)
	}
	if len(snapshot.Private) != 1 || snapshot.Private[0] != "testowner/priv" {
		t.Errorf("private = %#v", snapshot.Private)
	}
	if unknown, ok := snapshot.UnknownUntil["x/y"]; !ok || !unknown.Equal(base) {
		t.Errorf("unknown until = %#v", snapshot.UnknownUntil)
	}
}

func TestImportProvenance(t *testing.T) {
	report, dst, dbPath, now := runImportFixture(t)
	data, err := os.ReadFile(filepath.Join(dst.Dir(), "legacy-import.json"))
	if err != nil {
		t.Fatal(err)
	}
	var provenance struct {
		From          string         `json:"from"`
		SchemaVersion int            `json:"schema_version"`
		ImportedAt    time.Time      `json:"imported_at"`
		Report        map[string]any `json:"report"`
	}
	if err := json.Unmarshal(data, &provenance); err != nil {
		t.Fatal(err)
	}
	if provenance.From != dbPath {
		t.Errorf("from = %q, want %q", provenance.From, dbPath)
	}
	if provenance.SchemaVersion != 13 {
		t.Errorf("schema version = %d", provenance.SchemaVersion)
	}
	if !provenance.ImportedAt.Equal(now) {
		t.Errorf("imported at = %v, want %v", provenance.ImportedAt, now)
	}
	if provenance.Report["pr_docs_written"].(float64) != float64(report.PRDocsWritten) {
		t.Errorf("report = %#v", provenance.Report)
	}
}

func TestImportLeavesDatabaseUntouched(t *testing.T) {
	dbPath := buildFixtureDB(t)
	dir := filepath.Dir(dbPath)
	beforeHash := hashFile(t, dbPath)
	beforeNames := dirNames(t, dir)
	dst, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(context.Background(), dbPath, dst, time.Now()); err != nil {
		t.Fatal(err)
	}
	if after := hashFile(t, dbPath); after != beforeHash {
		t.Error("margo.db bytes changed by the import")
	}
	// SQLite may create the ephemeral -shm/-wal sidecars when opening a WAL
	// database that was closed cleanly; the wal must stay empty and nothing
	// else may appear or disappear.
	afterNames := dirNames(t, dir)
	for _, name := range beforeNames {
		found := false
		for _, after := range afterNames {
			if after == name {
				found = true
			}
		}
		if !found {
			t.Errorf("%s disappeared: %v -> %v", name, beforeNames, afterNames)
		}
	}
	for _, name := range afterNames {
		switch name {
		case "margo.db":
		case "margo.db-wal":
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != 0 {
				t.Errorf("wal file is not empty: %d bytes", info.Size())
			}
		case "margo.db-shm":
		default:
			t.Errorf("unexpected file %s after import: %v -> %v", name, beforeNames, afterNames)
		}
	}
}

func TestImportRejectsNonEmptyDestination(t *testing.T) {
	dbPath := buildFixtureDB(t)
	dst, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := state.NewPRKey("o", "r", 1)
	if err := dst.SavePR(state.PRDoc{Key: key, Repo: key.FullName(), Number: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(context.Background(), dbPath, dst, time.Now()); err == nil {
		t.Error("import into a non-empty destination did not fail")
	}

	dst2, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := dst2.AppendAttempt(state.AttemptEvent{Ev: state.EvStarted, ID: "x", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(context.Background(), dbPath, dst2, time.Now()); err == nil {
		t.Error("import into a destination with attempt files did not fail")
	}

	for _, existing := range []string{"settings.json", "watch-cache.json", "legacy-import.json"} {
		dst3, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst3.Dir(), existing), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Import(context.Background(), dbPath, dst3, time.Now()); err == nil {
			t.Errorf("import into a destination with %s did not fail", existing)
		}
	}
}

func TestImportRejectsWrongSchemaVersion(t *testing.T) {
	for _, badVersion := range []int{14, -1} {
		dbPath := buildFixtureDB(t)
		raw, err := sql.Open("sqlite", writableDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		execRaw(t, raw, `UPDATE schema_version SET version = ?`, badVersion)
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Import(context.Background(), dbPath, dst, time.Now()); err == nil {
			t.Errorf("import of schema %d database did not fail", badVersion)
		}
	}
}

func TestImportOlderSchemas(t *testing.T) {
	t.Run("schema11_without_perf_or_watch_attempts", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "margo.db")
		raw, err := sql.Open("sqlite", writableDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		execRaw(t, raw, `CREATE TABLE schema_version(version INTEGER NOT NULL)`)
		execRaw(t, raw, `INSERT INTO schema_version(version) VALUES (11)`)
		execRaw(t, raw, `CREATE TABLE drafts(id TEXT PRIMARY KEY, owner TEXT, repo TEXT, number INTEGER, head_sha TEXT, status TEXT NOT NULL, posting INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, data TEXT NOT NULL)`)
		execRaw(t, raw, `CREATE TABLE jobs(id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, head_sha TEXT, status TEXT NOT NULL, stage TEXT, error TEXT, model TEXT, model_source TEXT, draft_id TEXT, log_dir TEXT, created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER, request TEXT, publish_status TEXT NOT NULL DEFAULT 'none', publish_error TEXT NOT NULL DEFAULT '', publish_warnings TEXT NOT NULL DEFAULT '[]', usage_uncached_input INTEGER NOT NULL DEFAULT 0, usage_cache_read INTEGER NOT NULL DEFAULT 0, usage_cache_write INTEGER NOT NULL DEFAULT 0, usage_output INTEGER NOT NULL DEFAULT 0, usage_reasoning INTEGER NOT NULL DEFAULT 0, usage_recorded INTEGER NOT NULL DEFAULT 0)`)
		execRaw(t, raw, `CREATE TABLE pr_findings(repo TEXT NOT NULL, number INTEGER NOT NULL, finding_id TEXT NOT NULL, finding TEXT NOT NULL, status TEXT NOT NULL, comment_id INTEGER, posted_draft_id TEXT, last_checked_head TEXT, updated_at INTEGER NOT NULL, PRIMARY KEY(repo, number, finding_id))`)

		d := store.Draft{ID: "r-1-aaaaaaa-1", Owner: "o", Repo: "r", Number: 1, Status: store.DraftOpen, CreatedAt: base}
		execRaw(t, raw, `INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, 'o', 'r', 1, 'aaaaaaa1', ?, 0, ?, ?)`,
			d.ID, store.DraftOpen, ms(base), draftData(t, d))
		execRaw(t, raw, `INSERT INTO jobs(id, kind, repo, number, head_sha, status, created_at, started_at, finished_at, usage_uncached_input, usage_recorded) VALUES (1, 'watch', 'o/r', 1, 'aaaaaaa1', 'done', ?, ?, ?, 42, 1)`,
			ms(base), ms(base.Add(time.Minute)), ms(base.Add(2*time.Minute)))
		execRaw(t, raw, `INSERT INTO pr_findings(repo, number, finding_id, finding, status, updated_at) VALUES ('o/r', 1, 'f-1', '{"kind":"bug","severity":"high"}', 'open', ?)`, ms(base))
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}

		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		report, err := Import(context.Background(), dbPath, dst, base.Add(time.Hour))
		if err != nil {
			t.Fatalf("schema 11 import failed: %v", err)
		}
		if report.PRDocsWritten != 1 || report.DraftsImported[store.DraftOpen] != 1 || report.FindingsImported[store.PRFindingOpen] != 1 {
			t.Fatalf("unexpected report: %+v", report)
		}
		doc, found, err := dst.LoadPR(state.NewPRKey("o", "r", 1))
		if err != nil || !found || len(doc.Findings) != 1 || doc.Findings[0].LastReviewID != 0 {
			t.Fatalf("doc = %+v, found=%v, err=%v", doc, found, err)
		}
		events := scanAll(t, dst)
		if len(events) != 2 || events[1].Usage == nil || events[1].Usage.UncachedInput != 42 || events[1].Perf != nil {
			t.Fatalf("events = %+v", events)
		}
		rawProv, err := os.ReadFile(filepath.Join(dst.Dir(), "legacy-import.json"))
		if err != nil || !strings.Contains(string(rawProv), `"schema_version": 11`) {
			t.Fatalf("provenance = %s, %v", rawProv, err)
		}
	})

	t.Run("schema1_minimal_tables", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "margo.db")
		raw, err := sql.Open("sqlite", writableDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		execRaw(t, raw, `CREATE TABLE schema_version(version INTEGER NOT NULL)`)
		execRaw(t, raw, `INSERT INTO schema_version(version) VALUES (1)`)
		execRaw(t, raw, `CREATE TABLE drafts(id TEXT PRIMARY KEY, owner TEXT, repo TEXT, number INTEGER, head_sha TEXT, status TEXT NOT NULL, posting INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, data TEXT NOT NULL)`)
		execRaw(t, raw, `CREATE TABLE jobs(id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, head_sha TEXT, status TEXT NOT NULL, created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER)`)
		d := store.Draft{ID: "r-2-aaaaaaa-1", Owner: "o", Repo: "r", Number: 2, Status: store.DraftOpen, CreatedAt: base}
		execRaw(t, raw, `INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, 'o', 'r', 2, 'aaaaaaa1', ?, 0, ?, ?)`,
			d.ID, store.DraftOpen, ms(base), draftData(t, d))
		execRaw(t, raw, `INSERT INTO jobs(id, kind, repo, number, status, created_at, started_at, finished_at) VALUES (1, 'direct', 'o/r', 2, 'done', ?, ?, ?)`,
			ms(base), ms(base.Add(time.Minute)), ms(base.Add(2*time.Minute)))
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		report, err := Import(context.Background(), dbPath, dst, base.Add(time.Hour))
		if err != nil {
			t.Fatalf("schema 1 import failed: %v", err)
		}
		if report.PRDocsWritten != 1 || report.JobsStarted != 1 {
			t.Fatalf("report = %+v", report)
		}
	})
}

func TestImportEmptyAndUninitializedDB(t *testing.T) {
	t.Run("zero_byte_file", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "margo.db")
		if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		report, err := Import(context.Background(), dbPath, dst, base)
		if err != nil {
			t.Fatalf("0-byte db import failed: %v", err)
		}
		if report.PRDocsWritten != 0 || len(report.Warnings) == 0 {
			t.Fatalf("report = %+v", report)
		}
	})

	t.Run("empty_schema_version_table", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "margo.db")
		raw, err := sql.Open("sqlite", writableDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		execRaw(t, raw, `CREATE TABLE schema_version(version INTEGER NOT NULL)`)
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		report, err := Import(context.Background(), dbPath, dst, base)
		if err != nil {
			t.Fatalf("empty schema_version import failed: %v", err)
		}
		if report.PRDocsWritten != 0 || len(report.Warnings) == 0 {
			t.Fatalf("report = %+v", report)
		}
	})

	t.Run("unrelated_nonempty_db_rejected", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "other.db")
		raw, err := sql.Open("sqlite", writableDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		execRaw(t, raw, `CREATE TABLE unrelated(x INTEGER)`)
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Import(context.Background(), dbPath, dst, base); err == nil {
			t.Fatal("expected unrelated db without schema_version to fail")
		}
	})
}

func TestImportRelativePathAndURIFormatting(t *testing.T) {
	dbPath := buildFixtureDB(t)
	t.Chdir(filepath.Dir(dbPath))
	dst, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	report, err := Import(context.Background(), "margo.db", dst, base.Add(5*time.Hour))
	if err != nil {
		t.Fatalf("relative path import failed: %v", err)
	}
	if report.PRDocsWritten != 4 {
		t.Fatalf("PRDocsWritten = %d, want 4", report.PRDocsWritten)
	}

	uncURI := formatReadOnlyURI("//server/share/my dir/margo.db", false)
	if !strings.HasPrefix(uncURI, "file:////server/share/my%20dir/margo.db?") || !strings.Contains(uncURI, "mode=ro") {
		t.Errorf("UNC URI = %q", uncURI)
	}
	immURI := formatReadOnlyURI("/tmp/margo.db", true)
	if !strings.Contains(immURI, "immutable=1") {
		t.Errorf("immutable URI = %q", immURI)
	}
}

func TestImportWALModeCleanAndUncheckpointed(t *testing.T) {
	t.Run("clean_wal", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "margo.db")
		legacytest.CreateFixtureDB(t, dbPath)
		raw, err := sql.Open("sqlite", writableDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		execRaw(t, raw, `PRAGMA journal_mode=WAL`)
		d := store.Draft{ID: "r-1-aaaaaaa-1", Owner: "o", Repo: "r", Number: 1, Status: store.DraftOpen, CreatedAt: base}
		execRaw(t, raw, `INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, 'o', 'r', 1, 'aaaaaaa1', ?, 0, ?, ?)`,
			d.ID, store.DraftOpen, ms(base), draftData(t, d))
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		beforeHash := hashFile(t, dbPath)
		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		report, err := Import(context.Background(), dbPath, dst, base.Add(time.Hour))
		if err != nil {
			t.Fatalf("clean WAL import failed: %v", err)
		}
		if report.DraftsImported[store.DraftOpen] != 1 {
			t.Fatalf("report = %+v", report)
		}
		if after := hashFile(t, dbPath); after != beforeHash {
			t.Error("WAL margo.db bytes modified by import")
		}
		// Verify immutable=1 read path directly on clean WAL DB.
		snap, err := readLegacySnapshot(context.Background(), dbPath, true, &report)
		if err != nil || len(snap.drafts) != 1 {
			t.Fatalf("immutable read failed: %v, drafts=%d", err, len(snap.drafts))
		}
	})

	t.Run("uncheckpointed_wal_rows", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "margo.db")
		legacytest.CreateFixtureDB(t, dbPath)
		raw, err := sql.Open("sqlite", writableDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		execRaw(t, raw, `PRAGMA journal_mode=WAL`)
		execRaw(t, raw, `PRAGMA wal_autocheckpoint=0`)
		d := store.Draft{ID: "r-2-bbbbbbb-1", Owner: "o", Repo: "r", Number: 2, Status: store.DraftOpen, CreatedAt: base}
		execRaw(t, raw, `INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, 'o', 'r', 2, 'bbbbbbb1', ?, 0, ?, ?)`,
			d.ID, store.DraftOpen, ms(base), draftData(t, d))
		execRaw(t, raw, `INSERT INTO jobs(id, kind, repo, number, head_sha, status, created_at, started_at, finished_at) VALUES (1, 'watch', 'o/r', 2, 'bbbbbbb1', 'done', ?, ?, ?)`,
			ms(base), ms(base.Add(time.Minute)), ms(base.Add(2*time.Minute)))
		walInfo, err := os.Stat(dbPath + "-wal")
		if err != nil || walInfo.Size() == 0 {
			t.Fatalf("expected non-empty -wal, got info=%v err=%v", walInfo, err)
		}
		beforeDBHash := hashFile(t, dbPath)
		beforeWALHash := hashFile(t, dbPath+"-wal")
		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		report, err := Import(context.Background(), dbPath, dst, base.Add(time.Hour))
		if err != nil {
			t.Fatalf("uncheckpointed WAL import failed: %v", err)
		}
		if report.DraftsImported[store.DraftOpen] != 1 || report.JobsStarted != 1 {
			t.Fatalf("uncheckpointed WAL rows missed: %+v", report)
		}
		if hashFile(t, dbPath) != beforeDBHash || hashFile(t, dbPath+"-wal") != beforeWALHash {
			t.Error("uncheckpointed WAL database bytes changed by import")
		}
	})

	t.Run("readonly_wal_dir_fallback_and_guard", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "margo.db")
		legacytest.CreateFixtureDB(t, dbPath)
		raw, err := sql.Open("sqlite", writableDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		execRaw(t, raw, `PRAGMA journal_mode=WAL`)
		d := store.Draft{ID: "r-3-ccccccc-1", Owner: "o", Repo: "r", Number: 3, Status: store.DraftOpen, CreatedAt: base}
		execRaw(t, raw, `INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, 'o', 'r', 3, 'ccccccc1', ?, 0, ?, ?)`,
			d.ID, store.DraftOpen, ms(base), draftData(t, d))
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0o700)
		// Check whether OS enforces directory read-only mode (Windows and root ignore 0500).
		probe := filepath.Join(dir, "probe")
		if f, err := os.Create(probe); err == nil {
			_ = f.Close()
			_ = os.Remove(probe)
			t.Skip("OS ignores read-only directory permissions")
		}
		dst, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		report, err := Import(context.Background(), dbPath, dst, base.Add(time.Hour))
		if err != nil {
			t.Fatalf("read-only clean WAL fallback failed: %v", err)
		}
		if report.DraftsImported[store.DraftOpen] != 1 {
			t.Fatalf("fallback report = %+v", report)
		}
		// Now place a non-empty -wal without write permissions: must error rather than dropping rows.
		_ = os.Chmod(dir, 0o700)
		if err := os.WriteFile(dbPath+"-wal", []byte("uncheckpointed-wal-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(dir, 0o500)
		dst2, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Import(context.Background(), dbPath, dst2, base.Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "-wal") {
			t.Fatalf("expected actionable -wal error, got: %v", err)
		}
	})
}

func TestImportClockSkewAndFieldNormalization(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "margo.db")
	legacytest.CreateFixtureDB(t, dbPath)
	raw, err := sql.Open("sqlite", writableDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	// Clock skew: finished_at before started_at.
	execRaw(t, raw, `INSERT INTO jobs(id, kind, repo, number, head_sha, status, created_at, started_at, finished_at) VALUES (1, 'watch', 'o/r', 1, 'aaaaaaa1', 'done', ?, ?, ?)`,
		ms(base), ms(base.Add(10*time.Minute)), ms(base.Add(5*time.Minute)))
	// Started job with invalid PR key must be skipped without inflating JobsStarted.
	execRaw(t, raw, `INSERT INTO jobs(id, kind, repo, number, head_sha, status, created_at, started_at, finished_at) VALUES (2, 'watch', 'o/bad~repo', 1, 'aaaaaaa1', 'done', ?, ?, ?)`,
		ms(base), ms(base.Add(10*time.Minute)), ms(base.Add(11*time.Minute)))
	// Malformed draft (invalid PR key) must be skipped with warning.
	badDraft := store.Draft{ID: "bad-1", Owner: "..", Repo: "r", Number: 1, Status: store.DraftOpen, CreatedAt: base}
	execRaw(t, raw, `INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, '..', 'r', 1, 'aaaaaaa1', ?, 0, ?, ?)`,
		badDraft.ID, store.DraftOpen, ms(base), draftData(t, badDraft))
	// Finding with empty "id" inside JSON and duplicate differing only in repo case.
	execRaw(t, raw, `INSERT INTO pr_findings(repo, number, finding_id, finding, status, updated_at, last_review_id) VALUES ('O/R', 1, 'f-dup', '{"id":"","kind":"bug","severity":"low"}', 'open', ?, 1)`, ms(base))
	execRaw(t, raw, `INSERT INTO pr_findings(repo, number, finding_id, finding, status, updated_at, last_review_id) VALUES ('o/r', 1, 'f-dup', '{"id":"","kind":"bug","severity":"high"}', 'resolved', ?, 2)`, ms(base.Add(time.Minute)))
	// Mixed-case owner_watch key in service_state.
	snapJSON, _ := json.Marshal(store.OwnerWatchSnapshot{Private: []string{"o/priv"}})
	execRaw(t, raw, `INSERT INTO service_state(key, value) VALUES ('owner_watch:MixedOwner', ?)`, string(snapJSON))
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	dst, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	report, err := Import(context.Background(), dbPath, dst, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}
	if report.JobsStarted != 1 {
		t.Errorf("JobsStarted = %d, want 1", report.JobsStarted)
	}
	events := scanAll(t, dst)
	if len(events) != 2 || events[0].Ev != state.EvStarted || events[1].Ev != state.EvFinished {
		t.Fatalf("events = %+v", events)
	}
	if !events[1].At.Equal(events[0].At) {
		t.Errorf("clock skew not clamped: started=%v finished=%v", events[0].At, events[1].At)
	}
	doc, found, err := dst.LoadPR(state.NewPRKey("o", "r", 1))
	if err != nil || !found {
		t.Fatalf("doc found=%v err=%v", found, err)
	}
	if len(doc.Findings) != 1 || doc.Findings[0].Finding.ID != "f-dup" || doc.Findings[0].Status != store.PRFindingResolved || doc.Findings[0].Repo != "o/r" {
		t.Fatalf("deduplicated finding = %+v", doc.Findings)
	}
	if report.FindingsImported[store.PRFindingResolved] != 1 || report.FindingsImported[store.PRFindingOpen] != 0 {
		t.Errorf("FindingsImported = %+v", report.FindingsImported)
	}
	cache, err := dst.LoadWatchCache()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.OwnerWatch["mixedowner"]; !ok {
		t.Errorf("owner_watch key not lowercased: %+v", cache.OwnerWatch)
	}
	joined := strings.Join(report.Warnings, "\n")
	for _, want := range []string{"clamping to started_at", "bad-1", "duplicate finding"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q:\n%s", want, joined)
		}
	}
}

func TestImportTrackedOnlyMarksWrittenDocs(t *testing.T) {
	_, dst, _, _ := runImportFixture(t)
	key2 := state.NewPRKey("testowner", "testrepo", 2)
	doc2, found, err := dst.LoadPR(key2)
	if err != nil || !found {
		t.Fatalf("PR2 found=%v err=%v", found, err)
	}
	if doc2.Tracked {
		t.Errorf("PR2 tracked bit set without a tracked pull")
	}
	key99 := state.NewPRKey("testowner", "testrepo", 99)
	if _, found, err := dst.LoadPR(key99); err != nil || found {
		t.Errorf("PR99 doc created for tracked bit alone: found=%v err=%v", found, err)
	}
}
