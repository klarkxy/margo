package tray

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
)

func TestTelemetryKPIScopeAndLabels(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "en"}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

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
		Usage:             llm.Usage{UncachedInput: 500, CacheRead: 1500, Output: 400},
		CacheHitRate:      0.75,
		AvgDurationSec:    12.5,
		AvgTokSec:         32.0,
	}

	loaded := panelFreshness{lastSuccess: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}

	val, sub := m.telemetrySuccessKPI(metrics, loaded)
	if val != "75.0%" {
		t.Fatalf("success value = %q, want 75.0%%", val)
	}
	for _, want := range []string{"3/4", "Failed 1"} {
		if !strings.Contains(sub, want) {
			t.Fatalf("success sub %q missing %q", sub, want)
		}
	}
	for _, unwanted := range []string{"RUN 1", "Q 2", "CXL 1"} {
		if strings.Contains(sub, unwanted) {
			t.Fatalf("success sub %q should omit %q", sub, unwanted)
		}
	}

	queuedOnlyVal, queuedOnlySub := m.telemetrySuccessKPI(api.Metrics{TotalJobs: 2, QueuedJobs: 2}, loaded)
	if queuedOnlyVal != "--" || !strings.Contains(queuedOnlySub, "0/0") || strings.Contains(queuedOnlySub, "Q 2") {
		t.Fatalf("queued-only success KPI = (%q, %q)", queuedOnlyVal, queuedOnlySub)
	}

	if !strings.Contains(strings.ToLower(m.Text("uAvgSpeed")), "end-to-end") {
		t.Fatalf("en uAvgSpeed = %q, want end-to-end label", m.Text("uAvgSpeed"))
	}
	speedVal, speedSub := m.telemetrySpeedKPI(metrics, loaded)
	if speedVal != "32.0 tok/s" || !strings.Contains(speedSub, "Avg duration") {
		t.Fatalf("speed KPI = (%q, %q)", speedVal, speedSub)
	}

	tokVal, tokSub := m.telemetryTokensKPI(metrics, loaded)
	if tokVal != "2.4K" || !strings.Contains(tokSub, "In 2.0K · Out 400") || strings.Contains(tokSub, "2/4") {
		t.Fatalf("partial tokens KPI = (%q, %q)", tokVal, tokSub)
	}
	gap := m.telemetryUsageGapLine(metrics)
	if !strings.Contains(gap, "2/4") || !strings.Contains(gap, "2") {
		t.Fatalf("usage gap banner = %q", gap)
	}

	noUsage := api.Metrics{TotalJobs: 2, DoneJobs: 2, UsageJobs: 0, MissingUsageJobs: 2}
	missTokVal, missTokSub := m.telemetryTokensKPI(noUsage, loaded)
	if missTokVal != "--" || !strings.Contains(missTokSub, "2") {
		t.Fatalf("missing-usage tokens KPI = (%q, %q), want '--' and missing count", missTokVal, missTokSub)
	}
	missCacheVal, _ := m.telemetryCacheKPI(noUsage, loaded)
	if missCacheVal != "--" {
		t.Fatalf("missing-usage cache KPI = %q, want '--'", missCacheVal)
	}

	unloaded := panelFreshness{}
	loadLine, loadStale := m.telemetryFreshnessLine(unloaded)
	if loadStale || !strings.Contains(loadLine, "Loading") {
		t.Fatalf("unloaded freshness = (%q, stale=%v)", loadLine, loadStale)
	}
	loadTokVal, loadTokSub := m.telemetryTokensKPI(api.Metrics{}, unloaded)
	if loadTokVal != "--" || !strings.Contains(loadTokSub, "Loading") {
		t.Fatalf("unloaded tokens KPI = (%q, %q)", loadTokVal, loadTokSub)
	}
	loadSuccVal, loadSuccSub := m.telemetrySuccessKPI(api.Metrics{}, unloaded)
	if loadSuccVal != "--" || !strings.Contains(loadSuccSub, "Loading") {
		t.Fatalf("unloaded success KPI = (%q, %q)", loadSuccVal, loadSuccSub)
	}

	initErr := panelFreshness{err: errors.New("connection refused")}
	errTokVal, errTokSub := m.telemetryTokensKPI(api.Metrics{}, initErr)
	if errTokVal != "--" || errTokSub != "--" {
		t.Fatalf("initial-error tokens KPI = (%q, %q), want ('--', '--')", errTokVal, errTokSub)
	}
	errSuccVal, errSuccSub := m.telemetrySuccessKPI(api.Metrics{}, initErr)
	if errSuccVal != "--" || errSuccSub != "--" {
		t.Fatalf("initial-error success KPI = (%q, %q), want ('--', '--')", errSuccVal, errSuccSub)
	}

	legacy := api.Metrics{
		TotalJobs:    1,
		DoneJobs:     1,
		Usage:        llm.Usage{UncachedInput: 500, CacheRead: 1500, Output: 400},
		CacheHitRate: 0.75,
	}
	legTokVal, legTokSub := m.telemetryTokensKPI(legacy, loaded)
	if legTokVal != "2.4K" || !strings.Contains(legTokSub, "In 2.0K · Out 400") {
		t.Fatalf("legacy tokens KPI = (%q, %q)", legTokVal, legTokSub)
	}
	legCacheVal, _ := m.telemetryCacheKPI(legacy, loaded)
	if legCacheVal != "75.0%" {
		t.Fatalf("legacy cache KPI = %q, want 75.0%%", legCacheVal)
	}

	mTok, mCache := telemetryModelUsage(api.ModelMetrics{Model: "m1", Runs: 2, UsageRuns: 0})
	if mTok != "--" || mCache != "--" {
		t.Fatalf("missing-usage model row = (%q, %q), want ('--', '--')", mTok, mCache)
	}
	if rTok := telemetryRepoUsage(api.RepoMetrics{Repo: "o/r", Runs: 2, UsageRuns: 0}); rTok != "--" {
		t.Fatalf("missing-usage repo row = %q, want '--'", rTok)
	}
	mTok2, mCache2 := telemetryModelUsage(api.ModelMetrics{Model: "m1", Runs: 1, UsageRuns: 1, Usage: llm.Usage{Output: 100}, CacheHitRate: 0.5})
	if mTok2 != "100" || mCache2 != "50.0%" {
		t.Fatalf("populated model row = (%q, %q)", mTok2, mCache2)
	}
}

