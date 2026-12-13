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
		TotalJobs:         8,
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
