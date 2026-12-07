package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
)

func openTestDB(t *testing.T) (*DB, func()) {
	t.Helper()
	restore := SetCacheDirForTest(t.TempDir())
	db, err := Open()
	if err != nil {
		restore()
		t.Fatal(err)
	}
	cleanup := func() {
		_ = db.Close()
		restore()
	}
	t.Cleanup(cleanup)
	return db, cleanup
}

func testDraft() Draft {
	return Draft{
		Owner:     "Owner",
		Repo:      "MyRepo",
		Number:    3,
		Title:     "title",
		HTMLURL:   "https://github.com/Owner/MyRepo/pull/3",
		BaseSHA:   "base-sha",
		HeadSHA:   "abcdef1234567890",
		Model:     "model",
		Effort:    "high",
		Language:  "zh",
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Findings:  []finding.Finding{{ID: "f1", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "bug"}},
	}
}

func TestOpenMigratesFreshDatabaseAndReopenIsIdempotent(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := db.sql.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion {
		t.Fatalf("schema version %d", version)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.sql.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion {
		t.Fatalf("schema version after reopen %d", version)
	}
}

func TestOpenRejectsSchemaTooNew(t *testing.T) {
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
	if _, err := raw.Exec(`INSERT INTO schema_version(version) VALUES (999)`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = Open()
	if !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("expected ErrSchemaTooNew, got %v", err)
	}
	if !strings.Contains(err.Error(), "upgrade margo / margo-tray") {
		t.Fatalf("error does not tell user to upgrade: %v", err)
	}
}

func TestSaveDraftIDsAndNewOpenDraftStalesOlderOpenDrafts(t *testing.T) {
	db, _ := openTestDB(t)
	first := testDraft()
	if err := db.SaveDraft(&first); err != nil {
		t.Fatal(err)
	}
	if first.ID != "myrepo-3-abcdef1-1" || first.Status != DraftOpen {
		t.Fatalf("first draft %#v", first)
	}
	posted := testDraft()
	posted.ID = "posted-draft"
	posted.Status = DraftPosted
	posted.Posted = &PostRecord{ReviewID: 9, HTMLURL: "url", PostedAt: time.Now()}
	if err := db.SaveDraft(&posted); err != nil {
		t.Fatal(err)
	}
	second := first
	second.ID = ""
	second.CreatedAt = first.CreatedAt.Add(time.Minute)
	if err := db.SaveDraft(&second); err != nil {
		t.Fatal(err)
	}
	if second.ID != "myrepo-3-abcdef1-2" {
		t.Fatalf("second id %q", second.ID)
	}
	loadedFirst, err := db.LoadDraft(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedFirst.Status != DraftStale {
		t.Fatalf("older open draft status %q", loadedFirst.Status)
	}
	loadedPosted, err := db.LoadDraft(posted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedPosted.Status != DraftPosted || loadedPosted.Posted == nil || loadedPosted.Posted.ReviewID != 9 {
		t.Fatalf("posted draft touched: %#v", loadedPosted)
	}
	list, err := db.ListDrafts()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || list[0].ID != second.ID {
		t.Fatalf("list order %#v", list)
	}
}

func TestClaimDraftStatesAndReclaimAfterFiveMinutes(t *testing.T) {
	db, _ := openTestDB(t)
	d := testDraft()
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ClaimDraft(d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ClaimDraft(d.ID); !errors.Is(err, ErrDraftBusy) {
		t.Fatalf("second claim error %v", err)
	}
	old := time.Now().Add(-6 * time.Minute).UnixMilli()
	if _, err := db.sql.Exec(`UPDATE drafts SET posting_at = ? WHERE id = ?`, old, d.ID); err != nil {
		t.Fatal(err)
	}
	expired, err := db.LoadDraft(d.ID)
	if err != nil || expired.Posting {
		t.Fatalf("expired lease shown as active: %v, %v", expired.Posting, err)
	}
	if _, _, err := db.ClaimDraft(d.ID); err != nil {
		t.Fatalf("old claim was not reclaimable: %v", err)
	}
	if err := db.MarkDraftPosted(d.ID, PostRecord{ReviewID: 1, HTMLURL: "url", PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ClaimDraft(d.ID); !errors.Is(err, ErrDraftPosted) {
		t.Fatalf("posted claim error %v", err)
	}

	discarded := testDraft()
	discarded.ID = "discard-me"
	if err := db.SaveDraft(&discarded); err != nil {
		t.Fatal(err)
	}
	if err := db.DiscardDraft(discarded.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ClaimDraft(discarded.ID); !errors.Is(err, ErrDraftNotOpen) {
		t.Fatalf("discarded claim error %v", err)
	}
	if err := db.DiscardDraft(d.ID); !errors.Is(err, ErrDraftPosted) {
		t.Fatalf("discard posted error %v", err)
	}
}

func TestClaimDraftRaceExactlyOneWinner(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	db1, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	db2, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	d := testDraft()
	if err := db1.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, db := range []*DB{db1, db2} {
		db := db
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := db.ClaimDraft(d.ID)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	successes := 0
	busy := 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrDraftBusy) {
			busy++
		} else {
			t.Fatalf("unexpected claim error %v", err)
		}
	}
	if successes != 1 || busy != 1 {
		t.Fatalf("successes=%d busy=%d", successes, busy)
	}
}

func TestLegacyDraftJSONImport(t *testing.T) {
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
	legacyOpen := `{"id":"legacy-open","owner":"O","repo":"R","number":1,"head_sha":"abcdef1","created_at":"2026-01-02T03:04:05Z","findings":[]}` + "\n"
	legacyPosted := `{"id":"legacy-posted","owner":"O","repo":"R","number":2,"head_sha":"abcdef2","created_at":"2026-01-02T03:04:05Z","findings":[],"posted":{"review_id":4,"html_url":"url","posted_at":"2026-01-02T04:04:05Z"}}` + "\n"
	for name, data := range map[string]string{"legacy-open.json": legacyOpen, "legacy-posted.json": legacyPosted, "bad.json": "not json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	openDraft, err := db.LoadDraft("legacy-open")
	if err != nil {
		t.Fatal(err)
	}
	postedDraft, err := db.LoadDraft("legacy-posted")
	if err != nil {
		t.Fatal(err)
	}
	if openDraft.Status != DraftOpen || postedDraft.Status != DraftPosted {
		t.Fatalf("imported statuses %q %q", openDraft.Status, postedDraft.Status)
	}
	if _, err := db.LoadDraft("bad"); !errors.Is(err, ErrDraftNotFound) {
		t.Fatalf("bad file imported or wrong error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bad.json")); err != nil {
		t.Fatalf("bad legacy file missing from drafts: %v", err)
	}
	migrated := filepath.Join(cache, "drafts.migrated")
	for _, name := range []string{"legacy-open.json", "legacy-posted.json"} {
		if _, err := os.Stat(filepath.Join(migrated, name)); err != nil {
			t.Fatalf("migrated file %s missing: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(migrated, "bad.json")); !os.IsNotExist(err) {
		t.Fatalf("bad file was migrated: %v", err)
	}
	drafts, err := db.ListDrafts()
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 2 {
		t.Fatalf("imported %d drafts", len(drafts))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drafts, err = db.ListDrafts()
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 2 {
		t.Fatalf("second open reimported drafts: %d", len(drafts))
	}
}

func TestStartDirectJobPreemptsServiceJobs(t *testing.T) {
	tests := []struct {
		name       string
		status     string
		wantStatus string
		wantCancel bool
	}{
		{name: "queued service job is canceled", status: JobStatusQueued, wantStatus: JobStatusCanceled},
		{name: "running service job gets cancel requested", status: JobStatusRunning, wantStatus: JobStatusRunning, wantCancel: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openTestDB(t)
			now := time.Now().UnixMilli()
			res, err := db.sql.Exec(`INSERT INTO jobs(kind, repo, number, status, created_at) VALUES (?, 'owner/repo', 7, ?, ?)`, JobKindWatch, tc.status, now)
			if err != nil {
				t.Fatal(err)
			}
			serviceID, err := res.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			directID, err := db.StartDirectJob("Owner/Repo", 7, `{"model":"m","full":true}`)
			if err != nil {
				t.Fatal(err)
			}
			service, err := db.GetJob(serviceID)
			if err != nil {
				t.Fatal(err)
			}
			if service.Status != tc.wantStatus || (service.CancelRequested != 0) != tc.wantCancel {
				t.Fatalf("service job %#v", service)
			}
			if tc.status == JobStatusQueued && (service.Error != "superseded by a direct run" || service.FinishedAt == nil) {
				t.Fatalf("queued service job %#v", service)
			}
			direct, err := db.GetJob(directID)
			if err != nil {
				t.Fatal(err)
			}
			if direct.Kind != JobKindDirect || direct.Status != JobStatusRunning || direct.PID != os.Getpid() || direct.HeartbeatAt == nil || direct.StartedAt == nil || direct.Request != `{"model":"m","full":true}` {
				t.Fatalf("direct job %#v", direct)
			}
			stage := "prepare"
			if err := db.UpdateJob(directID, JobUpdate{Stage: &stage}); err != nil {
				t.Fatal(err)
			}
			if err := db.HeartbeatJob(directID); err != nil {
				t.Fatal(err)
			}
			if err := db.FinishJob(directID, JobStatusDone, ""); err != nil {
				t.Fatal(err)
			}
			direct, err = db.GetJob(directID)
			if err != nil {
				t.Fatal(err)
			}
			if direct.Stage != "prepare" || direct.Status != JobStatusDone || direct.FinishedAt == nil {
				t.Fatalf("updated direct job %#v", direct)
			}
			jobs, err := db.ListJobs(2)
			if err != nil {
				t.Fatal(err)
			}
			if len(jobs) != 2 || jobs[0].ID != directID {
				t.Fatalf("jobs list %#v", jobs)
			}
		})
	}
}

func TestJobsActiveServicePartialUniqueIndex(t *testing.T) {
	db, _ := openTestDB(t)
	now := time.Now().UnixMilli()
	insert := func(kind, status string) error {
		_, err := db.sql.Exec(`INSERT INTO jobs(kind, repo, number, status, created_at) VALUES (?, 'owner/repo', 7, ?, ?)`, kind, status, now)
		return err
	}
	if err := insert(JobKindWatch, JobStatusQueued); err != nil {
		t.Fatal(err)
	}
	if err := insert(JobKindQueued, JobStatusRunning); err != nil {
		t.Fatalf("running service job rejected by queued-only index: %v", err)
	}
	if err := insert(JobKindQueued, JobStatusQueued); err == nil {
		t.Fatal("second queued service job was not rejected")
	}
	if err := insert(JobKindDirect, JobStatusRunning); err != nil {
		t.Fatalf("direct job rejected by partial index: %v", err)
	}
	if err := insert(JobKindWatch, JobStatusDone); err != nil {
		t.Fatalf("finished service job rejected by partial index: %v", err)
	}
}

func TestDraftIDsRejectPathTraversal(t *testing.T) {
	db, _ := openTestDB(t)
	for _, id := range []string{"", "../x", "a/b", `a\b`, "a..b"} {
		if _, err := db.LoadDraft(id); err == nil {
			t.Errorf("LoadDraft(%q) accepted invalid id", id)
		}
		if id == "" {
			continue
		}
		d := Draft{ID: id, Repo: "repo", Number: 1, HeadSHA: "abcdef1"}
		if err := db.SaveDraft(&d); err == nil {
			t.Errorf("SaveDraft(%q) accepted invalid id", id)
		}
	}
}

func ExampleJob() {
	job := Job{ID: 1, Kind: JobKindDirect, Repo: "owner/repo", Number: 2, Status: JobStatusRunning}
	fmt.Println(job.Kind, job.Status)
	// Output: direct running
}