func TestTelemetryFreshnessStaleAndRecovery(t *testing.T) {
	f := &fakeClient{
		status:  api.Status{Language: "en"},
		metrics: api.Metrics{TotalJobs: 1, DoneJobs: 1, SuccessRate: 1, UsageJobs: 1, Usage: llm.Usage{Output: 100}},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)

	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	_, initial := m.metricsSnapshot()
	if initial.err != nil || initial.lastSuccess.IsZero() {
		t.Fatalf("initial metricsLoadState = %+v, want fresh with timestamp", initial)
	}
	line, stale := m.telemetryFreshnessLine(initial)
	if stale || line != "" {
		t.Fatalf("freshness line = (%q, stale=%v)", line, stale)
	}

	f.metricsErr = errors.New("metrics query failed")
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("partial-failure refresh: %v", err)
	}
	_, degraded := m.metricsSnapshot()
	if !errors.Is(degraded.err, f.metricsErr) || degraded.lastSuccess != initial.lastSuccess {
		t.Fatalf("degraded metricsLoadState = %+v", degraded)
	}
	staleLine, stale := m.telemetryFreshnessLine(degraded)
	if !stale || !strings.Contains(staleLine, "stale") || !strings.Contains(staleLine, "metrics query failed") {
		t.Fatalf("stale line = (%q, stale=%v)", staleLine, stale)
	}
	_, cached := m.ConfigAndMetrics()
	if cached.DoneJobs != 1 {
		t.Fatalf("expected cached metrics to be retained, got %+v", cached)
	}

	f.metricsErr = nil
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("recovery refresh: %v", err)
	}
	_, recovered := m.metricsSnapshot()
	if recovered.err != nil {
		t.Fatalf("recovered metricsLoadState still has err: %+v", recovered)
	}
	recLine, stale := m.telemetryFreshnessLine(recovered)
	if stale || strings.Contains(recLine, "stale") {
		t.Fatalf("recovered line = (%q, stale=%v)", recLine, stale)
	}
}

