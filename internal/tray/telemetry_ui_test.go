package tray

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/store"
)

type usageReadCounter struct {
	*fakeClient
	metricsReads atomic.Int32
	perfReads    atomic.Int32
}

func (c *usageReadCounter) Metrics(ctx context.Context) (api.Metrics, error) {
	c.metricsReads.Add(1)
	return c.fakeClient.Metrics(ctx)
}

func (c *usageReadCounter) MetricsRange(ctx context.Context, window string) (api.Metrics, error) {
	c.metricsReads.Add(1)
	return c.fakeClient.MetricsRange(ctx, window)
}

func (c *usageReadCounter) Perf(ctx context.Context) (perf.Snapshot, error) {
	c.perfReads.Add(1)
	return c.fakeClient.Perf(ctx)
}

func telemetryTestPerfSnapshot(base time.Time) perf.Snapshot {
	var timeline []perf.Sample
	for m := 0; m < 8; m++ {
		timeline = append(timeline, perf.Sample{
			At:              base.Add(time.Duration(m) * time.Minute),
			SystemCPU:       float64(30 + m*5),
			MargoCPU:        float64(5 + m),
			MemoryMB:        float64(120 + m*3),
			Workers:         1,
			WorkerLimit:     2,
			RunningJobs:     1,
			SubprocsActive:  2,
			SubprocsStarted: 1,
		})
	}
	for m := 20; m < 26; m++ {
		timeline = append(timeline, perf.Sample{
			At:              base.Add(time.Duration(m) * time.Minute),
			SystemCPU:       60,
			MargoCPU:        8,
			MemoryMB:        float64(180 + m),
			Workers:         2,
			WorkerLimit:     2,
			RunningJobs:     2,
			SubprocsActive:  3,
			SubprocsStarted: 2,
		})
	}
	timeline = append(timeline, perf.Sample{
		At:              base.Add(26 * time.Minute),
		SystemCPU:       -1,
		MargoCPU:        12,
		MemoryMB:        220,
		Workers:         2,
		WorkerLimit:     2,
		RunningJobs:     2,
		SubprocsActive:  3,
		SubprocsStarted: 1,
	})
	last := timeline[len(timeline)-1].At
	live := perf.Sample{
		At:             last,
		SystemCPU:      42,
		MargoCPU:       7,
		MemoryMB:       234,
		Workers:        2,
		WorkerLimit:    2,
		RunningJobs:    2,
		SubprocsActive: 3,
	}
	return perf.Snapshot{
		Cores:           16,
		Priority:        "below-normal",
		SystemSupported: true,
		Live:            live,
		Timeline:        timeline,
	}
}

