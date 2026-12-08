// Package legacy imports the legacy SQLite store (schema version 13) into
// the file-based state store. The database is opened strictly read-only; a
// running service is never disturbed.
//
// Opening a WAL-mode database never writes durable content through a
// read-only connection: the database file and any write-ahead log stay
// byte-identical. SQLite may still create the ephemeral -shm/-wal sidecar
// files when they are missing (the wal stays empty; the shm is the derived
// wal-index) — this is inherent to WAL and is what the live service already
// has in place.
package legacy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const SchemaVersion = 13

const (
	jobStatusQueued    = "queued"
	jobStatusRunning   = "running"
	jobStatusDone      = "done"
	jobStatusError     = "error"
	jobStatusCanceled  = "canceled"
	jobStatusDiscarded = "discarded"

	jobKindDirect = "direct"
	jobKindQueued = "queued"
	jobKindWatch  = "watch"

	jobPublishNone   = "none"
	jobPublishPosted = "posted"
	jobPublishFailed = "failed"
)

// Report summarizes one import. Counters keyed by status or outcome use the
// legacy vocabulary so the mapping can be audited against the source rows.
type Report struct {
	Rows                   map[string]int `json:"rows"`
	JobsStarted            int            `json:"jobs_started"`
	DraftsImported         map[string]int `json:"drafts_imported"`
	FindingsImported       map[string]int `json:"findings_imported"`
	AttemptsByOutcome      map[string]int `json:"attempts_by_outcome"`
	AttemptsByLegacyStatus map[string]int `json:"attempts_by_legacy_status"`
	RequestsImported       int            `json:"requests_imported"`
	QueuedWatchDropped     int            `json:"queued_watch_dropped"`
	NeverStartedCanceled   int            `json:"never_started_canceled"`
	NotStartedSkipped      int            `json:"not_started_skipped"`
	PostingClaimsDropped   int            `json:"posting_claims_dropped"`
	TrackedMarked          int            `json:"tracked_marked"`
	PullsDropped           int            `json:"pulls_dropped"`
	EtagsDropped           int            `json:"etags_dropped"`
	WatchAttemptsDropped   int            `json:"watch_attempts_dropped"`
	PRDocsWritten          int            `json:"pr_docs_written"`
	Warnings               []string       `json:"warnings,omitempty"`
}

func newReport() Report {
	return Report{
		Rows:                   map[string]int{},
		DraftsImported:         map[string]int{},
		FindingsImported:       map[string]int{},
		AttemptsByOutcome:      map[string]int{},
		AttemptsByLegacyStatus: map[string]int{},
	}
}

// readOnlyDSN builds a SQLite URI that opens the database read-only. Unlike
// the old runtime DSN it sets no journal or synchronous pragmas and never
// migrates: the file must not be modified.
func readOnlyDSN(path string) string {
	query := url.Values{}
	query.Add("mode", "ro")
	query.Add("_pragma", "busy_timeout(5000)")
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: query.Encode()}
	return u.String()
}

type draftRow struct {
	id      string
	data    string
	status  string
	posting bool
}

type findingRow struct {
	repo          string
	number        int
	findingID     string
	finding       string
	status        string
	commentID     sql.NullInt64
	postedDraftID sql.NullString
	lastChecked   sql.NullString
	updatedAt     int64
	lastReviewID  int64
}

type jobRow struct {
	id              int64
	kind            string
	repo            string
	number          int
	headSHA         sql.NullString
	status          string
	stage           sql.NullString
	errText         sql.NullString
	model           sql.NullString
	modelSource     sql.NullString
	draftID         sql.NullString
	logDir          sql.NullString
	createdAt       int64
	startedAt       sql.NullInt64
	finishedAt      sql.NullInt64
	request         sql.NullString
	publishStatus   string
	publishError    string
	publishWarnings string
	usage           state.Usage
	usageRecorded   bool
	perf            state.Perf
	perfRecorded    bool
}

type stateRow struct {
	key   string
	value string
}

const jobColumns = `id, kind, repo, number, head_sha, status, stage, error, model, model_source, draft_id, log_dir,
	created_at, started_at, finished_at, request, publish_status, publish_error, publish_warnings,
	usage_uncached_input, usage_cache_read, usage_cache_write, usage_output, usage_reasoning, usage_recorded,
	perf_subprocs, perf_subproc_cpu_ms, perf_peak_subprocs, perf_tool_calls, perf_tool_ms, perf_samples,
	perf_sys_cpu_sum, perf_sys_cpu_peak, perf_margo_cpu_peak, perf_recorded`

