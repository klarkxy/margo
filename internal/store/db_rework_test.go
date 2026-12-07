package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestOpenUpgradesV1DatabaseToV2(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(cache, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", sqliteDSN(filepath.Join(state, "margo.db")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE schema_version(version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateV1(tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_version(version) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.sql.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion {
		t.Fatalf("version %d", version)
	}
	var column string
	err = db.sql.QueryRow(`SELECT name FROM pragma_table_info('drafts') WHERE name = 'posting_token'`).Scan(&column)
	if err != nil || column != "posting_token" {
		t.Fatalf("posting_token column missing: %q %v", column, err)
	}
}

func TestOpenParallelFreshCacheDir(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := Open()
			if err != nil {
				errs <- err
				return
			}
			errs <- db.Close()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestLegacyImportRenameFailureDoesNotBlockOpen(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cache, "drafts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `{"id":"legacy-open","owner":"O","repo":"R","number":1,"head_sha":"abcdef1","created_at":"2026-01-02T03:04:05Z","findings":[]}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "legacy-open.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRename := renameDir
	renameDir = func(string, string) error { return errors.New("injected rename failure") }
	defer func() { renameDir = oldRename }()
	db, err := Open()
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open()
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer db.Close()
	drafts, err := db.ListDrafts()
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 || drafts[0].ID != "legacy-open" {
		t.Fatalf("drafts %#v", drafts)
	}
}

func TestSaveDraftDoesNotChangeExistingDraftStatus(t *testing.T) {
	db, _ := openTestDB(t)
	first := testDraft()
	if err := db.SaveDraft(&first); err != nil {
		t.Fatal(err)
	}
	second := first
	second.ID = ""
	if err := db.SaveDraft(&second); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.LoadDraft(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != DraftStale {
		t.Fatalf("setup status %q", loaded.Status)
	}
	first.Status = DraftOpen
	first.Title = "updated"
	if err := db.SaveDraft(&first); err != nil {
		t.Fatal(err)
	}
	loaded, err = db.LoadDraft(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != DraftStale || loaded.Title != "updated" {
		t.Fatalf("existing status changed or data not updated: %#v", loaded)
	}
	var columnStatus string
	if err := db.sql.QueryRow(`SELECT status FROM drafts WHERE id = ?`, first.ID).Scan(&columnStatus); err != nil {
		t.Fatal(err)
	}
	if columnStatus != DraftStale {
		t.Fatalf("status column %q", columnStatus)
	}
}

func TestClaimTokensProtectReleaseAndExpireAfterFiveMinutes(t *testing.T) {
	db, _ := openTestDB(t)
	d := testDraft()
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token1, err := db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(token1) != 32 {
		t.Fatalf("token %q length", token1)
	}
	if err := db.ReleaseDraft(d.ID, "wrong-token"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ClaimDraft(d.ID); !errors.Is(err, ErrDraftBusy) {
		t.Fatalf("wrong token released claim: %v", err)
	}
	if _, err := db.sql.Exec(`UPDATE drafts SET posting_at = ? WHERE id = ?`, time.Now().Add(-6*time.Minute).UnixMilli(), d.ID); err != nil {
		t.Fatal(err)
	}
	_, token2, err := db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatalf("expired claim was not reclaimable: %v", err)
	}
	if token2 == token1 {
		t.Fatal("reclaim reused token")
	}
	if err := db.ReleaseDraft(d.ID, token1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ClaimDraft(d.ID); !errors.Is(err, ErrDraftBusy) {
		t.Fatalf("old token released replacement claim: %v", err)
	}
	if _, err := db.sql.Exec(`UPDATE drafts SET posting_at = 123 WHERE id = ?`, d.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.RenewClaim(d.ID, "wrong-token"); err == nil {
		t.Fatal("wrong token renewed without error")
	}
	var postingAt int64
	if err := db.sql.QueryRow(`SELECT posting_at FROM drafts WHERE id = ?`, d.ID).Scan(&postingAt); err != nil {
		t.Fatal(err)
	}
	if postingAt != 123 {
		t.Fatalf("wrong token renewed claim: %d", postingAt)
	}
	if err := db.RenewClaim(d.ID, token2); err != nil {
		t.Fatal(err)
	}
	if err := db.sql.QueryRow(`SELECT posting_at FROM drafts WHERE id = ?`, d.ID).Scan(&postingAt); err != nil {
		t.Fatal(err)
	}
	if postingAt == 123 {
		t.Fatal("correct token did not renew claim")
	}
	if err := db.ReleaseDraft(d.ID, token2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ClaimDraft(d.ID); err != nil {
		t.Fatalf("correct token did not release claim: %v", err)
	}
}

func TestDiscardDraftBusyAndDiscardedErrors(t *testing.T) {
	db, _ := openTestDB(t)
	d := testDraft()
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardDraft(d.ID); !errors.Is(err, ErrDraftBusy) {
		t.Fatalf("discard claimed draft error %v", err)
	}
	if err := db.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardDraft(d.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardDraft(d.ID); !errors.Is(err, ErrDraftNotOpen) {
		t.Fatalf("second discard error %v", err)
	}
}

func TestDiscardDraftWithIntentReportsActiveLeaseFirst(t *testing.T) {
	db, _ := openTestDB(t)
	d := testDraft()
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginPublish(d.ID, token, PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardDraft(d.ID); !errors.Is(err, ErrDraftBusy) {
		t.Fatalf("discard during active lease: %v", err)
	}
	if _, err := db.sql.Exec(`UPDATE drafts SET posting_at = ? WHERE id = ?`, time.Now().Add(-6*time.Minute).UnixMilli(), d.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardDraft(d.ID); !errors.Is(err, ErrPublishPending) {
		t.Fatalf("discard after lease expiry: %v", err)
	}
}

func TestMarkDraftStaleOnlyFromOpen(t *testing.T) {
	db, _ := openTestDB(t)
	d := testDraft()
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDraftStale(d.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != DraftStale {
		t.Fatalf("status %q", loaded.Status)
	}
	if err := db.MarkDraftStale(d.ID); err != nil {
		t.Fatalf("stale draft should be a no-op: %v", err)
	}
	if err := db.MarkDraftPosted(d.ID, PostRecord{ReviewID: 1, HTMLURL: "url", PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDraftStale(d.ID); err != nil {
		t.Fatalf("posted draft should be a no-op: %v", err)
	}
	loaded, err = db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != DraftPosted {
		t.Fatalf("posted status changed to %q", loaded.Status)
	}
}

func TestDiscardDraftReclaimsExpiredClaim(t *testing.T) {
	db, _ := openTestDB(t)
	d := testDraft()
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	expired := time.Now().Add(-6 * time.Minute).UnixMilli()
	if _, err := db.sql.Exec(`UPDATE drafts SET posting_at = ? WHERE id = ?`, expired, d.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardDraft(d.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != DraftDiscarded {
		t.Fatalf("status %q", loaded.Status)
	}
	var posting int
	var postingAt sql.NullInt64
	var postingToken sql.NullString
	if err := db.sql.QueryRow(`SELECT posting, posting_at, posting_token FROM drafts WHERE id = ?`, d.ID).Scan(&posting, &postingAt, &postingToken); err != nil {
		t.Fatal(err)
	}
	if posting != 0 || postingAt.Valid || postingToken.Valid {
		t.Fatalf("claim not cleared: posting=%d at=%v token=%v oldtoken=%s", posting, postingAt, postingToken, token)
	}
}

func TestSaveDraftPreservesExistingPostedRecord(t *testing.T) {
	db, _ := openTestDB(t)
	d := testDraft()
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	record := PostRecord{ReviewID: 42, HTMLURL: "https://example.test/review", PostedAt: time.Now().UTC()}
	if err := db.MarkDraftPosted(d.ID, record); err != nil {
		t.Fatal(err)
	}
	d.Posted = nil
	d.Title = "updated after post"
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != DraftPosted || loaded.Posted == nil || loaded.Posted.ReviewID != record.ReviewID || loaded.Title != "updated after post" {
		t.Fatalf("posted record not preserved: %#v", loaded)
	}
}

func TestOpenUpgradesV3DatabaseToV4(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(cache, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", sqliteDSN(filepath.Join(state, "margo.db")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE schema_version(version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, migrate := range []func(*sql.Tx) error{migrateV1, migrateV2, migrateV3} {
		if err := migrate(tx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO jobs(id, kind, repo, number, status, created_at) VALUES (1, ?, 'o/r', 1, ?, 0)`, JobKindQueued, JobStatusDone); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_version(version) VALUES (3)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.sql.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion {
		t.Fatalf("version %d", version)
	}
	var table string
	if err := db.sql.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='pr_findings'`).Scan(&table); err != nil || table != "pr_findings" {
		t.Fatalf("pr_findings missing: %q %v", table, err)
	}
	job, err := db.GetJob(1)
	if err != nil || job.Status != JobStatusDone || job.PublishStatus != JobPublishNone {
		t.Fatalf("legacy job=%+v err=%v", job, err)
	}
}

func TestOpenUpgradesV8DatabaseToV9(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(cache, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", sqliteDSN(filepath.Join(state, "margo.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, migrate := range []func(*sql.Tx) error{migrateV1, migrateV2, migrateV3, migrateV4, migrateV5, migrateV6, migrateV7, migrateV8} {
		if err := migrate(tx); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{
		`CREATE TABLE schema_version(version INTEGER NOT NULL)`,
		`INSERT INTO schema_version(version) VALUES (8)`,
		`INSERT INTO jobs(kind, repo, number, status, created_at, stage_changed_at, publish_status, publish_error, publish_warnings)
			VALUES ('watch', 'o/r', 7, 'done', 1234, 5678, 'failed', 'publish failed', '["retry"]')`,
		`INSERT INTO pr_findings(repo, number, finding_id, finding, status, comment_id, updated_at)
			VALUES ('o/r', 7, 'f1', '{"id":"f1"}', 'open', 42, 1234)`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.sql.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("schema version = %d, %v; want %d", version, err, SchemaVersion)
	}
	var status, publishError, warnings string
	var stageChangedAt int64
	if err := db.sql.QueryRow(`SELECT publish_status, publish_error, publish_warnings, stage_changed_at FROM jobs WHERE repo = 'o/r' AND number = 7`).
		Scan(&status, &publishError, &warnings, &stageChangedAt); err != nil || status != "failed" || publishError != "publish failed" || warnings != `["retry"]` || stageChangedAt != 5678 {
		t.Fatalf("job publication = (%q, %q, %q), stage_changed_at = %d, %v", status, publishError, warnings, stageChangedAt, err)
	}
	var commentID, updatedAt, reviewID int64
	if err := db.sql.QueryRow(`SELECT status, comment_id, updated_at, last_review_id FROM pr_findings WHERE repo = 'o/r' AND number = 7 AND finding_id = 'f1'`).
		Scan(&status, &commentID, &updatedAt, &reviewID); err != nil || status != "open" || commentID != 42 || updatedAt != 1234 || reviewID != 0 {
		t.Fatalf("finding = (%q, %d, %d, %d), %v", status, commentID, updatedAt, reviewID, err)
	}
}

func TestOpenUpgradeRepairsV11UsageBackfill(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(cache, "state")
	logDir := filepath.Join(cache, "logs", "run1")
	for _, dir := range []string{state, logDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	usage := `{"total":{"uncached_input":11,"cache_read":22,"cache_write":3,"output":44,"reasoning":5}}`
	if err := os.WriteFile(filepath.Join(logDir, "usage.json"), []byte(usage), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", sqliteDSN(filepath.Join(state, "margo.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, migrate := range migrations[:11] {
		if err := migrate(tx); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{
		`CREATE TABLE schema_version(version INTEGER NOT NULL)`,
		`INSERT INTO schema_version(version) VALUES (11)`,
		`INSERT INTO jobs(kind, repo, number, status, created_at, log_dir, usage_output, usage_reasoning, usage_recorded)
			VALUES ('watch', 'o/r', 7, 'done', 1234, '` + filepath.ToSlash(logDir) + `', 44, 5, 1)`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var got JobUsage
	if err := db.sql.QueryRow(`SELECT usage_uncached_input, usage_cache_read, usage_cache_write, usage_output, usage_reasoning FROM jobs WHERE number = 7`).
		Scan(&got.UncachedInput, &got.CacheRead, &got.CacheWrite, &got.Output, &got.Reasoning); err != nil {
		t.Fatal(err)
	}
	if want := (JobUsage{UncachedInput: 11, CacheRead: 22, CacheWrite: 3, Output: 44, Reasoning: 5}); got != want {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
}