func TestUIUsageCoverageAndJump(t *testing.T) {
	const (
		longModel = "provider-group/very-long-model-name-that-needs-tooltip-to-read-the-full-identifier-1234567890"
		longRepo  = "acme-organization/very-long-repository-name-that-needs-tooltip-to-read-the-full-identifier-1234567890"
	)
	usage := llm.Usage{UncachedInput: 50000, CacheRead: 150000, CacheWrite: 10000, Output: 40000, Reasoning: 12000}
	metrics := api.Metrics{
		TotalJobs:         6,
		DoneJobs:          3,
		ErrorJobs:         1,
		RunningJobs:       1,
		QueuedJobs:        2,
		CanceledJobs:      1,
		SuccessRate:       0.75,
		UsageJobs:         3,
		FinishedUsageJobs: 2,
		MissingUsageJobs:  2,
		Usage:             usage,
		CacheHitRate:      150000.0 / 210000.0,
		AvgDurationSec:    12.5,
		AvgTokSec:         32.0,
		ByModel: []api.ModelMetrics{
			{Model: longModel, Runs: 5, UsageRuns: 3, Usage: usage, CacheHitRate: 150000.0 / 210000.0, AvgDuration: 12.5, AvgTokSec: 32},
			{Model: "short/model", Runs: 3, UsageRuns: 0},
		},
		ByRepo: []api.RepoMetrics{
			{Repo: longRepo, Runs: 5, UsageRuns: 3, Usage: usage, AvgDuration: 12.5},
			{Repo: "acme/short", Runs: 3, UsageRuns: 0},
			{Repo: "acme/third", Runs: 1},
			{Repo: "acme/fourth", Runs: 1},
			{Repo: "acme/fifth", Runs: 1},
			{Repo: "acme/sixth", Runs: 1},
		},
		Recent: []api.RunMetric{
			{AttemptID: "run-1", Repo: longRepo, Number: 1, Model: longModel, Status: "done", DurationSec: 12.5, Usage: usage, HasUsage: true, CacheHitRate: 150000.0 / 210000.0, OutputTokSec: 32},
		},
	}
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{
		{Name: longRepo, WatchMode: store.RepoWatchInclude},
		{Name: "acme/short", WatchMode: store.RepoWatchInclude},
	}
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	client := &usageReadCounter{fakeClient: &fakeClient{
		status:   api.Status{Language: "en"},
		cfg:      cfg,
		hasCfg:   true,
		metrics:  metrics,
		perfSnap: telemetryTestPerfSnapshot(base),
	}}
	m := NewModel(client)
	expectReads := func(metricsWant, perfWant int32, stage string) {
		t.Helper()
		if got := client.metricsReads.Load(); got != metricsWant {
			t.Fatalf("%s: metrics reads = %d, want %d", stage, got, metricsWant)
		}
		if got := client.perfReads.Load(); got != perfWant {
			t.Fatalf("%s: perf reads = %d, want %d", stage, got, perfWant)
		}
	}
	refresh := func() {
		t.Helper()
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatalf("refresh: %v", err)
		}
	}

	// Hidden window: initial config load reads metrics once, perf stays untouched.
	refresh()
	expectReads(1, 0, "initial hidden refresh")
	refresh()
	expectReads(1, 0, "second hidden refresh")

	m.SetWindowVisible(true)
	m.SetActivePage(PageWorkbench)
	refresh()
	expectReads(2, 0, "visible workbench refresh")
	m.SetActivePage(PageTelemetry)
	refresh()
	expectReads(3, 1, "visible telemetry refresh")
	m.telemetryTab = telemetryResources
	refresh()
	expectReads(4, 2, "resources tab refresh")
	m.SetWindowVisible(false)
	refresh()
	expectReads(4, 2, "hidden telemetry refresh")

	// Back to the usage tab for rendering checks.
	m.SetWindowVisible(true)
	m.telemetryTab = telemetryUsage
	view := ui.NewTester(m.View, 1180, 760)
	view.Frame()

	labels := []string{m.Text("uTotalTokens"), m.Text("uFinishedAttempts"), m.Text("uSuccessRate")}
	wideRects := make([]ui.Rect, len(labels))
	for i, label := range labels {
		r, ok := view.Find(label)
		if !ok || r.W <= 0 || r.H <= 0 {
			t.Fatalf("wide usage page missing KPI label %q: %q", label, view.Texts())
		}
		wideRects[i] = r
	}
	for i := 1; i < len(wideRects); i++ {
		if wideRects[i].X <= wideRects[i-1].X {
			t.Fatalf("wide summary band should lay out three columns: %+v", wideRects)
		}
		if d := wideRects[i].Y - wideRects[0].Y; d < -1 || d > 1 {
			t.Fatalf("wide summary band columns share one row: %+v", wideRects)
		}
	}
	if got := telemetryCardColumns(1180, 4); got != 4 {
		t.Fatalf("1180 summary columns = %d, want 4", got)
	}
	if got := telemetryCardColumns(480, 4); got != 2 {
		t.Fatalf("480 summary columns = %d, want 2", got)
	}
	if got := telemetryCardColumns(360, 4); got != 1 {
		t.Fatalf("360 summary columns = %d, want 1", got)
	}

	// Diagnostics are collapsed, while repository usage is visible.
	if view.HasText(m.Text("uAvgSpeed")) || view.HasText(m.Text("uByModel")) || !view.HasText(m.Text("uRepoRanking")) {
		t.Fatalf("unexpected default usage sections: %q", view.Texts())
	}
	if err := view.Click(m.Text("uUsageDetails")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	// Content outside charts must expose every KPI value, its unit and denominator.
	for _, want := range []string{
		formatTokens(usage.Total()),
		"In 210.0K · Out 40.0K",
		formatPercent(150000.0 / 210000.0),
		"150.0K / 210.0K total input",
		"32.0 tok/s",
		"Avg duration 12.5s",
		"75.0%",
		"3/4 · Failed 1",
		fmt.Sprintf(m.Text("uUsageGap"), 2, 4, 2),
	} {
		if !view.HasText(want) {
			t.Fatalf("wide usage page missing %q: %q", want, view.Texts())
		}
	}
	for _, want := range []string{
		m.Text("uColModel"), m.Text("uColRepo"), m.Text("uColRuns"), m.Text("uColTokens"), m.Text("uColCache"), m.Text("uColAvgDur"), "12.5s",
	} {
		if !view.HasText(want) {
			t.Fatalf("usage tables missing %q: %q", want, view.Texts())
		}
	}
	_, usageFreshness := m.metricsSnapshot()
	meta := m.telemetryUsageMetaLine(metrics, usageFreshness)
	wantScope := "Scope: all 6 attempts (finished 4 = succeeded 3 + failed 1; canceled 1, running 1) · queued 2"
	if !strings.Contains(meta, wantScope) {
		t.Fatalf("usage scope meta line = %q, want %q", meta, wantScope)
	}
	if !view.HasText(meta) {
		t.Fatalf("usage page missing scope meta line %q", meta)
	}

	// Reasoning stays inside Output; the breakdown never double counts it.
	cr, cw, uiIn, out, reason := telemetryCompositionValues(usage)
	if cr+cw+uiIn+out+reason != usage.Total() || reason != usage.Reasoning || out+reason != usage.Output {
		t.Fatalf("composition values = %d/%d/%d/%d/%d, total %d", cr, cw, uiIn, out, reason, usage.Total())
	}
	overReason := llm.Usage{UncachedInput: 10, Output: 20, Reasoning: 99}
	_, _, _, out2, reason2 := telemetryCompositionValues(overReason)
	if reason2 != 20 || out2 != 0 {
		t.Fatalf("reasoning exceeded output: out=%d reason=%d", out2, reason2)
	}

	// Narrow layouts keep cards inside the window and wrap into two or one column.
	view.SetSize(480, 750)
	view.Frame()
	telemetryNoOverflow(t, view, 480, 750)
	firstRow := 0
	var rowY float32
	for _, label := range labels {
		r, ok := view.Find(label)
		if !ok || r.W <= 0 || r.H <= 0 {
			t.Fatalf("480 usage page missing KPI label %q: %q", label, view.Texts())
		}
		if r.Y >= 0 && r.Y+r.H <= 750 {
			if firstRow == 0 {
				rowY = r.Y
				firstRow++
			} else if r.Y-rowY < -1 || r.Y-rowY > 1 {
				// second row starts below; break the same-row count
				break
			} else {
				firstRow++
			}
		}
	}
	if firstRow != 2 {
		t.Fatalf("480 summary band first row columns = %d, want 2", firstRow)
	}
	view.SetSize(360, 550)
	view.Frame()
	telemetryNoOverflow(t, view, 360, 550)
	for _, label := range labels {
		if !view.HasText(label) {
			t.Fatalf("360 usage page missing KPI label %q: %q", label, view.Texts())
		}
	}

	// Long names stay inside their columns and keep the full text available.
	view.SetSize(1180, 760)
	view.Frame()
	modelRect := revealTelemetryLabel(t, view, longModel, 1180, 760)
	if modelRect.X+modelRect.W > 1180 {
		t.Fatalf("long model name overflowed: %+v", modelRect)
	}
	fullName := false
	for _, a := range view.AccessAll() {
		if a.Name == longModel && a.Description == longModel {
			fullName = true
			break
		}
	}
	if !fullName {
		t.Fatal("long model name does not expose its full text")
	}
	// The repository ranking is above diagnostics; start at the top again.
	view = ui.NewTester(m.View, 1180, 760)
	view.Frame()
	if view.HasText("acme/sixth") {
		t.Fatal("repository ranking should reveal only the top five by default")
	}
	allRepos := fmt.Sprintf(m.Text("uAllRepos"), 6)
	if err := view.Click(allRepos); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if !view.HasText("acme/sixth") {
		t.Fatal("expanded repository ranking omitted the sixth entry")
	}
	revealTelemetryLabel(t, view, longRepo, 1180, 760)
	repoButton, ok := view.AccessByRole(ui.RoleButton, longRepo)
	if !ok || repoButton.Description != longRepo || repoButton.Bounds.W <= 0 {
		t.Fatalf("long repo link missing full-name description: %+v (found %t)", repoButton, ok)
	}
	if repoButton.Bounds.X+repoButton.Bounds.W > 1180 {
		t.Fatalf("long repo link overflowed: %+v", repoButton.Bounds)
	}
	view.ClickAt(repoButton.Bounds.X+repoButton.Bounds.W/2, repoButton.Bounds.Y+repoButton.Bounds.H/2)
	view.Frame()
	if m.ActivePage() != PageRepos || m.destination() != navRepositories || m.repoTab != reposList || m.repoQuery != longRepo || !m.repoShortcutQuery {
		t.Fatalf("repo shortcut did not open filtered repository list: page=%d dest=%d tab=%d query=%q shortcut=%t",
			m.ActivePage(), m.destination(), m.repoTab, m.repoQuery, m.repoShortcutQuery)
	}
	// Normal navigation clears the temporary shortcut filter and keeps ordinary searches.
	if err := view.Click(m.Text("navTelemetry")); err != nil {
		t.Fatalf("click telemetry navigation: %v", err)
	}
	view.Frame()
	if m.repoQuery != "" || m.repoShortcutQuery {
		t.Fatalf("leaving repositories kept shortcut filter: query=%q shortcut=%t", m.repoQuery, m.repoShortcutQuery)
	}
	if err := view.Click(m.Text("navRepos")); err != nil {
		t.Fatalf("click repositories navigation: %v", err)
	}
	view.Frame()
	if m.ActivePage() != PageRepos || m.repoQuery != "" || m.repoShortcutQuery {
		t.Fatalf("returning to repositories kept shortcut filter: page=%d query=%q shortcut=%t", m.ActivePage(), m.repoQuery, m.repoShortcutQuery)
	}

	// Stale metrics keep the old values while reporting the failed read, and recover.
	m.SetActivePage(PageWorkbench)
	client.mu.Lock()
	client.metricsErr = errors.New("metrics read failed")
	client.mu.Unlock()
	refresh()
	expectReads(5, 2, "stale metrics refresh")
	m.SetActivePage(PageTelemetry)
	view.Frame()
	if _, freshness := m.metricsSnapshot(); !errors.Is(freshness.err, client.metricsErr) || freshness.lastSuccess.IsZero() {
		t.Fatalf("stale metrics freshness = %+v", freshness)
	}
	if !view.HasText(formatTokens(usage.Total())) || !strings.Contains(strings.Join(view.Texts(), " "), "metrics read failed") {
		t.Fatalf("stale metrics lost old value or failure reason: %q", view.Texts())
	}
	m.SetActivePage(PageWorkbench)
	client.mu.Lock()
	client.metricsErr = nil
	client.mu.Unlock()
	refresh()
	expectReads(6, 2, "recovered metrics refresh")
	m.SetActivePage(PageTelemetry)
	view.Frame()
	if _, freshness := m.metricsSnapshot(); freshness.err != nil {
		t.Fatalf("recovered metrics freshness = %+v", freshness)
	}

	// Resources: range, live values, missing buckets and stale recovery.
	m.telemetryTab = telemetryResources
	refresh()
	expectReads(7, 3, "resources refresh")
	view.Frame()
	snap, perfFreshness := m.perfSnapshot()
	if perfFreshness.err != nil || perfFreshness.lastSuccess.IsZero() {
		t.Fatalf("perf freshness = %+v", perfFreshness)
	}
	buckets, missing := telemetryPerfCoverage(snap)
	if len(buckets) != 60 || missing == 0 || missing == 60 {
		t.Fatalf("buckets=%d missing=%d", len(buckets), missing)
	}
	missingMarked, samplePeak := false, false
	for _, b := range buckets {
		if b.samples == 0 && b.sysPeak == -1 {
			missingMarked = true
		}
		if b.samples > 0 && b.sysPeak >= 0 {
			samplePeak = true
		}
	}
	if !missingMarked || !samplePeak {
		t.Fatalf("bucket peaks/missing markers lost: missing=%t peaks=%t", missingMarked, samplePeak)
	}
	for _, want := range []string{
		m.Text("uSysCPU"), m.Text("uMargoCPU"), m.Text("uMemory"), m.Text("uSubprocs"), m.Text("uWorkerSlots"), m.Text("uPriority"),
		"42%", "7%", "234 MB", "2/2", "3 / 21", "below-normal",
		m.telemetryPerfMetaLine(snap, perfFreshness),
		fmt.Sprintf(m.Text("uPerfCoverage"), 60-missing, 60, missing),
		m.Text("uPerfMissingHint"),
	} {
		if !view.HasText(want) {
			t.Fatalf("resources page missing %q: %q", want, view.Texts())
		}
	}
	telemetryNoOverflow(t, view, 1180, 760)
	view.SetSize(480, 750)
	view.Frame()
	telemetryNoOverflow(t, view, 480, 750)
	view.SetSize(360, 550)
	view.Frame()
	telemetryNoOverflow(t, view, 360, 550)

	view.SetSize(1180, 760)
	client.mu.Lock()
	client.perfErr = errors.New("perf read failed")
	client.mu.Unlock()
	refresh()
	expectReads(8, 4, "stale perf refresh")
	view.Frame()
	if _, freshness := m.perfSnapshot(); !errors.Is(freshness.err, client.perfErr) || freshness.lastSuccess.IsZero() {
		t.Fatalf("stale perf freshness = %+v", freshness)
	}
	if !view.HasText("42%") || !strings.Contains(strings.Join(view.Texts(), " "), "perf read failed") {
		t.Fatalf("stale resources lost old value or failure reason: %q", view.Texts())
	}
	client.mu.Lock()
	client.perfErr = nil
	client.mu.Unlock()
	refresh()
	expectReads(9, 5, "recovered perf refresh")
	view.Frame()
	if _, freshness := m.perfSnapshot(); freshness.err != nil {
		t.Fatalf("recovered perf freshness = %+v", freshness)
	}

	// First read without samples shows placeholders and reasons instead of zeroes.
	emptyClient := &usageReadCounter{fakeClient: &fakeClient{
		status: api.Status{Language: "en"},
		cfg:    cfg,
		hasCfg: true,
	}}
	empty := NewModel(emptyClient)
	empty.SetWindowVisible(true)
	empty.SetActivePage(PageTelemetry)
	empty.telemetryTab = telemetryResources
	if _, err := empty.Refresh(context.Background()); err != nil {
		t.Fatalf("empty refresh: %v", err)
	}
	emptyView := ui.NewTester(empty.View, 1180, 760)
	emptyView.Frame()
	texts := strings.Join(emptyView.Texts(), " | ")
	if !strings.Contains(texts, "--") || !strings.Contains(texts, empty.Text("uNoSamples")) {
		t.Fatalf("empty resources did not show placeholders/reason: %q", texts)
	}
	if strings.Contains(texts, "0%") {
		t.Fatalf("empty resources rendered fake zero: %q", texts)
	}

	// A first read failure shows the reason and remains a placeholder.
	errorClient := &usageReadCounter{fakeClient: &fakeClient{
		status:     api.Status{Language: "en"},
		cfg:        cfg,
		hasCfg:     true,
		metricsErr: errors.New("metrics first read failed"),
		perfErr:    errors.New("perf first read failed"),
	}}
	failing := NewModel(errorClient)
	failing.SetWindowVisible(true)
	failing.SetActivePage(PageTelemetry)
	if _, err := failing.Refresh(context.Background()); err != nil {
		t.Fatalf("failing refresh: %v", err)
	}
	errorView := ui.NewTester(failing.View, 1180, 760)
	errorView.Frame()
	errorTexts := strings.Join(errorView.Texts(), " | ")
	if !strings.Contains(errorTexts, "metrics first read failed") || !strings.Contains(errorTexts, "--") {
		t.Fatalf("first metrics error did not show reason/placeholder: %q", errorTexts)
	}
	failing.telemetryTab = telemetryResources
	errorView.Frame()
	errorTexts = strings.Join(errorView.Texts(), " | ")
	if !strings.Contains(errorTexts, "perf first read failed") || !strings.Contains(errorTexts, "--") {
		t.Fatalf("first perf error did not show reason/placeholder: %q", errorTexts)
	}
	if strings.Contains(errorTexts, "0%") {
		t.Fatalf("first perf error rendered fake zero: %q", errorTexts)
	}
}

