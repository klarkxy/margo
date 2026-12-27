package tray

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
)

type metricsTestClient struct {
	*fakeClient
	metricsErr, liveErr error
	allTime             bool
}

func (f *metricsTestClient) MetricsRange(ctx context.Context, window string) (api.Metrics, error) {
	if f.allTime {
		return f.metrics, nil
	}
	if f.metricsErr != nil {
		return api.Metrics{}, f.metricsErr
	}
	return f.fakeClient.MetricsRange(ctx, window)
}

func (f *metricsTestClient) Live(context.Context) (api.LiveSnapshot, error) {
	return f.live, f.liveErr
}

func sampleLiveWorkers() api.LiveSnapshot {
	now := time.Now()
	return api.LiveSnapshot{Workers: []review.LiveWorker{
		{ID: "active", AttemptID: "att-run", State: review.WorkerTool, Label: "HTTP slot restoration", Model: "magpie/remote-magpie/group/deepseek-v4.1-flash", Turn: 8, UpdatedAt: now, ActiveTools: []string{"read_file"}},
		{ID: "waiting", AttemptID: "att-run", State: review.WorkerQueued, Label: "Worker scheduling", Model: "magpie/codex/gpt-6.3-astra", UpdatedAt: now.Add(-time.Minute)},
		{ID: "failed", AttemptID: "att-run", State: review.WorkerFailed, Label: "Queue replay", Model: "magpie/codex/gpt-6.3-astra", Turn: 3, Error: "HTTP 429: usage_limit_reached", UpdatedAt: now.Add(-time.Minute)},
		{ID: "other", AttemptID: "other", State: review.WorkerRunning, Label: "Unrelated job"},
	}}
}

func TestMetricsRefreshKeepsSuccessfulTimeAndRespectsRange(t *testing.T) {
	f := &metricsTestClient{fakeClient: sampleClient()}
	a := NewApp(f)
	a.SetWindowVisible(true)
	a.navigate(PageUsage)
	tt := ui.NewTester(a.View, 1180, 760)
	refresh := func() {
		t.Helper()
		a.requestReload(func(r *reloadFlags) { r.metrics = true })
		if _, err := a.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
	}
	refresh()
	first := a.snap.metricsAt
	if first.IsZero() || !tt.HasText("90.0%") || !tt.HasText("91.2%") {
		t.Fatalf("missing weighted cache percentage or group: %v", tt.Texts())
	}
	f.metricsErr = errors.New("metrics unreachable")
	refresh()
	if !a.snap.metricsAt.Equal(first) || !tt.HasText("metrics unreachable") || !tt.HasText("90.0%") {
		t.Fatal("refresh failure changed successful time or dropped sample")
	}
	click(t, tt, a.T("usage.7d"))
	refresh()
	if tt.HasText("90.0%") || tt.HasText(a.Tf("usage.updated", fmtClock(first))) {
		t.Fatal("window change kept the wrong metrics")
	}
	f.metricsErr, f.allTime = nil, true
	refresh()
	if !tt.HasText(a.T("usage.unsupported")) || tt.HasText("90.0%") {
		t.Fatal("an unlabelled all-time reply was accepted for seven days")
	}
	click(t, tt, a.T("pr.all"))
	refresh()
	if a.snap.metricsUnsupported || !tt.HasText("90.0%") || a.snap.MetricsRange != api.MetricsRangeAll {
		t.Fatal("old service cannot show its all-time metrics")
	}
}

func TestUnknownMetricsAreNotZero(t *testing.T) {
	if reportedTokens(0, false) != "—" || reportedTokens(0, true) != "0" || cachePercent(llm.Usage{Output: 100}) != "—" {
		t.Fatal("missing input was reported as zero")
	}
	if p := cachePercent(llm.Usage{UncachedInput: 10, CacheRead: 30, CacheWrite: 60, Output: 50, Reasoning: 30}); p != "30.0%" {
		t.Fatalf("weighted input percentage = %s", p)
	}
}

func TestModelLabelsKeepCompetingRoutes(t *testing.T) {
	labels := modelLabels([]api.ModelMetrics{
		{Model: "one/a/flash"}, {Model: "two/b/flash"}, {Model: "one/a/other"},
	})
	if labels["one/a/flash"] != "one/a/flash" || labels["two/b/flash"] != "two/b/flash" || labels["one/a/other"] != "other" {
		t.Fatal(labels)
	}
}

func TestLiveRefreshRejectsStaleWorkersAndRecovers(t *testing.T) {
	f := &metricsTestClient{fakeClient: sampleClient()}
	f.live = sampleLiveWorkers()
	a := NewApp(f)
	a.SetWindowVisible(true)
	tt := ui.NewTester(a.View, 1180, 760)
	refresh := func() {
		t.Helper()
		if _, err := a.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
	}
	refresh()
	a.openPR("klarkxy/margo", 414)
	tt.Frame()
	refresh()
	if !tt.HasText(a.Tf("pr.progress", 1, 1)) || !tt.HasText("read_file") || tt.HasText("Unrelated job") || !tt.HasText("HTTP 429") {
		t.Fatalf("live worker status: %v", tt.Texts())
	}
	f.liveErr = errors.New("no data")
	refresh()
	if a.snap.LiveLoaded || len(a.snap.Live.Workers) > 0 || tt.HasText("read_file") || !tt.HasText(a.T("pr.liveUnavailable")) {
		t.Fatal("stale workers visible after an error")
	}
	f.liveErr = nil
	refresh()
	if !tt.HasText("read_file") || tt.HasText(a.T("pr.liveUnavailable")) {
		t.Fatal("live view did not recover")
	}
}
