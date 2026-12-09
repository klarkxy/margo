// Package legacy imports the legacy SQLite store (schema versions 1..13) into
// the file-based state store. The database is opened strictly read-only; a
// running service is never disturbed.
//
// Opening a WAL-mode database never writes durable content through a
// read-only connection: the database file and any write-ahead log stay
// byte-identical. SQLite may still create the ephemeral -shm/-wal sidecar
// files when they are missing (the wal stays empty; the shm is the derived
// wal-index) — this is inherent to WAL and is what the live service already
// has in place. When the directory is read-only and no non-empty -wal exists,
// Import falls back to immutable=1.
package legacy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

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

// readOnlyDSN resolves path to an absolute path and builds a SQLite URI that
// opens the database read-only. Unlike the old runtime DSN it sets no journal
// or synchronous pragmas and never migrates: the file must not be modified.
func readOnlyDSN(path string, immutable bool) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve legacy db path %q: %w", path, err)
	}
	return formatReadOnlyURI(abs, immutable), nil
}

func formatReadOnlyURI(abs string, immutable bool) string {
	query := url.Values{}
	query.Add("mode", "ro")
	if immutable {
		query.Add("immutable", "1")
	}
	query.Add("_pragma", "busy_timeout(5000)")
	slash := filepath.ToSlash(abs)
	if strings.HasPrefix(slash, "//") {
		// Windows UNC path //server/share/... -> file:////server/share/...
		// keeping an empty URI authority so SQLite parses the UNC path.
		encoded := (&url.URL{Path: slash}).EscapedPath()
		return "file://" + encoded + "?" + query.Encode()
	}
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: query.Encode()}
	return u.String()
}

func isReadOnlyOrCantOpen(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	code := se.Code() & 0xff
	return code == sqlite3.SQLITE_READONLY || code == sqlite3.SQLITE_CANTOPEN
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

type legacySnapshot struct {
	version      int
	drafts       []draftRow
	findings     []findingRow
	jobs         []jobRow
	serviceState []stateRow
	counts       map[string]int
	trackedPulls map[state.PRKey]bool
}

func readLegacyDB(ctx context.Context, dbPath string, report *Report) (legacySnapshot, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		return legacySnapshot{}, fmt.Errorf("stat legacy database: %w", err)
	}
	if info.IsDir() {
		return legacySnapshot{}, fmt.Errorf("legacy database path %s is a directory", dbPath)
	}
	warnLen := len(report.Warnings)
	snap, err := readLegacySnapshot(ctx, dbPath, false, report)
	if err == nil || !isReadOnlyOrCantOpen(err) {
		return snap, err
	}
	walPath := dbPath + "-wal"
	walInfo, walErr := os.Stat(walPath)
	if walErr == nil && walInfo.Size() > 0 {
		return legacySnapshot{}, fmt.Errorf("legacy WAL database %s has uncheckpointed -wal (%d bytes) and cannot be opened read-only without write access to create -shm; make the directory writable or checkpoint the database first: %w", dbPath, walInfo.Size(), err)
	}
	if walErr != nil && !errors.Is(walErr, os.ErrNotExist) {
		return legacySnapshot{}, fmt.Errorf("stat legacy -wal for %s: %w (read-only open failed: %v)", dbPath, walErr, err)
	}
	report.Warnings = report.Warnings[:warnLen]
	return readLegacySnapshot(ctx, dbPath, true, report)
}