func TestTelemetryTabsOmitModelProbes(t *testing.T) {
	m := NewModel(&fakeClient{status: api.Status{Language: "en"}})
	m.navigate(navTelemetry)
	view := ui.NewTester(m.View, 1180, 760)
	for _, key := range []string{"usageTab", "uLocalResources"} {
		if !view.HasText(m.Text(key)) {
			t.Fatalf("usage page missing tab %q: %q", m.Text(key), view.Texts())
		}
	}
	if view.HasText(m.Text("ovDoctorHealth")) {
		t.Fatalf("usage page still exposes the removed probes tab: %q", view.Texts())
	}
}

func TestTelemetryUsageScopeMixedOutcomes(t *testing.T) {
	metrics := api.Metrics{
		TotalJobs:         9,
		DoneJobs:          4,
		ErrorJobs:         2,
		CanceledJobs:      1,
		RunningJobs:       2,
		QueuedJobs:        3,
		UsageJobs:         5,
		FinishedUsageJobs: 4,
		MissingUsageJobs:  2,
	}
	if finished, coverageDenom := telemetryFinishedAttempts(metrics), metrics.FinishedUsageJobs+metrics.MissingUsageJobs; finished != 6 || coverageDenom != 6 {
		t.Fatalf("fixture finished = %d, coverage denominator = %d, want 6 and 6", finished, coverageDenom)
	}
	if sum := metrics.DoneJobs + metrics.ErrorJobs + metrics.CanceledJobs + metrics.RunningJobs; sum != metrics.TotalJobs {
		t.Fatalf("fixture status sum = %d, TotalJobs = %d", sum, metrics.TotalJobs)
	}
	loaded := panelFreshness{lastSuccess: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	cases := []struct {
		lang  string
		scope string
		gap   string
		full  string
		none  string
	}{
		{
			lang:  "en",
			scope: "Scope: all 9 attempts (finished 6 = succeeded 4 + failed 2; canceled 1, running 2) · queued 3",
			gap:   "Finished attempts with usage: 4/6 (2 missing usage)",
			full:  "Usage coverage for finished attempts: 6/6 (none missing)",
			none:  "No finished attempt samples yet",
		},
		{
			lang:  "zh",
			scope: "数据范围：全部审查 9 次（已结束 6 = 成功 4 + 失败 2；取消 1 · 运行中 2） · 排队 3",
			gap:   "已结束审查用量覆盖 4/6（2 次缺少用量记录）",
			full:  "已结束审查用量覆盖 6/6（无缺失）",
			none:  "暂无已结束审查样本",
		},
		{
			lang:  "ja",
			scope: "対象範囲：全レビュー 9 件（完了 6 = 成功 4 + 失敗 2；キャンセル 1・実行中 2）・待機 3",
			gap:   "完了レビューの使用量カバー 4/6（2 件で使用量データなし）",
			full:  "完了レビューの使用量カバー 6/6（欠損なし）",
			none:  "完了したレビューのサンプルはまだありません",
		},
	}
	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			m := NewModel(&fakeClient{status: api.Status{Language: tc.lang}})
			if _, err := m.Refresh(context.Background()); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if meta := m.telemetryUsageMetaLine(metrics, loaded); !strings.Contains(meta, tc.scope) {
				t.Fatalf("meta = %q, want %q", meta, tc.scope)
			}
			if got := m.telemetryUsageGapLine(metrics); got != tc.gap {
				t.Fatalf("gap = %q, want %q", got, tc.gap)
			}
			if got := m.telemetryUsageCoverageLine(metrics, loaded); got != tc.gap {
				t.Fatalf("coverage = %q, want %q", got, tc.gap)
			}
			full := metrics
			full.MissingUsageJobs = 0
			full.FinishedUsageJobs = 6
			full.UsageJobs = 6
			if got := m.telemetryUsageCoverageLine(full, loaded); got != tc.full {
				t.Fatalf("full coverage = %q, want %q", got, tc.full)
			}
			unfinished := api.Metrics{TotalJobs: 2, CanceledJobs: 1, RunningJobs: 1, QueuedJobs: 1}
			if got := m.telemetryUsageCoverageLine(unfinished, loaded); got != tc.none {
				t.Fatalf("unfinished coverage = %q, want %q", got, tc.none)
			}
		})
	}
}

