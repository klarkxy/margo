package tray

import (
	"context"
	"errors"
	"image"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestTelemetryKPIScopeAndLabels(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "en"}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	// Queued/running/canceled jobs must not count as failures or pull success rate down.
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

	// Zero finished jobs with queued jobs must show "--", not 0%.
	queuedOnlyVal, queuedOnlySub := m.telemetrySuccessKPI(api.Metrics{TotalJobs: 2, QueuedJobs: 2}, loaded)
	if queuedOnlyVal != "--" || !strings.Contains(queuedOnlySub, "0/0") || strings.Contains(queuedOnlySub, "Q 2") {
		t.Fatalf("queued-only success KPI = (%q, %q)", queuedOnlyVal, queuedOnlySub)
	}

	// Speed is explicitly labeled end-to-end.
	if !strings.Contains(strings.ToLower(m.Text("uAvgSpeed")), "end-to-end") {
		t.Fatalf("en uAvgSpeed = %q, want end-to-end label", m.Text("uAvgSpeed"))
	}
	speedVal, speedSub := m.telemetrySpeedKPI(metrics, loaded)
	if speedVal != "32.0 tok/s" || !strings.Contains(speedSub, "Avg duration") {
		t.Fatalf("speed KPI = (%q, %q)", speedVal, speedSub)
	}

	// Partial usage coverage uses finished jobs (2/4) so canceled jobs with usage don't dilute the gap.
	tokVal, tokSub := m.telemetryTokensKPI(metrics, loaded)
	if tokVal != "2.4K" || !strings.Contains(tokSub, "In 2.0K · Out 400") || strings.Contains(tokSub, "2/4") {
		t.Fatalf("partial tokens KPI = (%q, %q)", tokVal, tokSub)
	}
	gap := m.telemetryUsageGapLine(metrics)
	if !strings.Contains(gap, "2/4") || !strings.Contains(gap, "2") {
		t.Fatalf("usage gap banner = %q", gap)
	}

	// Missing usage for all finished jobs must not masquerade as zero tokens or 0% cache hit.
	noUsage := api.Metrics{TotalJobs: 2, DoneJobs: 2, UsageJobs: 0, MissingUsageJobs: 2}
	missTokVal, missTokSub := m.telemetryTokensKPI(noUsage, loaded)
	if missTokVal != "--" || !strings.Contains(missTokSub, "2") {
		t.Fatalf("missing-usage tokens KPI = (%q, %q), want '--' and missing count", missTokVal, missTokSub)
	}
	missCacheVal, _ := m.telemetryCacheKPI(noUsage, loaded)
	if missCacheVal != "--" {
		t.Fatalf("missing-usage cache KPI = %q, want '--'", missCacheVal)
	}

	// Unloaded initial state says loading instead of confirmed "no data" or "0/0".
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

	// Initial fetch error before any load must show "--" (not "Loading" or "0/0").
	initErr := panelFreshness{err: errors.New("connection refused")}
	errTokVal, errTokSub := m.telemetryTokensKPI(api.Metrics{}, initErr)
	if errTokVal != "--" || errTokSub != "--" {
		t.Fatalf("initial-error tokens KPI = (%q, %q), want ('--', '--')", errTokVal, errTokSub)
	}
	errSuccVal, errSuccSub := m.telemetrySuccessKPI(api.Metrics{}, initErr)
	if errSuccVal != "--" || errSuccSub != "--" {
		t.Fatalf("initial-error success KPI = (%q, %q), want ('--', '--')", errSuccVal, errSuccSub)
	}

	// Legacy service responses (no usage_jobs/missing_usage_jobs) still display non-zero usage and cache rate.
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

	// Model/repo rows show "--" when UsageRuns == 0 and no legacy usage, and values when usage is present.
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
	initial := m.metricsLoadState()
	if initial.err != nil || initial.lastSuccess.IsZero() {
		t.Fatalf("initial metricsLoadState = %+v, want fresh with timestamp", initial)
	}
	line, stale := m.telemetryFreshnessLine(initial)
	if stale || line != "" {
		t.Fatalf("freshness line = (%q, stale=%v)", line, stale)
	}

	// Partial refresh failure marks metrics stale while retaining last good snapshot.
	f.metricsErr = errors.New("metrics query failed")
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("partial-failure refresh: %v", err)
	}
	degraded := m.metricsLoadState()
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

	// Recovery clears stale state.
	f.metricsErr = nil
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("recovery refresh: %v", err)
	}
	recovered := m.metricsLoadState()
	if recovered.err != nil {
		t.Fatalf("recovered metricsLoadState still has err: %+v", recovered)
	}
	recLine, stale := m.telemetryFreshnessLine(recovered)
	if stale || strings.Contains(recLine, "stale") {
		t.Fatalf("recovered line = (%q, stale=%v)", recLine, stale)
	}
}

func TestDoctorRowMetaIncludesProtocolTimeAndSanitizedError(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "en"}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	checked := time.Date(2026, 12, 6, 15, 4, 5, 0, time.UTC)
	proto, checkedAt, errSummary := m.doctorRowMeta(store.DoctorResult{
		Provider:  "openai",
		Model:     "gpt-5",
		Protocol:  llm.ProtocolOpenAIResponses,
		CheckedAt: checked,
		Error:     "tool check: Bearer sk-secret1234567890abcdef failed\nstack trace",
	})
	if proto != llm.ProtocolOpenAIResponses {
		t.Fatalf("proto = %q, want %q", proto, llm.ProtocolOpenAIResponses)
	}
	wantTime := checked.Local().Format("2006-01-02 15:04:05")
	if !strings.Contains(checkedAt, wantTime) {
		t.Fatalf("checkedAt = %q, want %q", checkedAt, wantTime)
	}
	if strings.Contains(errSummary, "sk-secret1234567890abcdef") || !strings.Contains(errSummary, "[REDACTED]") {
		t.Fatalf("errSummary not sanitized: %q", errSummary)
	}

	proto2, checkedAt2, errSummary2 := m.doctorRowMeta(store.DoctorResult{})
	if proto2 != "--" || checkedAt2 != "Probe time unknown" || errSummary2 != "" {
		t.Fatalf("zero doctorRowMeta = (%q, %q, %q)", proto2, checkedAt2, errSummary2)
	}
}