func readLegacySnapshot(ctx context.Context, dbPath string, immutable bool, report *Report) (legacySnapshot, error) {
	dsn, err := readOnlyDSN(dbPath, immutable)
	if err != nil {
		return legacySnapshot{}, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return legacySnapshot{}, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = db.Close()
		}
	}()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return legacySnapshot{}, fmt.Errorf("begin read transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	tables, err := listTables(ctx, tx)
	if err != nil {
		return legacySnapshot{}, err
	}
	version, err := readSchemaVersion(ctx, tx, tables, dbPath, report)
	if err != nil {
		return legacySnapshot{}, err
	}
	drafts, err := readDrafts(ctx, tx, tables)
	if err != nil {
		return legacySnapshot{}, err
	}
	findings, err := readFindings(ctx, tx, tables)
	if err != nil {
		return legacySnapshot{}, err
	}
	jobs, err := readJobs(ctx, tx, tables)
	if err != nil {
		return legacySnapshot{}, err
	}
	serviceState, err := readServiceState(ctx, tx, tables)
	if err != nil {
		return legacySnapshot{}, err
	}
	counts := map[string]int{}
	for _, table := range []string{"pulls", "etags", "watch_attempts"} {
		if !tables[table] {
			counts[table] = 0
			continue
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM `+table).Scan(&count); err != nil {
			return legacySnapshot{}, fmt.Errorf("count %s: %w", table, err)
		}
		counts[table] = count
	}
	trackedPulls, err := readTrackedPulls(ctx, tx, tables)
	if err != nil {
		return legacySnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return legacySnapshot{}, err
	}
	committed = true
	closed = true
	if err := db.Close(); err != nil {
		return legacySnapshot{}, fmt.Errorf("close legacy database: %w", err)
	}
	return legacySnapshot{
		version:      version,
		drafts:       drafts,
		findings:     findings,
		jobs:         jobs,
		serviceState: serviceState,
		counts:       counts,
		trackedPulls: trackedPulls,
	}, nil
}

func hasNonInternalTables(tables map[string]bool, ignore string) bool {
	for name := range tables {
		if name == ignore || strings.HasPrefix(name, "sqlite_") {
			continue
		}
		return true
	}
	return false
}

func readSchemaVersion(ctx context.Context, tx *sql.Tx, tables map[string]bool, dbPath string, report *Report) (int, error) {
	if !tables["schema_version"] {
		if !hasNonInternalTables(tables, "") {
			report.Warnings = append(report.Warnings, "legacy database has no schema_version table; importing as empty legacy state")
			return 0, nil
		}
		return 0, fmt.Errorf("read schema version: %s has no schema_version table", dbPath)
	}
	var version int
	err := tx.QueryRowContext(ctx, `SELECT version FROM schema_version LIMIT 1`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		if !hasNonInternalTables(tables, "schema_version") {
			report.Warnings = append(report.Warnings, "legacy database schema_version table is empty; importing as empty legacy state")
			return 0, nil
		}
		return 0, fmt.Errorf("read schema version: schema_version table is empty")
	}
	if err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	if version < 0 || version > SchemaVersion {
		return 0, fmt.Errorf("unsupported schema version %d, supported versions are 1..%d", version, SchemaVersion)
	}
	if version == 0 && !hasNonInternalTables(tables, "schema_version") {
		report.Warnings = append(report.Warnings, "legacy database has schema version 0; importing as empty legacy state")
	}
	return version, nil
}

// Import copies the durable facts of the legacy database at dbPath into dst.
// dst must be empty of PR documents, attempt files, settings, watch cache, and
// prior import provenance. now is the import time, used as the finish time of
// interrupted jobs and in the provenance.
func Import(ctx context.Context, dbPath string, dst *state.Store, now time.Time) (Report, error) {
	report := newReport()
	snap, err := readLegacyDB(ctx, dbPath, &report)
	if err != nil {
		return report, err
	}

	report.Rows["drafts"] = len(snap.drafts)
	report.Rows["pr_findings"] = len(snap.findings)
	report.Rows["jobs"] = len(snap.jobs)
	report.Rows["service_state"] = len(snap.serviceState)
	report.Rows["pulls"] = snap.counts["pulls"]
	report.Rows["etags"] = snap.counts["etags"]
	report.Rows["watch_attempts"] = snap.counts["watch_attempts"]
	report.PullsDropped = snap.counts["pulls"]
	report.EtagsDropped = snap.counts["etags"]
	report.WatchAttemptsDropped = snap.counts["watch_attempts"]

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

	for _, row := range snap.drafts {
		draft, ok := decodeDraft(row, &report)
		if !ok {
			continue
		}
		key := state.NewPRKey(draft.Owner, draft.Repo, draft.Number)
		if err := state.ValidatePRKey(key); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("draft %s: %v; row skipped", row.id, err))
			continue
		}
		if row.posting {
			report.PostingClaimsDropped++
		}
		d := doc(key)
		d.Drafts = append(d.Drafts, draft)
		report.DraftsImported[draft.Status]++
	}

	findingsByPR := map[state.PRKey]map[string]state.FindingEntry{}
	for _, row := range snap.findings {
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
		if err := state.ValidatePRKey(key); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("pr_findings %s#%d %s: %v; row skipped", row.repo, row.number, row.findingID, err))
			continue
		}
		byID := findingsByPR[key]
		if byID == nil {
			byID = map[string]state.FindingEntry{}
			findingsByPR[key] = byID
		}
		if prev, dup := byID[entry.Finding.ID]; dup {
			report.Warnings = append(report.Warnings, fmt.Sprintf("pr_findings %s %s: duplicate finding differing only in repo case; keeping newer entry", key, entry.Finding.ID))
			if findingEntryNewer(entry, prev) {
				byID[entry.Finding.ID] = entry
			}
			continue
		}
		byID[entry.Finding.ID] = entry
	}
	for key, byID := range findingsByPR {
		d := doc(key)
		for _, entry := range byID {
			d.Findings = append(d.Findings, entry)
			report.FindingsImported[entry.Status]++
		}
	}

	events, requests := convertJobs(snap.jobs, now, &report)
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
	for key := range snap.trackedPulls {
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

	if err := importServiceState(snap.serviceState, dst, &report); err != nil {
		return report, err
	}

	provenance, err := json.MarshalIndent(map[string]any{
		"from":           dbPath,
		"schema_version": snap.version,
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

func findingEntryNewer(a, b state.FindingEntry) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	return a.LastReviewID > b.LastReviewID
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
	for _, name := range []string{"settings.json", "watch-cache.json", "legacy-import.json"} {
		path := filepath.Join(dst.Dir(), name)
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("destination %s already holds %s", dst.Dir(), name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func listTables(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return nil, fmt.Errorf("inspect sqlite_master: %w", err)
	}
	defer func() { _ = rows.Close() }()
	tables := map[string]bool{}
	err = scanRows(rows, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		tables[name] = true
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("inspect sqlite_master: %w", err)
	}
	return tables, nil
}

func tableColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, fmt.Errorf("inspect columns of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	err = scanRows(rows, func(rows *sql.Rows) error {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		cols[strings.ToLower(name)] = true
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("inspect columns of %s: %w", table, err)
	}
	return cols, nil
}

func colOrDefault(cols map[string]bool, name, fallback string) string {
	if cols[name] {
		return name
	}
	return fallback
}

func colOrCoalesce(cols map[string]bool, name, fallback string) string {
	if cols[name] {
		return "COALESCE(" + name + ", " + fallback + ")"
	}
	return fallback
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

func readDrafts(ctx context.Context, tx *sql.Tx, tables map[string]bool) ([]draftRow, error) {
	if !tables["drafts"] {
		return nil, nil
	}
	cols, err := tableColumns(ctx, tx, "drafts")
	if err != nil {
		return nil, err
	}
	query := "SELECT " + strings.Join([]string{
		colOrCoalesce(cols, "id", "''"),
		colOrCoalesce(cols, "data", "''"),
		colOrCoalesce(cols, "status", "''"),
		colOrCoalesce(cols, "posting", "0"),
	}, ", ") + " FROM drafts"
	if cols["created_at"] && cols["id"] {
		query += " ORDER BY created_at, id"
	} else if cols["id"] {
		query += " ORDER BY id"
	}
	rows, err := tx.QueryContext(ctx, query)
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

func readFindings(ctx context.Context, tx *sql.Tx, tables map[string]bool) ([]findingRow, error) {
	if !tables["pr_findings"] {
		return nil, nil
	}
	cols, err := tableColumns(ctx, tx, "pr_findings")
	if err != nil {
		return nil, err
	}
	query := "SELECT " + strings.Join([]string{
		colOrCoalesce(cols, "repo", "''"),
		colOrCoalesce(cols, "number", "0"),
		colOrCoalesce(cols, "finding_id", "''"),
		colOrCoalesce(cols, "finding", "''"),
		colOrCoalesce(cols, "status", "''"),
		colOrDefault(cols, "comment_id", "NULL"),
		colOrDefault(cols, "posted_draft_id", "NULL"),
		colOrDefault(cols, "last_checked_head", "NULL"),
		colOrCoalesce(cols, "updated_at", "0"),
		colOrCoalesce(cols, "last_review_id", "0"),
	}, ", ") + " FROM pr_findings ORDER BY repo, number, finding_id"
	rows, err := tx.QueryContext(ctx, query)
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

func readJobs(ctx context.Context, tx *sql.Tx, tables map[string]bool) ([]jobRow, error) {
	if !tables["jobs"] {
		return nil, nil
	}
	cols, err := tableColumns(ctx, tx, "jobs")
	if err != nil {
		return nil, err
	}
	selectCols := []string{
		colOrCoalesce(cols, "id", "0"),
		colOrCoalesce(cols, "kind", "''"),
		colOrCoalesce(cols, "repo", "''"),
		colOrCoalesce(cols, "number", "0"),
		colOrDefault(cols, "head_sha", "NULL"),
		colOrCoalesce(cols, "status", "''"),
		colOrDefault(cols, "stage", "NULL"),
		colOrDefault(cols, "error", "NULL"),
		colOrDefault(cols, "model", "NULL"),
		colOrDefault(cols, "model_source", "NULL"),
		colOrDefault(cols, "draft_id", "NULL"),
		colOrDefault(cols, "log_dir", "NULL"),
		colOrCoalesce(cols, "created_at", "0"),
		colOrDefault(cols, "started_at", "NULL"),
		colOrDefault(cols, "finished_at", "NULL"),
		colOrDefault(cols, "request", "NULL"),
		colOrCoalesce(cols, "publish_status", "'none'"),
		colOrCoalesce(cols, "publish_error", "''"),
		colOrCoalesce(cols, "publish_warnings", "'[]'"),
		colOrCoalesce(cols, "usage_uncached_input", "0"),
		colOrCoalesce(cols, "usage_cache_read", "0"),
		colOrCoalesce(cols, "usage_cache_write", "0"),
		colOrCoalesce(cols, "usage_output", "0"),
		colOrCoalesce(cols, "usage_reasoning", "0"),
		colOrCoalesce(cols, "usage_recorded", "0"),
		colOrCoalesce(cols, "perf_subprocs", "0"),
		colOrCoalesce(cols, "perf_subproc_cpu_ms", "0"),
		colOrCoalesce(cols, "perf_peak_subprocs", "0"),
		colOrCoalesce(cols, "perf_tool_calls", "0"),
		colOrCoalesce(cols, "perf_tool_ms", "0"),
		colOrCoalesce(cols, "perf_samples", "0"),
		colOrCoalesce(cols, "perf_sys_cpu_sum", "0.0"),
		colOrCoalesce(cols, "perf_sys_cpu_peak", "0.0"),
		colOrCoalesce(cols, "perf_margo_cpu_peak", "0.0"),
		colOrCoalesce(cols, "perf_recorded", "0"),
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(selectCols, ", ")+" FROM jobs ORDER BY id")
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

func readServiceState(ctx context.Context, tx *sql.Tx, tables map[string]bool) ([]stateRow, error) {
	if !tables["service_state"] {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM service_state ORDER BY key`)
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

func readTrackedPulls(ctx context.Context, tx *sql.Tx, tables map[string]bool) (map[state.PRKey]bool, error) {
	out := map[state.PRKey]bool{}
	if !tables["pulls"] {
		return out, nil
	}
	cols, err := tableColumns(ctx, tx, "pulls")
	if err != nil {
		return nil, err
	}
	if !cols["tracked"] || !cols["repo"] || !cols["number"] {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT repo, number FROM pulls WHERE tracked != 0`)
	if err != nil {
		return nil, fmt.Errorf("read pulls: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var repo string
		var number int
		if err := rows.Scan(&repo, &number); err != nil {
			return nil, err
		}
		owner, name, valid := splitFullName(repo)
		if !valid {
			continue
		}
		key := state.NewPRKey(owner, name, number)
		if state.ValidatePRKey(key) == nil {
			out[key] = true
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
	if row.status != "" && row.status != draft.Status {
		report.Warnings = append(report.Warnings, fmt.Sprintf("draft %s: status column %q disagrees with data status %q; using the column", row.id, row.status, draft.Status))
		draft.Status = row.status
	}
	return draft, true
}

// decodeFinding replicates store.scanPRFinding and converts the millisecond
// updated_at column.
func decodeFinding(row findingRow, report *Report) (state.FindingEntry, bool) {
	var entry state.FindingEntry
	if err := json.Unmarshal([]byte(row.finding), &entry.Finding); err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("pr_findings %s#%d %s: unparsable finding; row skipped: %v", row.repo, row.number, row.findingID, err))
		return state.FindingEntry{}, false
	}
	if entry.Finding.ID == "" {
		entry.Finding.ID = row.findingID
	}
	entry.Repo = strings.ToLower(row.repo)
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
// or attempt lifecycle events, in job id order.
func convertJobs(jobs []jobRow, now time.Time, report *Report) ([]state.AttemptEvent, map[state.PRKey]*state.Request) {
	var events []state.AttemptEvent
	candidates := map[state.PRKey][]jobRow{}
	for _, job := range jobs {
		owner, repo, valid := splitFullName(job.repo)
		if !valid {
			report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: invalid repo %q; row skipped", job.id, job.repo))
			continue
		}
		key := state.NewPRKey(owner, repo, job.number)
		if err := state.ValidatePRKey(key); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: %v; row skipped", job.id, err))
			continue
		}
		if job.kind == jobKindQueued && job.status == jobStatusQueued {
			// Legacy RetryJob reset status to queued without clearing started_at,
			// so a queued manual job always becomes a pending PRDoc.Request.
			candidates[key] = append(candidates[key], job)
			if !job.startedAt.Valid {
				continue
			}
		}
		if !job.startedAt.Valid {
			switch {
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
		report.JobsStarted++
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
	case jobStatusError:
		outcome = state.OutcomeFailed
	case jobStatusCanceled, jobStatusDiscarded:
		outcome = state.OutcomeStopped
	case jobStatusRunning, jobStatusQueued:
		outcome = state.OutcomeInterrupted
	default:
		outcome = state.OutcomeFailed
		report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: unknown status %q; outcome recorded as failed", job.id, job.status))
	}
	var finishedAt time.Time
	switch {
	case job.status == jobStatusDiscarded:
		// Legacy DiscardJob overwrote finished_at with discard time; clamp
		// duration to zero so unreliable timestamps never skew metrics.
		finishedAt = started.At
	case job.status == jobStatusRunning:
		finishedAt = now
	case job.finishedAt.Valid:
		finishedAt = millis(job.finishedAt.Int64)
	default:
		finishedAt = started.At
		report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: status %q has no finished_at; using started_at", job.id, job.status))
	}
	if finishedAt.Before(started.At) {
		report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: finished_at %s is before started_at %s; clamping to started_at", job.id, finishedAt.Format(time.RFC3339Nano), started.At.Format(time.RFC3339Nano)))
		finishedAt = started.At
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
	if job.publishWarnings != "" {
		if err := json.Unmarshal([]byte(job.publishWarnings), &warnings); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("job %d: unparsable publish warnings; dropped: %v", job.id, err))
		} else {
			legacy.PublishWarnings = warnings
		}
	}
	finished.Legacy = legacy
	report.AttemptsByOutcome[outcome]++
	report.AttemptsByLegacyStatus[job.status]++
	out := []state.AttemptEvent{started, finished}
	if job.publishStatus != "" && job.publishStatus != jobPublishNone {
		pub := &state.Publication{
			Status:   job.publishStatus,
			Error:    job.publishError,
			Warnings: warnings,
		}
		out = append(out, state.AttemptEvent{
			Ev:      state.EvPublished,
			ID:      id,
			At:      finishedAt,
			DraftID: nullValue(job.draftID),
			Publish: pub,
		})
	}
	return out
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
			owner := strings.ToLower(strings.TrimPrefix(row.key, "owner_watch:"))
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