func TestTelemetryUsageScopeRangesAndBounds(t *testing.T) {
	loc := time.Local
	until := time.Date(2026, 12, 24, 13, 8, 0, 0, loc)
	todayStart := time.Date(2026, 12, 24, 0, 0, 0, 0, loc)
	day24Start := until.Add(-24 * time.Hour)
	weekStart := time.Date(2026, 12, 21, 0, 0, 0, 0, loc)
	crossYearStart := time.Date(2025, 12, 15, 0, 0, 0, 0, loc)
	crossYearEnd := time.Date(2026, 1, 14, 10, 0, 0, 0, loc)

	if got := formatUsageRangeBounds(api.MetricsRangeToday, &todayStart, &until); got != "00:00–13:08" {
		t.Fatalf("today bounds = %q, want 00:00–13:08", got)
	}
	if got := formatUsageRangeBounds(api.MetricsRange24h, &day24Start, &until); got != "12-23 13:08–13:08" {
		t.Fatalf("24h bounds = %q, want 12-23 13:08–13:08", got)
	}
	if got := formatUsageRangeBounds(api.MetricsRangeWeek, &weekStart, &until); got != "12-21–12-24" {
		t.Fatalf("week bounds = %q, want 12-21–12-24", got)
	}
	if got := formatUsageRangeBounds(api.MetricsRange30d, &crossYearStart, &crossYearEnd); got != "2025-12-15–2026-01-14" {
		t.Fatalf("cross-year bounds = %q, want 2025-12-15–2026-01-14", got)
	}

	loaded := panelFreshness{lastSuccess: until}
	metrics := api.Metrics{
		Range:      api.MetricsRangeToday,
		RangeSince: &todayStart,
		RangeUntil: &until,
		TotalJobs:  5,
		DoneJobs:   4,
		ErrorJobs:  1,
		QueuedJobs: 2,
	}
	for _, tc := range []struct {
		lang string
		want string
	}{
		{lang: "zh", want: "数据范围：今天 (00:00–13:08) · 审查 5 次（已结束 5 = 成功 4 + 失败 1；取消 0 · 运行中 0） · 排队 2"},
		{lang: "en", want: "Scope: Today (00:00–13:08) · 5 attempts (finished 5 = succeeded 4 + failed 1; canceled 0, running 0) · queued 2"},
		{lang: "ja", want: "対象範囲：今日 (00:00–13:08)・レビュー 5 件（完了 5 = 成功 4 + 失敗 1；キャンセル 0・実行中 0）・待機 2"},
	} {
		m := NewModel(&fakeClient{status: api.Status{Language: tc.lang}})
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatalf("refresh (%s): %v", tc.lang, err)
		}
		if meta := m.telemetryUsageMetaLine(metrics, loaded); !strings.Contains(meta, tc.want) {
			t.Fatalf("meta (%s) = %q, want %q", tc.lang, meta, tc.want)
		}
	}
}

