package tray

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

type countingClient struct {
	*fakeClient
	configCalls  atomic.Int32
	metricsCalls atomic.Int32
}

func (c *countingClient) Config(ctx context.Context) (api.ConfigSnapshot, error) {
	c.configCalls.Add(1)
	return c.fakeClient.Config(ctx)
}

func (c *countingClient) Metrics(ctx context.Context) (api.Metrics, error) {
	c.metricsCalls.Add(1)
	return c.fakeClient.Metrics(ctx)
}

func TestRefreshSkipsMetricsAndConfigWhileWindowHidden(t *testing.T) {
	fc := &countingClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "zh"},
		},
	}
	m := NewModel(fc)
	// First refresh populates initial config even while hidden.
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fc.configCalls.Load() != 1 || fc.metricsCalls.Load() != 1 {
		t.Fatalf("initial refresh calls: config=%d metrics=%d", fc.configCalls.Load(), fc.metricsCalls.Load())
	}
	// Subsequent refreshes while hidden skip Config and Metrics.
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fc.configCalls.Load() != 1 || fc.metricsCalls.Load() != 1 {
		t.Fatalf("hidden refresh should skip config/metrics, got config=%d metrics=%d", fc.configCalls.Load(), fc.metricsCalls.Load())
	}
	// Once window becomes visible, Config and Metrics resume on demand.
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fc.configCalls.Load() != 2 || fc.metricsCalls.Load() != 2 {
		t.Fatalf("visible refresh should fetch config/metrics, got config=%d metrics=%d", fc.configCalls.Load(), fc.metricsCalls.Load())
	}
}

func TestPostableCountsExcludesInvestigate(t *testing.T) {
	m := NewModel(&fakeClient{})
	d := store.Draft{
		ID: "d1",
		Findings: []finding.Finding{
			{ID: "b1", Kind: finding.KindBug},
			{ID: "s1", Kind: finding.KindSecurity},
			{ID: "i1", Kind: finding.KindInvestigate},
		},
	}
	kept, total := m.postableCounts(d)
	if kept != 2 || total != 2 {
		t.Fatalf("postableCounts = (%d, %d), want (2, 2)", kept, total)
	}
	m.SetDropped("d1", "b1", true)
	kept, total = m.postableCounts(d)
	if kept != 1 || total != 2 {
		t.Fatalf("after drop postableCounts = (%d, %d), want (1, 2)", kept, total)
	}
}

func TestGroupsCapsHistoryAndExcludesExpiredErrorsAndDiscarded(t *testing.T) {
	now := time.Now().UTC()
	oldErrTime := now.Add(-8 * 24 * time.Hour)
	recentErrTime := now.Add(-1 * time.Hour)
	fc := &fakeClient{
		pulls: []store.Pull{
			{Repo: "o/r", Number: 7, State: "open", Tracked: true, Title: "Tracked PR", HeadSHA: "abc", Eligible: true},
		},
		jobs: []store.Job{
			{ID: 1, Repo: "o/r", Number: 7, Status: store.JobStatusError, FinishedAt: &oldErrTime, Error: "expired"},
			{ID: 2, Repo: "o/r", Number: 7, Status: store.JobStatusDiscarded, Error: "discarded"},
			{ID: 3, Repo: "o/r", Number: 7, Status: store.JobStatusDone},
			{ID: 4, Repo: "o/r", Number: 7, Status: store.JobStatusCanceled, Error: "context canceled"},
			{ID: 5, Repo: "o/r", Number: 7, Status: store.JobStatusDone},
			{ID: 6, Repo: "o/r", Number: 7, Status: store.JobStatusDone},
			{ID: 7, Repo: "o/r", Number: 7, Status: store.JobStatusRunning},
			{ID: 8, Repo: "o/r", Number: 7, Status: store.JobStatusError, FinishedAt: &recentErrTime, Error: "recent"},
		},
	}
	m := NewModel(fc)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	groups := m.Groups()
	if len(groups) != 1 || len(groups[0].Items) != 1 {
		t.Fatalf("unexpected groups: %+v", groups)
	}
	item := groups[0].Items[0]
	// Expect IDs: 8 (recent error), 7 (running), 6 (done), 5 (done), 4 (canceled) -> 5 total.
	// ID 3 (4th history), ID 2 (discarded), and ID 1 (expired >7d error) must be excluded.
	wantIDs := []int64{8, 7, 6, 5, 4}
	if len(item.Jobs) != len(wantIDs) {
		t.Fatalf("got %d jobs (%+v), want %d", len(item.Jobs), item.Jobs, len(wantIDs))
	}
	for i, id := range wantIDs {
		if item.Jobs[i].ID != id {
			t.Fatalf("job[%d].ID = %d, want %d", i, item.Jobs[i].ID, id)
		}
	}
	if !hasActiveOrRecentErrorJob(item.Jobs) {
		t.Fatal("expected hasActiveOrRecentErrorJob to be true")
	}
	if hasActiveOrRecentErrorJob(item.Jobs[2:]) {
		t.Fatal("expected history-only jobs to return false for hasActiveOrRecentErrorJob")
	}
}
