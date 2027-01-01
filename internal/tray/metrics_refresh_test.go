package tray

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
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
		{ID: "active", AttemptID: "att-run", State: review.WorkerTool, Label: "HTTP slot restoration", Model: "deepseek/deepseek-v4.1-flash", Turn: 8, UpdatedAt: now, ActiveTools: []string{"read_file"}},
		{ID: "waiting", AttemptID: "att-run", State: review.WorkerQueued, Label: "Worker scheduling", Model: "openai/gpt-6.3-astra", UpdatedAt: now.Add(-time.Minute)},
		{ID: "failed", AttemptID: "att-run", State: review.WorkerFailed, Label: "Queue replay", Model: "openai/gpt-6.3-astra", Turn: 3, Error: "HTTP 429: usage_limit_reached", UpdatedAt: now.Add(-time.Minute)},
		{ID: "other", AttemptID: "other", State: review.WorkerRunning, Label: "Unrelated job"},
	}}
}

func TestMetricsRefreshKeepsSuccessfulTimeAndRespectsRange(t *testing.T) {
	f := &metricsTestClient{fakeClient: sampleClient()}
	a := NewApp(f)
	a.SetWindowVisible(true)
	a.navigate(PageUsage)
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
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
	if first.IsZero() || !tt.HasText("90.0%") || !tt.HasText("91.2%") || !tt.HasText(a.T("usage.rate")) || !tt.HasText("4.2%") {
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
	updated := a.Tf("usage.updated", fmtClock(a.snap.metricsAt))
	click(t, tt, a.T("usage.7d"))
	refresh()
	click(t, tt, a.T("pr.all"))
	if !tt.HasText("90.0%") || !tt.HasText(updated) || tt.HasText(a.T("usage.unsupported")) {
		t.Fatal("cached all-time sample lost its timestamp while waiting for refresh")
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
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	refresh := func() {
		t.Helper()
		if _, err := a.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
	}
	refresh()
	a.openPR("example/core", 414)
	syncFrame(a, tt)
	refresh()
	click(t, tt, a.T("pr.directionDetails"))
	if !tt.HasText(a.Tf("pr.progress", 1, 1)) || !tt.HasText("read_file") || tt.HasText("Unrelated job") || !tt.HasText("HTTP 429") {
		t.Fatalf("live worker status: %v", tt.Texts())
	}
	at := *f.prs[0].Running
	at.StartedAt = time.Now().Add(-4*time.Minute - 12*time.Second)
	at.StageAt = time.Now().Add(-72 * time.Second)
	at.Usage = nil
	f.prs[0].Running = &at
	f.liveErr = errors.New("no data")
	refresh()
	if a.snap.LiveLoaded || len(a.snap.Live.Workers) > 0 || tt.HasText("read_file") || !tt.HasText(a.T("pr.liveUnavailable")) {
		t.Fatal("stale workers visible after an error")
	}
	if !tt.HasText("4m1") || !tt.HasText(a.Tf("pr.stageElapsed", "1m1")) || tt.HasText(a.Tf("pr.progress", 1, 1)) || tt.HasText(" Token") {
		t.Fatalf("lost workbench timing or kept live counters: %v", tt.Texts())
	}
	f.liveErr = nil
	refresh()
	if !tt.HasText("read_file") || tt.HasText(a.T("pr.liveUnavailable")) {
		t.Fatal("live view did not recover")
	}
}

type midnightClient struct {
	*fakeClient
	calls int
}

func (f *midnightClient) MetricsRange(ctx context.Context, window string) (api.Metrics, error) {
	f.calls++
	until := time.Now()
	since := time.Date(until.Year(), until.Month(), until.Day(), 0, 0, 0, 0, until.Location())
	if f.calls == 1 {
		time.Sleep(2 * time.Second)
	} else if f.calls == 2 {
		return api.Metrics{}, errors.New("refresh failed")
	}
	return api.Metrics{Range: window, RangeSince: &since, RangeUntil: &until, DoneJobs: f.calls}, nil
}

func TestTodayMidnightRetryAndThrottle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
		time.Sleep(midnight.Sub(now) - time.Second)
		f := &midnightClient{fakeClient: sampleClient()}
		a := NewApp(f)
		a.SetWindowVisible(true)
		a.navigate(PageUsage)
		a.publishHints()
		refresh := func() {
			t.Helper()
			if _, err := a.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			a.drain()
		}
		refresh()
		if f.calls != 2 || a.snap.MetricsLoaded || a.snap.MetricsErr == nil || !a.snap.metricsTried.Equal(time.Now()) {
			t.Fatalf("cross-midnight sample accepted or not retried: calls=%d loaded=%t err=%v", f.calls, a.snap.MetricsLoaded, a.snap.MetricsErr)
		}
		refresh()
		if f.calls != 2 {
			t.Fatal("failed retry evaded throttling")
		}
		time.Sleep(metricsMaxAge + time.Second)
		refresh()
		if f.calls != 3 || a.snap.Metrics.DoneJobs != 3 || a.snap.MetricsErr != nil {
			t.Fatal("today did not recover")
		}
		next := midnight.AddDate(0, 0, 1)
		time.Sleep(next.Sub(time.Now()) - time.Second)
		refresh()
		time.Sleep(time.Second)
		refresh()
		if f.calls != 5 || !a.snap.metricsAt.Equal(next) {
			t.Fatal("recent cache prevented refresh at the next local midnight")
		}
	})
}