func TestTelemetrySystemCPUSamplingStates(t *testing.T) {
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		unsupported bool
		wantSub     string
	}{
		{name: "platform unsupported", unsupported: true, wantSub: "uPerfSystemUnsupportedShort"},
		{name: "supported warmup", unsupported: false, wantSub: "uNoSamples"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := telemetryTestPerfSnapshot(base)
			snap.SystemSupported = !tc.unsupported
			snap.Live.SystemCPU = -1
			client := &fakeClient{status: api.Status{Language: "en"}, cfg: store.DefaultConfig(), hasCfg: true, perfSnap: snap}
			m := NewModel(client)
			m.SetWindowVisible(true)
			m.SetActivePage(PageTelemetry)
			m.telemetryTab = telemetryResources
			if _, err := m.Refresh(context.Background()); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			view := ui.NewTester(m.View, 1180, 760)
			view.Frame()
			if !view.HasText(m.Text(tc.wantSub)) {
				t.Fatalf("resources missing %q: %q", m.Text(tc.wantSub), view.Texts())
			}
			header := m.Text("uPerfSystemUnsupported")
			if tc.unsupported {
				if !view.HasText(header) {
					t.Fatalf("resources missing unsupported header %q: %q", header, view.Texts())
				}
			} else if view.HasText(header) || view.HasText(m.Text("uPerfSystemUnsupportedShort")) {
				t.Fatalf("supported warmup reported unsupported: %q", view.Texts())
			}
		})
	}
}

