package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenUpgradesV12DatabaseToV13(t *testing.T) {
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
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`CREATE TABLE schema_version(version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, migrate := range migrations[:12] {
		if err := migrate(tx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO schema_version(version) VALUES (12)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO jobs(kind, repo, number, status, created_at) VALUES ('watch', 'o/r', 1, 'done', 0)`); err != nil {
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
	if err := db.sql.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("schema version = %d, %v; want %d", version, err, SchemaVersion)
	}
	var column string
	if err := db.sql.QueryRow(`SELECT name FROM pragma_table_info('jobs') WHERE name = 'perf_recorded'`).Scan(&column); err != nil || column != "perf_recorded" {
		t.Fatalf("perf_recorded column missing: %q %v", column, err)
	}
	// Pre-migration rows have no perf recorded.
	perf, recorded, err := db.JobPerf(1)
	if err != nil || recorded || perf.Subprocs != 0 {
		t.Fatalf("legacy job perf = %+v recorded %t err %v", perf, recorded, err)
	}
}

func resolveTestServiceJob(t *testing.T, db *DB, id int64, outcome JobOutcome) {
	t.Helper()
	if _, err := db.ResolveServiceJob(id, outcome, time.Minute); err != nil {
		t.Fatalf("resolve job %d: %v", id, err)
	}
}

func TestRecordJobPerfAdditiveAcrossAttempts(t *testing.T) {
	db, cleanup := openTestDB(t)
	defer cleanup()
	id, err := db.EnqueueJob(JobKindWatch, "o/r", 1, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, ok, err := db.ClaimNextJob(now, true); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	first := JobPerf{Subprocs: 10, SubprocCPUMs: 5000, PeakSubprocs: 4, ToolCalls: 20, ToolMs: 30000, Samples: 5, SysCPUSum: 200, SysCPUPeak: 80, MargoCPUPeak: 9}
	resolveTestServiceJob(t, db, id, JobOutcome{Status: JobStatusError, Error: "x", Perf: first, PerfRecorded: true})
	perf, recorded, err := db.JobPerf(id)
	if err != nil || !recorded {
		t.Fatalf("perf read: %+v %t %v", perf, recorded, err)
	}
	if perf.Subprocs != 10 || perf.SubprocCPUMs != 5000 || perf.SysCPUPeak != 80 || perf.MargoCPUPeak != 9 {
		t.Fatalf("first perf = %+v", perf)
	}

	// Retry the job and resolve a second attempt: counts and sums add, peaks
	// keep the maximum.
	if err := db.RetryJob(id); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.ClaimNextJob(now, true); err != nil || !ok {
		t.Fatalf("reclaim: %v", err)
	}
	second := JobPerf{Subprocs: 6, SubprocCPUMs: 2000, PeakSubprocs: 2, ToolCalls: 5, ToolMs: 10000, Samples: 3, SysCPUSum: 90, SysCPUPeak: 60, MargoCPUPeak: 12}
	resolveTestServiceJob(t, db, id, JobOutcome{Status: JobStatusDone, Perf: second, PerfRecorded: true})
	perf, recorded, err = db.JobPerf(id)
	if err != nil || !recorded {
		t.Fatalf("perf read: %+v %t %v", perf, recorded, err)
	}
	if perf.Subprocs != 16 || perf.SubprocCPUMs != 7000 || perf.ToolCalls != 25 || perf.ToolMs != 40000 || perf.Samples != 8 || perf.SysCPUSum != 290 {
		t.Fatalf("additive perf = %+v", perf)
	}
	if perf.PeakSubprocs != 4 || perf.SysCPUPeak != 80 || perf.MargoCPUPeak != 12 {
		t.Fatalf("peak perf = %+v", perf)
	}
	if avg := perf.SysCPUAvg(); avg != 290.0/8.0 {
		t.Fatalf("sys avg = %v", avg)
	}
}

func TestMetricsRecentJobsCarryPerf(t *testing.T) {
	db, cleanup := openTestDB(t)
	defer cleanup()
	id, err := db.EnqueueJob(JobKindWatch, "o/r", 1, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.ClaimNextJob(time.Now(), true); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	perf := JobPerf{Subprocs: 3, SubprocCPUMs: 1500, PeakSubprocs: 2, ToolCalls: 4, ToolMs: 8000, Samples: 2, SysCPUSum: 100, SysCPUPeak: 60, MargoCPUPeak: 7}
	resolveTestServiceJob(t, db, id, JobOutcome{Status: JobStatusError, Error: "x", Perf: perf, PerfRecorded: true})

	recent, err := db.MetricsRecentJobs(10)
	if err != nil || len(recent) != 1 {
		t.Fatalf("recent: %#v %v", recent, err)
	}
	if !recent[0].HasPerf || recent[0].Perf.Subprocs != 3 || recent[0].Perf.ToolMs != 8000 {
		t.Fatalf("recent perf = %+v", recent[0])
	}

	totals, err := db.MetricsPerfOverall()
	if err != nil {
		t.Fatal(err)
	}
	if totals.Jobs != 1 || totals.Subprocs != 3 || totals.SubprocCPUSec != 1.5 || totals.ToolSec != 8 || totals.SysCPUPeak != 60 {
		t.Fatalf("perf totals = %+v", totals)
	}
}

func TestDirectJobPerfRecorded(t *testing.T) {
	db, cleanup := openTestDB(t)
	defer cleanup()
	id, err := db.StartDirectJob("o/r", 1, "{}")
	if err != nil {
		t.Fatal(err)
	}
	perf := JobPerf{Subprocs: 2, SubprocCPUMs: 500}
	if err := db.ResolveDirectJob(id, JobOutcome{Status: JobStatusDone, Perf: perf, PerfRecorded: true}); err != nil {
		t.Fatal(err)
	}
	got, recorded, err := db.JobPerf(id)
	if err != nil || !recorded || got.Subprocs != 2 {
		t.Fatalf("direct perf = %+v %t %v", got, recorded, err)
	}
}
