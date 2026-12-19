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
