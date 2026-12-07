package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const SchemaVersion = 13

var ErrSchemaTooNew = errors.New("database schema is too new")

type DB struct {
	sql *sql.DB
}

func sqliteDSN(path string) string {
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(NORMAL)")
	query.Add("_pragma", "foreign_keys(1)")
	query.Add("_txlock", "immediate")
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: query.Encode()}
	return u.String()
}

func Open() (*DB, error) {
	cache, err := CacheDir()
	if err != nil {
		return nil, err
	}
	state, err := StateDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(state, "margo.db")
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		file, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	sqlDB, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		return nil, err
	}
	db := &DB{sql: sqlDB}
	if err := db.migrate(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := db.importLegacyDrafts(cache); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(dbPath+suffix, 0o600)
	}
	return db, nil
}

func (db *DB) Close() error {
	return db.sql.Close()
}

func (db *DB) CurrentSchemaVersion() (int, error) {
	var version int
	err := db.sql.QueryRow(`SELECT version FROM schema_version LIMIT 1`).Scan(&version)
	return version, err
}

var migrations = []func(*sql.Tx) error{
	migrateV1,
	migrateV2,
	migrateV3,
	migrateV4,
	migrateV5,
	migrateV6,
	migrateV7,
	migrateV8,
	migrateV9,
	migrateV10,
	migrateV11,
	migrateV12,
	migrateV13,
}