func TestTodayValidatesBothBoundsAndKeepsSampleTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Hour)
		now := time.Now()
		day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		previous := day.Add(-time.Second)
		until := day.Add(now.Sub(day) / 2)
		f := sampleClient()
		s := &Snapshot{}
		for _, bounds := range [][2]*time.Time{{&previous, &until}, {nil, &previous}} {
			f.metrics.RangeSince, f.metrics.RangeUntil = bounds[0], bounds[1]
			s.readMetrics(t.Context(), f, api.MetricsRangeToday)
			if s.MetricsLoaded || !s.metricsUnsupported {
				t.Fatal("invalid range labelled as today")
			}
		}
		f.metrics.RangeSince, f.metrics.RangeUntil = &day, &until
		s.readMetrics(t.Context(), f, api.MetricsRangeToday)
		if !s.showMetrics(api.MetricsRangeToday, now) || !s.metricsAt.Equal(until) || !s.metricsTried.Equal(now) {
			t.Fatal("server sample time and request completion time were conflated")
		}
	})
}

func TestTodayHidesYesterdayWhileRefreshFails(t *testing.T) {
	f := &metricsTestClient{fakeClient: sampleClient()}
	a := NewApp(f)
	a.SetWindowVisible(true)
	a.navigate(PageUsage)
	yesterday := time.Now().AddDate(0, 0, -1)
	a.last = &Snapshot{Online: true, MetricsLoaded: true, Metrics: f.metrics, MetricsRange: api.MetricsRangeToday,
		metricsAt: yesterday, metricsRequest: api.MetricsRangeToday, metricsTried: yesterday}
	f.metricsErr = errors.New("metrics unreachable")
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	settleFrames(tt)
	if !tt.HasText("metrics unreachable") || tt.HasText("90.0%") || tt.HasText(a.Tf("usage.updated", fmtClock(yesterday))) {
		t.Fatal("yesterday's totals or timestamp shown after today's failure")
	}
}

func TestLivePollDuringFrameAndOnExit(t *testing.T) {
	f := sampleClient()
	f.live = sampleLiveWorkers()
	a, tt := newWindow(t, f)
	a.openPR("example/core", 414)
	syncFrame(a, tt)
	refresh := func() {
		t.Helper()
		if _, err := a.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	tt.Frame()
	// A list retry wakes the poller inside prsView, before prDetail builds.
	s := *a.snap
	s.PRsErr = errors.New("retry")
	a.snap = &s
	syncFrame(a, tt)
	polled := false
	a.Wake = func() {
		polled = true
		refresh()
	}
	click(t, tt, a.T("common.refresh"))
	a.Wake = nil
	click(t, tt, a.T("pr.directionDetails"))
	if !polled || !a.last.LiveLoaded || !tt.HasText("read_file") {
		t.Fatal("mid-frame refresh lost the running review")
	}
	a.SetWindowVisible(false)
	refresh()
	if a.last.LiveLoaded || a.last.LiveErr != nil || len(a.last.Live.Workers) != 0 {
		t.Fatal("hidden window retained live data")
	}
	a.SetWindowVisible(true)
	refresh()
	tt.Frame()
	if !tt.HasText("read_file") {
		t.Fatal("live data did not reload on return")
	}
	a.openPR("acme/web-app", 4616)
	syncFrame(a, tt)
	refresh()
	if a.hints.live || a.last.LiveLoaded || len(a.last.Live.Workers) != 0 {
		t.Fatal("stopped review kept polling workers")
	}
}