func imageHasApproxRGB(img *image.RGBA, r, g, b uint8) bool {
	diff := func(a, b uint8) uint8 {
		if a > b {
			return a - b
		}
		return b - a
	}
	for i := 0; i < len(img.Pix); i += 4 {
		if img.Pix[i+3] < 200 {
			continue
		}
		if diff(img.Pix[i], r) <= 4 && diff(img.Pix[i+1], g) <= 4 && diff(img.Pix[i+2], b) <= 4 {
			return true
		}
	}
	return false
}

func TestTelemetryDoctorPanelCollapsedHighlightAndEmptyState(t *testing.T) {
	newModel := func() *Model {
		m := NewModel(&fakeClient{status: api.Status{Language: "en"}})
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		return m
	}

	t.Run("collapsed failure highlights coral and expands on click", func(t *testing.T) {
		m := newModel()
		metrics := api.Metrics{
			Doctor: []store.DoctorResult{
				{Provider: "openai", Model: "gpt-5", SystemOK: true, ToolsOK: true, CacheOK: true},
				{Provider: "anthropic", Model: "claude-sonnet", SystemOK: true, ToolsOK: false, CacheOK: true, Error: "tool check failed"},
			},
		}
		view := ui.NewTester(func(c *ui.Context) {
			m.telemetryDoctorPanel(c, darkPalette, metrics)
		}, 700, 320)
		if !view.HasText("2 probes · 1 failed") {
			t.Fatalf("collapsed failure summary missing: %v", view.Texts())
		}
		if view.HasText("gpt-5") {
			t.Fatal("probe cards should stay hidden while collapsed")
		}
		img := view.Image()
		if !imageHasApproxRGB(img, 0xFF, 0x2E, 0x55) {
			t.Fatal("collapsed failure panel should render coral accent/summary highlight")
		}
		if imageHasApproxRGB(img, 0x2B, 0xFF, 0x88) {
			t.Fatal("collapsed failure panel should not render lime accent")
		}
		if err := view.Click("2 probes · 1 failed"); err != nil {
			t.Fatalf("expand doctor panel: %v", err)
		}
		if !m.doctorOpen || !view.HasText("gpt-5") || !view.HasText("claude-sonnet") {
			t.Fatalf("clicking summary did not expand probe cards: open=%v texts=%v", m.doctorOpen, view.Texts())
		}
	})

	t.Run("collapsed healthy uses lime accent without coral", func(t *testing.T) {
		m := newModel()
		metrics := api.Metrics{
			Doctor: []store.DoctorResult{
				{Provider: "openai", Model: "gpt-5", SystemOK: true, ToolsOK: true, CacheOK: true},
			},
		}
		view := ui.NewTester(func(c *ui.Context) {
			m.telemetryDoctorPanel(c, darkPalette, metrics)
		}, 700, 260)
		if !view.HasText("1 probes") {
			t.Fatalf("collapsed healthy summary missing: %v", view.Texts())
		}
		img := view.Image()
		if !imageHasApproxRGB(img, 0x2B, 0xFF, 0x88) {
			t.Fatal("healthy panel should render lime accent")
		}
		if imageHasApproxRGB(img, 0xFF, 0x2E, 0x55) {
			t.Fatal("healthy collapsed panel should not render coral highlight")
		}
	})

	t.Run("empty doctor has no collapsible toggle", func(t *testing.T) {
		m := newModel()
		view := ui.NewTester(func(c *ui.Context) {
			m.telemetryDoctorPanel(c, darkPalette, api.Metrics{})
		}, 700, 200)
		if !view.HasText(m.Text("ovDoctorHealth")) || !view.HasText(m.Text("ovNoDoctor")) {
			t.Fatalf("empty doctor panel texts = %v", view.Texts())
		}
		if view.HasText("0 probes") {
			t.Fatal("empty doctor panel should not render 0 probes summary")
		}
		for _, node := range view.AccessAll() {
			if node.Role == ui.RoleButton {
				t.Fatalf("empty doctor panel should not render an expandable button: %+v", node)
			}
		}
	})

	t.Run("empty doctor with error highlights coral without toggle", func(t *testing.T) {
		m := newModel()
		view := ui.NewTester(func(c *ui.Context) {
			m.telemetryDoctorPanel(c, darkPalette, api.Metrics{DoctorError: "probe timeout"})
		}, 700, 200)
		if !view.HasText("probe timeout") || view.HasText(m.Text("ovNoDoctor")) {
			t.Fatalf("empty doctor error texts = %v", view.Texts())
		}
		img := view.Image()
		if !imageHasApproxRGB(img, 0xFF, 0x2E, 0x55) || imageHasApproxRGB(img, 0x2B, 0xFF, 0x88) {
			t.Fatal("empty doctor error panel should highlight coral instead of lime")
		}
		for _, node := range view.AccessAll() {
			if node.Role == ui.RoleButton {
				t.Fatalf("empty doctor error panel should not render an expandable button: %+v", node)
			}
		}
	})
}