func TestTelemetryRangeSwitchErrorsAndLegacyFallback(t *testing.T) {
	allMetrics := api.Metrics{
		Range:     api.MetricsRangeAll,
		TotalJobs: 10,
		DoneJobs:  9,
		ErrorJobs: 1,
		UsageJobs: 10,
		Usage:     llm.Usage{UncachedInput: 10000, Output: 2000},
	}
	todayMetrics := api.Metrics{
		Range:     api.MetricsRangeToday,
		TotalJobs: 2,
		DoneJobs:  2,
		UsageJobs: 2,
		Usage:     llm.Usage{UncachedInput: 1000, Output: 200},
	}
	f := &fakeClient{
		status:  api.Status{Language: "en"},
		metrics: allMetrics,
		metricsByRange: map[string]api.Metrics{
			api.MetricsRangeToday: todayMetrics,
		},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	if m.UsageRange() != api.MetricsRangeAll {
		t.Fatalf("default usage range = %q, want all", m.UsageRange())
	}

	// Switch to today and wait for async load.
	done := make(chan struct{}, 4)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	m.SetUsageRange(api.MetricsRangeToday)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async range refresh")
	}
	snap := m.usageMetricsSnapshot()
	if snap.selectedRange != api.MetricsRangeToday || snap.loadedRange != api.MetricsRangeToday || snap.metrics.TotalJobs != 2 {
		t.Fatalf("after switching to today: %+v", snap)
	}

	// Failing while switching to another range must not pretend today's data belongs to week.
	f.mu.Lock()
	f.metricsErr = errors.New("week read failed")
	f.mu.Unlock()
	m.SetUsageRange(api.MetricsRangeWeek)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for failed week range refresh")
	}
	snap = m.usageMetricsSnapshot()
	if snap.selectedRange != api.MetricsRangeWeek || snap.loadedRange != api.MetricsRangeToday || snap.freshness.err == nil {
		t.Fatalf("failed switch state = %+v", snap)
	}
	m.SetActivePage(PageTelemetry)
	view := ui.NewTester(m.View, 1180, 760)
	view.Frame()
	texts := strings.Join(view.Texts(), " | ")
	if strings.Contains(texts, formatTokens(todayMetrics.Usage.Total())) || !strings.Contains(texts, "week read failed") {
		t.Fatalf("failed range switch showed wrong-range data or dropped error: %q", texts)
	}

	// Legacy daemon ignores ?range=... and returns Range=="": fall back honestly to all-time with notice.
	f.mu.Lock()
	f.metricsErr = nil
	f.metricsLegacyIgnore = true
	f.metrics = api.Metrics{TotalJobs: 10, DoneJobs: 9, ErrorJobs: 1, UsageJobs: 10, Usage: llm.Usage{UncachedInput: 10000, Output: 2000}}
	f.mu.Unlock()
	m.SetUsageRange(api.MetricsRangeMonth)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for legacy fallback refresh")
	}
	snap = m.usageMetricsSnapshot()
	if !snap.unsupported || snap.loadedRange != api.MetricsRangeAll {
		t.Fatalf("legacy daemon snapshot = %+v, want unsupported=true loadedRange=all", snap)
	}
	view.Frame()
	if !view.HasText(m.Text("uRangeUnsupported")) {
		t.Fatalf("legacy daemon missing fallback notice: %q", view.Texts())
	}
	if !strings.Contains(strings.Join(view.Texts(), " "), "Scope: all 10 attempts") {
		t.Fatalf("legacy daemon should label scope as all-time: %q", view.Texts())
	}
}

type blockingRangeClient struct {
	*fakeClient
	started chan struct{}
	release chan struct{}
	first   bool
}

func (c *blockingRangeClient) MetricsRange(ctx context.Context, window string) (api.Metrics, error) {
	c.mu.Lock()
	isFirst := !c.first && window == api.MetricsRangeToday
	if isFirst {
		c.first = true
	}
	c.mu.Unlock()
	if isFirst {
		close(c.started)
		<-c.release
		return api.Metrics{}, errors.New("stale async range timeout")
	}
	return c.fakeClient.MetricsRange(ctx, window)
}

func TestTelemetryOlderSameRangeAsyncDoesNotOverwriteNewerRefresh(t *testing.T) {
	todayMetrics := api.Metrics{
		Range:     api.MetricsRangeToday,
		TotalJobs: 3,
		DoneJobs:  3,
		UsageJobs: 3,
		Usage:     llm.Usage{UncachedInput: 1500, Output: 500},
	}
	client := &blockingRangeClient{
		fakeClient: &fakeClient{
			status:  api.Status{Language: "en"},
			metrics: api.Metrics{Range: api.MetricsRangeAll, TotalJobs: 10},
			metricsByRange: map[string]api.Metrics{
				api.MetricsRangeToday: todayMetrics,
			},
		},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	m := NewModel(client)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	done := make(chan struct{}, 4)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}

	// Start slow async range switch to today.
	m.SetUsageRange(api.MetricsRangeToday)
	<-client.started

	// Periodic Refresh for the same range ("today") completes first with fresh metrics.
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("periodic refresh: %v", err)
	}
	snap := m.usageMetricsSnapshot()
	if snap.loadedRange != api.MetricsRangeToday || snap.metrics.TotalJobs != 3 || snap.freshness.err != nil {
		t.Fatalf("after periodic refresh: %+v", snap)
	}

	// Now release the older in-flight async request which returns an error.
	close(client.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stale async request to finish")
	}

	snap = m.usageMetricsSnapshot()
	if snap.loadedRange != api.MetricsRangeToday || snap.metrics.TotalJobs != 3 || snap.freshness.err != nil {
		t.Fatalf("stale async response overwrote newer refresh: %+v", snap)
	}
}