func TestUIUsageRangeSwitchingAndEmptyRange(t *testing.T) {
	loc := time.Local
	until := time.Date(2026, 12, 24, 13, 8, 0, 0, loc)
	todayStart := time.Date(2026, 12, 24, 0, 0, 0, 0, loc)
	weekStart := time.Date(2026, 12, 21, 0, 0, 0, 0, loc)

	allUsage := llm.Usage{UncachedInput: 50000, CacheRead: 150000, Output: 40000}
	weekUsage := llm.Usage{UncachedInput: 10000, CacheRead: 30000, Output: 10000}
	client := &usageReadCounter{fakeClient: &fakeClient{
		status: api.Status{Language: "en"},
		cfg:    store.DefaultConfig(),
		hasCfg: true,
		metrics: api.Metrics{
			Range:        api.MetricsRangeAll,
			TotalJobs:    20,
			DoneJobs:     18,
			ErrorJobs:    2,
			SuccessRate:  0.9,
			UsageJobs:    20,
			Usage:        allUsage,
			CacheHitRate: 0.75,
		},
		metricsByRange: map[string]api.Metrics{
			api.MetricsRangeWeek: {
				Range:        api.MetricsRangeWeek,
				RangeSince:   &weekStart,
				RangeUntil:   &until,
				TotalJobs:    5,
				DoneJobs:     5,
				SuccessRate:  1.0,
				UsageJobs:    5,
				Usage:        weekUsage,
				CacheHitRate: 0.75,
			},
			api.MetricsRangeToday: {
				Range:      api.MetricsRangeToday,
				RangeSince: &todayStart,
				RangeUntil: &until,
				TotalJobs:  0,
			},
		},
	}}

	m := NewModel(client)
	m.SetWindowVisible(true)
	m.SetActivePage(PageTelemetry)
	done := make(chan struct{}, 8)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	view := ui.NewTester(m.View, 1180, 760)
	view.Frame()
	if !view.HasText(formatTokens(allUsage.Total())) {
		t.Fatalf("initial view missing all-time tokens: %q", view.Texts())
	}

	// Click "This week" and verify scoped metrics render.
	if err := view.Click(m.Text("uRangeWeek")); err != nil {
		t.Fatalf("click week range: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for week range load")
	}
	view.Frame()
	if m.UsageRange() != api.MetricsRangeWeek {
		t.Fatalf("usage range = %q, want week", m.UsageRange())
	}
	if !view.HasText(formatTokens(weekUsage.Total())) || !strings.Contains(strings.Join(view.Texts(), " "), "This week (12-21–12-24)") {
		t.Fatalf("week view missing expected tokens or scope: %q", view.Texts())
	}

	// Click "Today" (empty slice) and verify empty-in-range state keeps the switcher usable.
	if err := view.Click(m.Text("uRangeToday")); err != nil {
		t.Fatalf("click today range: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for today range load")
	}
	view.Frame()
	if !view.HasText(m.Text("uNoMetricsInRange")) {
		t.Fatalf("empty today slice missing empty-in-range message: %q", view.Texts())
	}
	if !view.HasText(m.Text("uRangeAll")) {
		t.Fatalf("empty today slice hid range switcher: %q", view.Texts())
	}

	// Verify narrow layout has no overflow with the range bar.
	view.SetSize(360, 550)
	view.Frame()
	telemetryNoOverflow(t, view, 360, 550)
}

func revealTelemetryLabel(t *testing.T, view *ui.Tester, label string, width, height int) ui.Rect {
	t.Helper()
	const statusBarHeight = 32
	for i := 0; i < 40; i++ {
		if r, ok := view.Find(label); ok && r.W > 0 && r.H > 0 && r.X >= 0 && r.Y >= 0 && r.X+r.W <= float32(width) && r.Y+r.H <= float32(height-statusBarHeight) {
			return r
		}
		view.Scroll(float32(width)/2, float32(height)/2, 0, 120)
		view.Frame()
	}
	t.Fatalf("scrolling never revealed %q in %dx%d: %q", label, width, height, view.Texts())
	return ui.Rect{}
}

func telemetryNoOverflow(t *testing.T, view *ui.Tester, width, height int) {
	t.Helper()
	for _, text := range view.Texts() {
		r, ok := view.Find(text)
		if !ok || r.W <= 0 || r.H <= 0 {
			continue
		}
		if r.X < -0.5 || r.Y < -0.5 || r.X+r.W > float32(width)+0.5 || r.Y+r.H > float32(height)+0.5 {
			t.Fatalf("label %q leaves the %dx%d window: %+v", text, width, height, r)
		}
	}
}
