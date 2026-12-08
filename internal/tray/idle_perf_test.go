package tray

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/state"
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

func TestGroupsCapsHistoryAndKeepsRunningAndErrorAttempts(t *testing.T) {
	pr := testPRView("o/r", 7)
	pr.Title = "Tracked PR"
	recentErr := testAttempt("a8", "o/r", 7, state.OutcomeFailed)
	recentErr.Error = "recent"
	pr.Last = &recentErr
	fc := &fakeClient{
		prs: []engine.PRView{pr},
		attempts: []engine.AttemptView{
			recentErr,
			testRunningAttempt("a7", "o/r", 7),
			testAttempt("a6", "o/r", 7, state.OutcomeSucceeded),
			testAttempt("a5", "o/r", 7, state.OutcomeSucceeded),
			testAttempt("a4", "o/r", 7, state.OutcomeStopped),
			testAttempt("a3", "o/r", 7, state.OutcomeSucceeded),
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
	wantIDs := []string{"a8", "a7", "a6", "a5", "a4"}
	if len(item.Attempts) != len(wantIDs) {
		t.Fatalf("got %d attempts (%+v), want %d", len(item.Attempts), item.Attempts, len(wantIDs))
	}
	for i, id := range wantIDs {
		if item.Attempts[i].ID != id {
			t.Fatalf("attempt[%d].ID = %s, want %s", i, item.Attempts[i].ID, id)
		}
	}
	if item.Badge != BadgeError {
		t.Fatalf("badge = %s, want %s", item.Badge, BadgeError)
	}
}
