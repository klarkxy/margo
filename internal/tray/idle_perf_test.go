package tray

import (
	"context"
	"sync/atomic"
	"testing"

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
