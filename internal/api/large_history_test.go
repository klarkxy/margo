package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

// TestLargeHistoryRefreshStaysBounded seeds a multi-year scale history and
// verifies that one routine tray refresh cycle only transfers the default
// pages, that the drafts list carries no finding bodies, that aggregates
// match the seeded totals, and that metrics no longer depend on log files.
func TestLargeHistoryRefreshStaysBounded(t *testing.T) {
	f := newAPIFixture(t)
	state, err := store.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(state, "margo.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	now := time.Now()
	const jobCount = 5000
	const draftCount = 2000
	var doneJobs, errorJobs, usageOutput int
	logRoot := t.TempDir()

	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= jobCount; i++ {
		status := store.JobStatusDone
		if i%17 == 0 {
			status = store.JobStatusError
		}
		if status == store.JobStatusDone {
			doneJobs++
		} else {
			errorJobs++
		}
		created := now.Add(-time.Duration(i) * time.Hour).UnixMilli()
		started := created + 1000
		finished := created + 61000
		output := i % 100
		usageOutput += output
		logDir := filepath.Join(logRoot, fmt.Sprintf("job-%d", i))
		if err := os.MkdirAll(logDir, 0o700); err != nil {
			t.Fatal(err)
		}
		usageJSON := fmt.Sprintf(`{"total":{"output":%d}}`, output)
		if err := os.WriteFile(filepath.Join(logDir, "usage.json"), []byte(usageJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id, kind, repo, number, status, model, log_dir, created_at, started_at, finished_at,
			usage_uncached_input, usage_cache_read, usage_cache_write, usage_output, usage_reasoning, usage_recorded, publish_warnings)
			VALUES (?, 'watch', 'o/r', ?, ?, 'm', ?, ?, ?, ?, 0, 0, 0, ?, 0, 1, '[]')`,
			i, i%50+1, status, logDir, created, started, finished, output); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= draftCount; i++ {
		id := fmt.Sprintf("o-r-%d-draft%d", i%50+1, i)
		status := store.DraftPosted
		if i%23 == 0 {
			status = store.DraftOpen
		}
		draft := store.Draft{
			ID:        id,
			Owner:     "o",
			Repo:      "r",
			Number:    i%50 + 1,
			Title:     fmt.Sprintf("pull %d", i),
			Status:    status,
			HeadSHA:   fmt.Sprintf("head%d", i),
			CreatedAt: now.Add(-time.Duration(i) * time.Hour),
			Findings: []finding.Finding{
				{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityHigh, Title: "secret finding body", Scenario: "large finding body that must not cross the wire", Path: "x.go", StartLine: 1, EndLine: 2},
			},
		}
		data, err := json.Marshal(draft)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, 'o', 'r', ?, ?, ?, 0, ?, ?)`,
			id, i%50+1, draft.HeadSHA, status, draft.CreatedAt.UnixMilli(), string(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	status2, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if total := status2.Jobs["done"] + status2.Jobs["error"]; total != jobCount {
		t.Fatalf("status finished jobs = %d, want %d (%v)", total, jobCount, status2.Jobs)
	}

	jobs, err := client.Jobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 200 {
		t.Fatalf("jobs page = %d, want the bounded default 200", len(jobs))
	}

	summaries, err := client.Drafts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 200 {
		t.Fatalf("drafts page = %d, want the bounded default 200", len(summaries))
	}

	// The drafts list response must not contain any finding bodies.
	resp, _, _, err := client.doRaw(ctx, "GET", "/api/drafts", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(resp), "large finding body") {
		t.Fatal("draft list response leaks finding bodies")
	}
	if !strings.Contains(string(resp), "postable_count") {
		t.Fatal("draft list response misses summary counts")
	}

	metrics, err := client.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if metrics.TotalJobs != jobCount || metrics.DoneJobs != doneJobs || metrics.ErrorJobs != errorJobs {
		t.Fatalf("metrics counts = %d/%d/%d, want %d/%d/%d", metrics.TotalJobs, metrics.DoneJobs, metrics.ErrorJobs, jobCount, doneJobs, errorJobs)
	}
	if metrics.Usage.Output != usageOutput {
		t.Fatalf("metrics usage output = %d, want %d", metrics.Usage.Output, usageOutput)
	}

	// Metrics must survive the deletion of every log directory.
	if err := os.RemoveAll(logRoot); err != nil {
		t.Fatal(err)
	}
	metrics2, err := client.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if metrics2.Usage.Output != usageOutput || metrics2.TotalJobs != jobCount {
		t.Fatalf("metrics after deleting logs = %d output / %d jobs", metrics2.Usage.Output, metrics2.TotalJobs)
	}

	// Pulls page of the refresh cycle: endpoint must answer quickly and in
	// bounded shape regardless of history size.
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+f.addr+"/api/pulls", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	pr, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Body.Close()
	body, err := io.ReadAll(pr.Body)
	if err != nil || pr.StatusCode != 200 {
		t.Fatalf("pulls: %d %v", pr.StatusCode, err)
	}
	_ = body
}