func schemaVersionTx(tx *sql.Tx) (int, error) {
	var version int
	err := tx.QueryRow(`SELECT version FROM schema_version LIMIT 1`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return version, nil
}

func schemaVersionError(version int) error {
	if version > SchemaVersion {
		return fmt.Errorf("%w: database schema version %d is newer than supported version %d; upgrade margo / margo-tray", ErrSchemaTooNew, version, SchemaVersion)
	}
	if version < 0 {
		return fmt.Errorf("invalid database schema version %d", version)
	}
	return nil
}

func sqliteBusy(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_BUSY
}

func (db *DB) beginMigrationTx() (*sql.Tx, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		tx, err := db.sql.Begin()
		if err == nil || !sqliteBusy(err) {
			return tx, err
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (db *DB) migrate() error {
	for next := 1; next <= SchemaVersion; next++ {
		if next > len(migrations) {
			return fmt.Errorf("missing migration for schema version %d", next)
		}
		tx, err := db.beginMigrationTx()
		if err != nil {
			return fmt.Errorf("begin migration transaction for schema version %d: %w", next, err)
		}
		if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS schema_version(version INTEGER NOT NULL)`); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("create schema version table for migration %d: %w", next, err)
		}
		version, err := schemaVersionTx(tx)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := schemaVersionError(version); err != nil {
			_ = tx.Rollback()
			return err
		}
		if version >= next {
			if err := tx.Commit(); err != nil {
				return err
			}
			continue
		}
		if err := migrations[next-1](tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.Exec(`DELETE FROM schema_version`); err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.Exec(`INSERT INTO schema_version(version) VALUES (?)`, next); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func migrateV1(tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE drafts(
			id TEXT PRIMARY KEY,
			owner TEXT,
			repo TEXT,
			number INTEGER,
			head_sha TEXT,
			status TEXT NOT NULL,
			posting INTEGER NOT NULL DEFAULT 0,
			posting_at INTEGER,
			created_at INTEGER NOT NULL,
			data TEXT NOT NULL
		)`,
		`CREATE INDEX drafts_owner_repo_number ON drafts(owner, repo, number)`,
		`CREATE TABLE jobs(
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			repo TEXT NOT NULL,
			number INTEGER NOT NULL,
			head_sha TEXT,
			status TEXT NOT NULL,
			stage TEXT,
			attempts INTEGER NOT NULL DEFAULT 0,
			not_before INTEGER,
			cancel_requested INTEGER NOT NULL DEFAULT 0,
			pid INTEGER,
			heartbeat_at INTEGER,
			model TEXT,
			model_source TEXT,
			error TEXT,
			draft_id TEXT,
			log_dir TEXT,
			created_at INTEGER NOT NULL,
			started_at INTEGER,
			finished_at INTEGER
		)`,
		`CREATE UNIQUE INDEX jobs_active_service ON jobs(repo, number) WHERE kind != 'direct' AND status IN ('queued','running')`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

func migrateV2(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE drafts ADD COLUMN posting_token TEXT`)
	return err
}

func migrateV3(tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE pulls(
			repo TEXT NOT NULL,
			number INTEGER NOT NULL,
			title TEXT,
			author TEXT,
			author_association TEXT,
			html_url TEXT,
			head_sha TEXT,
			head_seen_at INTEGER,
			draft INTEGER,
			tracked INTEGER NOT NULL DEFAULT 0,
			eligible INTEGER NOT NULL DEFAULT 0,
			state TEXT NOT NULL,
			updated_at INTEGER,
			PRIMARY KEY(repo, number)
		)`,
		`CREATE TABLE etags(repo TEXT PRIMARY KEY, cache TEXT NOT NULL)`,
		`CREATE TABLE service_state(key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`ALTER TABLE jobs ADD COLUMN request TEXT`,
		`DROP INDEX jobs_active_service`,
		`CREATE UNIQUE INDEX jobs_queued_service ON jobs(repo, number) WHERE kind != 'direct' AND status = 'queued'`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

func migrateV4(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE pr_findings(
		repo TEXT NOT NULL,
		number INTEGER NOT NULL,
		finding_id TEXT NOT NULL,
		finding TEXT NOT NULL,
		status TEXT NOT NULL,
		comment_id INTEGER,
		posted_draft_id TEXT,
		last_checked_head TEXT,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY(repo, number, finding_id)
	)`)
	return err
}

func migrateV5(tx *sql.Tx) error {
	statements := []string{
		`CREATE INDEX IF NOT EXISTS drafts_lookup_status ON drafts(owner, repo, number, status, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS jobs_repo_number_head_status ON jobs(repo, number, head_sha, status)`,
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrateV6(tx *sql.Tx) error {
	statements := []string{
		`CREATE INDEX IF NOT EXISTS jobs_status_kind_not_before_id ON jobs(status, kind, not_before, id)`,
		`CREATE INDEX IF NOT EXISTS jobs_kind_started_at ON jobs(kind, started_at) WHERE started_at IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS jobs_direct_running_heartbeat ON jobs(status, kind, heartbeat_at) WHERE kind = 'direct' AND status = 'running'`,
		`CREATE INDEX IF NOT EXISTS pulls_tracked_state_repo_number ON pulls(tracked, state, repo, number)`,
		`CREATE INDEX IF NOT EXISTS pulls_state_repo_number ON pulls(state, repo, number)`,
		`CREATE INDEX IF NOT EXISTS drafts_created_at_id ON drafts(created_at DESC, id ASC)`,
		`INSERT OR IGNORE INTO service_state(key, value) VALUES ('jobs_version', '1')`,
		`INSERT OR IGNORE INTO service_state(key, value) VALUES ('pulls_version', '1')`,
		`INSERT OR IGNORE INTO service_state(key, value) VALUES ('drafts_version', '1')`,
		`CREATE TRIGGER IF NOT EXISTS jobs_version_ai AFTER INSERT ON jobs BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'jobs_version';
		END`,
		`CREATE TRIGGER IF NOT EXISTS jobs_version_au AFTER UPDATE ON jobs BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'jobs_version';
		END`,
		`CREATE TRIGGER IF NOT EXISTS jobs_version_ad AFTER DELETE ON jobs BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'jobs_version';
		END`,
		`CREATE TRIGGER IF NOT EXISTS pulls_version_ai AFTER INSERT ON pulls BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'pulls_version';
		END`,
		`CREATE TRIGGER IF NOT EXISTS pulls_version_au AFTER UPDATE ON pulls BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'pulls_version';
		END`,
		`CREATE TRIGGER IF NOT EXISTS pulls_version_ad AFTER DELETE ON pulls BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'pulls_version';
		END`,
		`CREATE TRIGGER IF NOT EXISTS drafts_version_ai AFTER INSERT ON drafts BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'drafts_version';
		END`,
		`CREATE TRIGGER IF NOT EXISTS drafts_version_au AFTER UPDATE ON drafts BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'drafts_version';
		END`,
		`CREATE TRIGGER IF NOT EXISTS drafts_version_ad AFTER DELETE ON drafts BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'drafts_version';
		END`,
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrateV7(tx *sql.Tx) error {
	statements := []string{
		`ALTER TABLE jobs ADD COLUMN publish_status TEXT NOT NULL DEFAULT 'none'`,
		`ALTER TABLE jobs ADD COLUMN publish_error TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE jobs ADD COLUMN publish_warnings TEXT NOT NULL DEFAULT '[]'`,
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrateV8(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE jobs ADD COLUMN stage_changed_at INTEGER`)
	return err
}

func migrateV9(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE pr_findings ADD COLUMN last_review_id INTEGER NOT NULL DEFAULT 0`)
	return err
}

func migrateV10(tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE watch_attempts(id INTEGER PRIMARY KEY, job_id INTEGER NOT NULL, started_at INTEGER NOT NULL)`,
		`CREATE INDEX watch_attempts_started ON watch_attempts(started_at)`,
		`INSERT INTO watch_attempts(job_id, started_at) SELECT id, started_at FROM jobs WHERE kind = 'watch' AND started_at IS NOT NULL`,
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrateV11(tx *sql.Tx) error {
	columns := []string{
		`ALTER TABLE jobs ADD COLUMN usage_uncached_input INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN usage_cache_read INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN usage_cache_write INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN usage_output INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN usage_reasoning INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN usage_recorded INTEGER NOT NULL DEFAULT 0`,
	}
	for _, stmt := range columns {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return backfillJobUsage(tx)
}

// migrateV12 re-runs the usage backfill: v11 decoded usage.json without
// field tags and lost the input and cache token counts.
func migrateV12(tx *sql.Tx) error {
	return backfillJobUsage(tx)
}

// migrateV13 adds the durable per-job local-resource footprint columns.
func migrateV13(tx *sql.Tx) error {
	columns := []string{
		`ALTER TABLE jobs ADD COLUMN perf_subprocs INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_subproc_cpu_ms INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_peak_subprocs INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_tool_calls INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_tool_ms INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_samples INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_sys_cpu_sum REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_sys_cpu_peak REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_margo_cpu_peak REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN perf_recorded INTEGER NOT NULL DEFAULT 0`,
	}
	for _, stmt := range columns {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func backfillJobUsage(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, log_dir FROM jobs WHERE log_dir IS NOT NULL AND log_dir != ''`)
	if err != nil {
		return err
	}
	type usageRow struct {
		id     int64
		logDir string
	}
	var pending []usageRow
	for rows.Next() {
		var r usageRow
		if err := rows.Scan(&r.id, &r.logDir); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, r := range pending {
		usage, ok := readUsageJSON(r.logDir)
		if !ok {
			continue
		}
		if _, err := tx.Exec(`UPDATE jobs SET usage_uncached_input = ?, usage_cache_read = ?, usage_cache_write = ?, usage_output = ?, usage_reasoning = ?, usage_recorded = 1 WHERE id = ?`,
			usage.UncachedInput, usage.CacheRead, usage.CacheWrite, usage.Output, usage.Reasoning, r.id); err != nil {
			return err
		}
	}
	return nil
}

var renameDir = os.Rename

func (db *DB) importLegacyDrafts(cache string) error {
	dir := filepath.Join(cache, "drafts")
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	migrated := filepath.Join(cache, "drafts.migrated")
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var draft Draft
		if err := json.Unmarshal(data, &draft); err != nil {
			continue
		}
		if draft.ID == "" {
			draft.ID = strings.TrimSuffix(entry.Name(), ".json")
		}
		if validDraftID(draft.ID) != nil {
			continue
		}
		normalizeDraftStatus(&draft)
		if draft.CreatedAt.IsZero() {
			if info, err := entry.Info(); err == nil {
				draft.CreatedAt = info.ModTime()
			} else {
				draft.CreatedAt = time.Now()
			}
		}
		canonical, err := json.Marshal(draft)
		if err != nil {
			continue
		}
		tx, err := db.sql.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO drafts(id, owner, repo, number, head_sha, status, created_at, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING`,
			draft.ID, strings.ToLower(draft.Owner), strings.ToLower(draft.Repo), draft.Number, draft.HeadSHA, draft.Status, draft.CreatedAt.UnixMilli(), string(canonical)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := os.MkdirAll(migrated, 0o755); err == nil {
			_ = renameDir(path, filepath.Join(migrated, entry.Name()))
		}
	}
	remaining, err := os.ReadDir(dir)
	if err == nil && len(remaining) == 0 {
		_ = os.Remove(dir)
	}
	return nil
}