// Import copies the durable facts of the legacy database at dbPath into dst.
// dst must be empty of PR documents and attempt files. now is the import
// time, used as the finish time of interrupted jobs and in the provenance.
func Import(ctx context.Context, dbPath string, dst *state.Store, now time.Time) (Report, error) {
	report := newReport()
	db, err := sql.Open("sqlite", readOnlyDSN(dbPath))
	if err != nil {
		return report, err
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return report, fmt.Errorf("begin read transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var version int
	if err := tx.QueryRowContext(ctx, `SELECT version FROM schema_version LIMIT 1`).Scan(&version); err != nil {
		return report, fmt.Errorf("read schema version: %w", err)
	}
	if version != SchemaVersion {
		return report, fmt.Errorf("unsupported schema version %d, want %d", version, SchemaVersion)
	}
	drafts, err := readDrafts(ctx, tx)
	if err != nil {
		return report, err
	}
	findings, err := readFindings(ctx, tx)
	if err != nil {
		return report, err
	}
	jobs, err := readJobs(ctx, tx)
	if err != nil {
		return report, err
	}
	serviceState, err := readServiceState(ctx, tx)
	if err != nil {
		return report, err
	}
	counts := map[string]int{}
	for _, table := range []string{"pulls", "etags", "watch_attempts"} {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM `+table).Scan(&count); err != nil {
			return report, fmt.Errorf("count %s: %w", table, err)
		}
		counts[table] = count
	}
	trackedPulls, err := readTrackedPulls(ctx, tx)
	if err != nil {
		return report, err
	}
	if err := tx.Commit(); err != nil {
		return report, err
	}
	committed = true

	report.Rows["drafts"] = len(drafts)
	report.Rows["pr_findings"] = len(findings)
	report.Rows["jobs"] = len(jobs)
	report.Rows["service_state"] = len(serviceState)
	report.Rows["pulls"] = counts["pulls"]
	report.Rows["etags"] = counts["etags"]
	report.Rows["watch_attempts"] = counts["watch_attempts"]
	report.PullsDropped = counts["pulls"]
	report.EtagsDropped = counts["etags"]
	report.WatchAttemptsDropped = counts["watch_attempts"]

	if err := requireEmpty(dst); err != nil {
		return report, err
	}

	docs := map[state.PRKey]*state.PRDoc{}
	doc := func(key state.PRKey) *state.PRDoc {
		d, ok := docs[key]
		if !ok {
			d = &state.PRDoc{Key: key, Repo: key.FullName(), Number: key.Number}
			docs[key] = d
		}
		return d
	}

	for _, row := range drafts {
		draft, ok := decodeDraft(row, &report)
		if !ok {
			continue
		}
		if row.posting {
			report.PostingClaimsDropped++
		}
		key := state.NewPRKey(draft.Owner, draft.Repo, draft.Number)
		d := doc(key)
		d.Drafts = append(d.Drafts, draft)
		report.DraftsImported[draft.Status]++
	}

	for _, row := range findings {
		entry, ok := decodeFinding(row, &report)
		if !ok {
			continue
		}
		owner, repo, valid := splitFullName(row.repo)
		if !valid {
			report.Warnings = append(report.Warnings, fmt.Sprintf("pr_findings %s#%d %s: invalid repo %q; row skipped", row.repo, row.number, row.findingID, row.repo))
			continue
		}
		key := state.NewPRKey(owner, repo, row.number)
		d := doc(key)
		d.Findings = append(d.Findings, entry)
		report.FindingsImported[entry.Status]++
	}

	events, requests := convertJobs(jobs, now, &report)
	for key, request := range requests {
		doc(key).Request = request
		report.RequestsImported++
	}

	keys := make([]state.PRKey, 0, len(docs))
	for key, d := range docs {
		if len(d.Drafts) == 0 && len(d.Findings) == 0 && d.Request == nil {
			continue
		}
		keys = append(keys, key)
	}
	written := map[state.PRKey]bool{}
	for _, key := range keys {
		written[key] = true
	}
	for key := range trackedPulls {
		if !written[key] {
			continue
		}
		docs[key].Tracked = true
		report.TrackedMarked++
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Owner != keys[j].Owner {
			return keys[i].Owner < keys[j].Owner
		}
		if keys[i].Repo != keys[j].Repo {
			return keys[i].Repo < keys[j].Repo
		}
		return keys[i].Number < keys[j].Number
	})
	for _, key := range keys {
		d := docs[key]
		sort.SliceStable(d.Drafts, func(i, j int) bool {
			if !d.Drafts[i].CreatedAt.Equal(d.Drafts[j].CreatedAt) {
				return d.Drafts[i].CreatedAt.Before(d.Drafts[j].CreatedAt)
			}
			return d.Drafts[i].ID < d.Drafts[j].ID
		})
		sort.Slice(d.Findings, func(i, j int) bool { return d.Findings[i].Finding.ID < d.Findings[j].Finding.ID })
		if err := dst.SavePR(*d); err != nil {
			return report, fmt.Errorf("save %s: %w", key, err)
		}
		report.PRDocsWritten++
	}

	sort.SliceStable(events, func(i, j int) bool { return events[i].At.Before(events[j].At) })
	for _, ev := range events {
		if err := dst.AppendAttempt(ev); err != nil {
			return report, fmt.Errorf("append attempt %s: %w", ev.ID, err)
		}
	}

	if err := importServiceState(serviceState, dst, &report); err != nil {
		return report, err
	}

	provenance, err := json.MarshalIndent(map[string]any{
		"from":           dbPath,
		"schema_version": SchemaVersion,
		"imported_at":    now,
		"report":         report,
	}, "", "  ")
	if err != nil {
		return report, err
	}
	if err := dst.WriteFileAtomic("legacy-import.json", append(provenance, '\n')); err != nil {
		return report, err
	}
	return report, nil
}

func requireEmpty(dst *state.Store) error {
	docs, _, err := dst.LoadPRs()
	if err != nil {
		return err
	}
	if len(docs) > 0 {
		return fmt.Errorf("destination %s already holds %d PR documents", dst.Dir(), len(docs))
	}
	scan, err := dst.ScanAttempts(func(state.AttemptEvent) error { return nil })
	if err != nil {
		return err
	}
	if scan.Files > 0 {
		return fmt.Errorf("destination %s already holds %d attempt files", dst.Dir(), scan.Files)
	}
	return nil
}

func scanRows(rows *sql.Rows, scan func(*sql.Rows) error) error {
	for rows.Next() {
		if err := scan(rows); err != nil {
			_ = rows.Close()
			return err
		}
	}
	return rows.Err()
}

func readDrafts(ctx context.Context, tx *sql.Tx) ([]draftRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, data, status, posting FROM drafts`)
	if err != nil {
		return nil, fmt.Errorf("read drafts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []draftRow
	err = scanRows(rows, func(rows *sql.Rows) error {
		var row draftRow
		if err := rows.Scan(&row.id, &row.data, &row.status, &row.posting); err != nil {
			return err
		}
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read drafts: %w", err)
	}
	return out, nil
}

func readFindings(ctx context.Context, tx *sql.Tx) ([]findingRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT repo, number, finding_id, finding, status, comment_id, posted_draft_id, last_checked_head, updated_at, last_review_id FROM pr_findings`)
	if err != nil {
		return nil, fmt.Errorf("read pr_findings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []findingRow
	err = scanRows(rows, func(rows *sql.Rows) error {
		var row findingRow
		if err := rows.Scan(&row.repo, &row.number, &row.findingID, &row.finding, &row.status, &row.commentID, &row.postedDraftID, &row.lastChecked, &row.updatedAt, &row.lastReviewID); err != nil {
			return err
		}
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read pr_findings: %w", err)
	}
	return out, nil
}

func readJobs(ctx context.Context, tx *sql.Tx) ([]jobRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("read jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []jobRow
	var usageRecorded, perfRecorded int
	err = scanRows(rows, func(rows *sql.Rows) error {
		var row jobRow
		if err := rows.Scan(&row.id, &row.kind, &row.repo, &row.number, &row.headSHA, &row.status, &row.stage, &row.errText,
			&row.model, &row.modelSource, &row.draftID, &row.logDir, &row.createdAt, &row.startedAt, &row.finishedAt,
			&row.request, &row.publishStatus, &row.publishError, &row.publishWarnings,
			&row.usage.UncachedInput, &row.usage.CacheRead, &row.usage.CacheWrite, &row.usage.Output, &row.usage.Reasoning, &usageRecorded,
			&row.perf.Subprocs, &row.perf.SubprocCPUMs, &row.perf.PeakSubprocs, &row.perf.ToolCalls, &row.perf.ToolMs, &row.perf.Samples,
			&row.perf.SysCPUSum, &row.perf.SysCPUPeak, &row.perf.MargoCPUPeak, &perfRecorded); err != nil {
			return err
		}
		row.usageRecorded = usageRecorded != 0
		row.perfRecorded = perfRecorded != 0
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read jobs: %w", err)
	}
	return out, nil
}

func readServiceState(ctx context.Context, tx *sql.Tx) ([]stateRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM service_state`)
	if err != nil {
		return nil, fmt.Errorf("read service_state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []stateRow
	err = scanRows(rows, func(rows *sql.Rows) error {
		var row stateRow
		if err := rows.Scan(&row.key, &row.value); err != nil {
			return err
		}
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read service_state: %w", err)
	}
	return out, nil
}

func readTrackedPulls(ctx context.Context, tx *sql.Tx) (map[state.PRKey]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT repo, number FROM pulls WHERE tracked != 0`)
	if err != nil {
		return nil, fmt.Errorf("read pulls: %w", err)
	}
	defer rows.Close()
	out := map[state.PRKey]bool{}
	for rows.Next() {
		var repo string
		var number int
		if err := rows.Scan(&repo, &number); err != nil {
			return nil, err
		}
		owner, name, valid := splitFullName(repo)
		if valid {
			out[state.NewPRKey(owner, name, number)] = true
		}
	}
	return out, rows.Err()
}

func nullValue(ns sql.NullString) string {
	if !ns.Valid {
		return ""
	}
	return ns.String
}

func millis(ms int64) time.Time {
	return time.UnixMilli(ms).UTC()
}

func splitFullName(full string) (string, string, bool) {
	owner, repo, ok := strings.Cut(full, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", false
	}
	return owner, repo, true
}

// decodeDraft replicates store.scanDraft, then reconciles the data JSON
// status with the status column: the column wins and a warning is recorded.
func decodeDraft(row draftRow, report *Report) (store.Draft, bool) {
	var draft store.Draft
	if err := json.Unmarshal([]byte(row.data), &draft); err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("draft %s: unparsable data; row skipped: %v", row.id, err))
		return store.Draft{}, false
	}
	if draft.ID == "" {
		draft.ID = row.id
	}
	if draft.Status == "" {
		if draft.Posted != nil {
			draft.Status = store.DraftPosted
		} else {
			draft.Status = store.DraftOpen
		}
	}
	if row.status != draft.Status {
		report.Warnings = append(report.Warnings, fmt.Sprintf("draft %s: status column %q disagrees with data status %q; using the column", row.id, row.status, draft.Status))
		draft.Status = row.status
	}
	return draft, true
}

// decodeFinding replicates store.scanPRFinding and converts the millisecond
// updated_at column.
func decodeFinding(row findingRow, report *Report) (state.FindingEntry, bool) {
	var entry state.FindingEntry
	entry.Finding.ID = row.findingID
	if err := json.Unmarshal([]byte(row.finding), &entry.Finding); err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("pr_findings %s#%d %s: unparsable finding; row skipped: %v", row.repo, row.number, row.findingID, err))
		return state.FindingEntry{}, false
	}
	entry.Repo = row.repo
	entry.Number = row.number
	entry.Status = row.status
	entry.CommentID = row.commentID.Int64
	entry.PostedDraftID = nullValue(row.postedDraftID)
	entry.LastCheckedHead = nullValue(row.lastChecked)
	entry.UpdatedAt = millis(row.updatedAt)
	entry.LastReviewID = row.lastReviewID
	return entry, true
}

func decodeParams(raw string, context string, report *Report) *state.ReviewParams {
	var params state.ReviewParams
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%s: unparsable request JSON; params dropped: %v", context, err))
		return nil
	}
	return &params
}

// convertJobs maps every job row to either a pending request, skip counters
// or a started/finished event pair, in job id order.
func convertJobs(jobs []jobRow, now time.Time, report *Report) ([]state.AttemptEvent, map[state.PRKey]*state.Request) {
	var events []state.AttemptEvent
	candidates := map[state.PRKey][]jobRow{}
	for _, job := range jobs {
		if job.startedAt.Valid {
			report.JobsStarted++
		}
		owner, repo, valid := splitFullName(job.repo)
		if !valid {
			report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: invalid repo %q; row skipped", job.id, job.repo))
			continue
		}
		key := state.NewPRKey(owner, repo, job.number)
		if !job.startedAt.Valid {
			switch {
			case job.kind == jobKindQueued && job.status == jobStatusQueued:
				candidates[key] = append(candidates[key], job)
			case job.kind == jobKindWatch && job.status == jobStatusQueued:
				report.QueuedWatchDropped++
			case job.status == jobStatusCanceled:
				report.NeverStartedCanceled++
			default:
				report.NotStartedSkipped++
				report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: never started with kind %q status %q; row skipped", job.id, job.kind, job.status))
			}
			continue
		}
		events = append(events, jobEvents(job, key, now, report)...)
	}

	requests := map[state.PRKey]*state.Request{}
	for key, rows := range candidates {
		newest := rows[0]
		for _, row := range rows[1:] {
			if row.createdAt > newest.createdAt || (row.createdAt == newest.createdAt && row.id > newest.id) {
				newest = row
			}
		}
		request := &state.Request{RequestedAt: millis(newest.createdAt), Via: "legacy"}
		if raw := nullValue(newest.request); raw != "" {
			if params := decodeParams(raw, fmt.Sprintf("job %d", newest.id), report); params != nil {
				request.Params = *params
			}
		}
		requests[key] = request
	}
	return events, requests
}

func jobEvents(job jobRow, key state.PRKey, now time.Time, report *Report) []state.AttemptEvent {
	trigger := "manual"
	switch job.kind {
	case jobKindWatch:
		trigger = "watch"
	case jobKindQueued, jobKindDirect:
	default:
		report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: unknown kind %q; trigger recorded as manual", job.id, job.kind))
	}
	id := fmt.Sprintf("legacy-%d", job.id)
	started := state.AttemptEvent{
		Ev:      state.EvStarted,
		ID:      id,
		At:      millis(job.startedAt.Int64),
		PR:      key.String(),
		Head:    nullValue(job.headSHA),
		Trigger: trigger,
	}
	if raw := nullValue(job.request); raw != "" {
		started.Params = decodeParams(raw, fmt.Sprintf("job %d", job.id), report)
	}

	var outcome string
	switch job.status {
	case jobStatusDone:
		outcome = state.OutcomeSucceeded
	case jobStatusError, jobStatusDiscarded:
		outcome = state.OutcomeFailed
	case jobStatusCanceled:
		outcome = state.OutcomeStopped
	case jobStatusRunning, jobStatusQueued:
		outcome = state.OutcomeInterrupted
	default:
		outcome = state.OutcomeFailed
		report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: unknown status %q; outcome recorded as failed", job.id, job.status))
	}
	var finishedAt time.Time
	switch {
	case job.status == jobStatusRunning:
		finishedAt = now
	case job.finishedAt.Valid:
		finishedAt = millis(job.finishedAt.Int64)
	default:
		finishedAt = millis(job.startedAt.Int64)
		report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: status %q has no finished_at; using started_at", job.id, job.status))
	}
	finished := state.AttemptEvent{
		Ev:          state.EvFinished,
		ID:          id,
		At:          finishedAt,
		Outcome:     outcome,
		Error:       nullValue(job.errText),
		Stage:       nullValue(job.stage),
		Model:       nullValue(job.model),
		ModelSource: nullValue(job.modelSource),
		DraftID:     nullValue(job.draftID),
		LogDir:      nullValue(job.logDir),
	}
	if job.usageRecorded {
		usage := job.usage
		finished.Usage = &usage
	}
	if job.perfRecorded {
		perf := job.perf
		finished.Perf = &perf
	}
	legacy := &state.Legacy{
		JobID:           job.id,
		Kind:            job.kind,
		Status:          job.status,
		CreatedAt:       millis(job.createdAt),
		TimesUnreliable: job.status == jobStatusDiscarded,
		PublishStatus:   job.publishStatus,
		PublishError:    job.publishError,
	}
	var warnings []string
	if err := json.Unmarshal([]byte(job.publishWarnings), &warnings); err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: unparsable publish warnings; dropped: %v", job.id, err))
	} else {
		legacy.PublishWarnings = warnings
	}
	finished.Legacy = legacy
	report.AttemptsByOutcome[outcome]++
	report.AttemptsByLegacyStatus[job.status]++
	return []state.AttemptEvent{started, finished}
}

func importServiceState(rows []stateRow, dst *state.Store, report *Report) error {
	paused := false
	pausedSeen := false
	ownerWatch := map[string]store.OwnerWatchSnapshot{}
	for _, row := range rows {
		switch {
		case row.key == "paused":
			pausedSeen = true
			paused = row.value == "1" || row.value == "true"
		case strings.HasPrefix(row.key, "owner_watch:"):
			owner := strings.TrimPrefix(row.key, "owner_watch:")
			var snapshot store.OwnerWatchSnapshot
			if err := json.Unmarshal([]byte(row.value), &snapshot); err != nil {
				report.Warnings = append(report.Warnings, fmt.Sprintf("service_state %s: unparsable owner watch snapshot; dropped: %v", row.key, err))
				continue
			}
			ownerWatch[owner] = snapshot
		}
	}
	if pausedSeen {
		if err := dst.SaveSettings(state.Settings{Paused: paused}); err != nil {
			return err
		}
	}
	if len(ownerWatch) > 0 {
		if err := dst.SaveWatchCache(state.WatchCache{OwnerWatch: ownerWatch}); err != nil {
			return err
		}
	}
	return nil
}
