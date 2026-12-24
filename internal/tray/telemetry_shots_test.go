package tray

import (
	"context"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func telemetryShotMetrics(rows int, partial bool, long bool) api.Metrics {
	usage := llm.Usage{UncachedInput: 50000, CacheRead: 150000, CacheWrite: 10000, Output: 40000, Reasoning: 12000}
	metrics := api.Metrics{
		TotalJobs:         15,
		DoneJobs:          13,
		ErrorJobs:         1,
		RunningJobs:       1,
		QueuedJobs:        1,
		SuccessRate:       13.0 / 14.0,
		UsageJobs:         14,
		FinishedUsageJobs: 14,
		Usage:             usage,
		CacheHitRate:      150000.0 / 210000.0,
		AvgDurationSec:    12.5,
		AvgTokSec:         32.0,
		Recent: []api.RunMetric{
			{AttemptID: "run-1", Repo: "klarkxy/margo", Number: 154, Model: "magpie/klarkxy/deepseek-v4.1-flash", Status: "done", DurationSec: 12.5, Usage: usage, HasUsage: true, CacheHitRate: 150000.0 / 210000.0, OutputTokSec: 32},
			{AttemptID: "run-2", Repo: "acme-organization/very-long-repository-name-that-needs-tooltip-to-read-the-full-identifier-1234567890", Number: 28, Model: "provider-group/very-long-model-name-that-needs-tooltip-to-read-the-full-identifier-1234567890", Status: "error", DurationSec: 8.2, Usage: llm.Usage{UncachedInput: 12000, CacheRead: 30000, Output: 9000}, HasUsage: true, CacheHitRate: 30000.0 / 42000.0, OutputTokSec: 18.4},
		},
	}
	if partial {
		metrics.MissingUsageJobs = 3
		metrics.FinishedUsageJobs = 11
	} else {
		metrics.UsageJobs = 14
		metrics.FinishedUsageJobs = 14
	}
	for i := 0; i < rows; i++ {
		model := fmt.Sprintf("provider-%d/model-%02d", i, i)
		repo := fmt.Sprintf("acme/repo-%02d", i)
		if long && i == 0 {
			model = "provider-group/very-long-model-name-that-needs-tooltip-to-read-the-full-identifier-1234567890"
			repo = "acme-organization/very-long-repository-name-that-needs-tooltip-to-read-the-full-identifier-1234567890"
		}
		if long && i == 1 {
			model = "klarkxy/deepseek-v4.1-flash"
			repo = "klarkxy/margo"
		}
		u := llm.Usage{UncachedInput: 5000, CacheRead: 15000, Output: 4000}
		metrics.ByModel = append(metrics.ByModel, api.ModelMetrics{
			Model: model, Runs: 16 - i, UsageRuns: 14 - i, Usage: u, CacheHitRate: 0.75, AvgDuration: 12.5, AvgTokSec: 28,
		})
		metrics.ByRepo = append(metrics.ByRepo, api.RepoMetrics{
			Repo: repo, Runs: 16 - i, UsageRuns: 14 - i, Usage: u, AvgDuration: 12.5,
		})
	}
	return metrics
}

func TestWorkbenchShotsTelemetry(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		dir = os.Getenv("MARGO_SHOTS")
	}
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	status := api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"}
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{
		{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude},
		{Name: "acme-organization/very-long-repository-name-that-needs-tooltip-to-read-the-full-identifier-1234567890", WatchMode: store.RepoWatchInclude},
	}
	perfSnap := telemetryTestPerfSnapshot(time.Now().Add(-30 * time.Minute).Truncate(time.Minute).UTC())
	render := func(m *Model, name string, width, height int) {
		t.Helper()
		_ = ui.Render(m.View, width, height, 1)
		time.Sleep(40 * time.Millisecond)
		img := ui.Render(m.View, width, height, 1)
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := png.Encode(file, img); err != nil {
			t.Fatal(err)
		}
	}
	newModel := func(client *fakeClient) *Model {
		m := NewModel(client)
		m.SetWindowVisible(true)
		m.SetActivePage(PageTelemetry)
		m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		return m
	}
	setErr := func(client *fakeClient, metricsErr, perfErr error) {
		client.mu.Lock()
		client.metricsErr = metricsErr
		client.perfErr = perfErr
		client.mu.Unlock()
	}
	refresh := func(m *Model) {
		t.Helper()
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	// Partial coverage with long names and a long list, at the three baseline sizes.
	longClient := &fakeClient{status: status, cfg: cfg, hasCfg: true, metrics: telemetryShotMetrics(12, true, true), perfSnap: perfSnap}
	longModel := newModel(longClient)
	longModel.telemetryTab = telemetryUsage
	for _, size := range baselineSizes {
		render(longModel, fmt.Sprintf("t15-usage-longlist-%dx%d", size.w, size.h), size.w, size.h)
	}
	longModel.telemetryTab = telemetryResources
	refresh(longModel)
	for _, size := range baselineSizes {
		render(longModel, fmt.Sprintf("t15-resources-%dx%d", size.w, size.h), size.w, size.h)
	}

	renderAll := func(m *Model, prefix string) {
		t.Helper()
		for _, size := range baselineSizes {
			render(m, fmt.Sprintf("%s-%dx%d", prefix, size.w, size.h), size.w, size.h)
		}
	}

	// Few rows.
	fewClient := &fakeClient{status: status, cfg: cfg, hasCfg: true, metrics: telemetryShotMetrics(1, false, true), perfSnap: perfSnap}
	fewModel := newModel(fewClient)
	fewModel.telemetryTab = telemetryUsage
	renderAll(fewModel, "t15-usage-few")

	// Time-sliced view ("Today" with scoped data).
	shotUntil := time.Date(2026, 12, 24, 13, 8, 0, 0, time.Local)
	shotTodayStart := time.Date(2026, 12, 24, 0, 0, 0, 0, time.Local)
	todayMetrics := telemetryShotMetrics(2, false, false)
	todayMetrics.Range = api.MetricsRangeToday
	todayMetrics.RangeSince = &shotTodayStart
	todayMetrics.RangeUntil = &shotUntil
	todayMetrics.TotalJobs = 4
	todayMetrics.DoneJobs = 3
	todayMetrics.ErrorJobs = 1
	todayMetrics.RunningJobs = 0
	todayMetrics.SuccessRate = 0.75
	todayMetrics.UsageJobs = 4
	todayMetrics.FinishedUsageJobs = 4
	todayClient := &fakeClient{
		status:  status,
		cfg:     cfg,
		hasCfg:  true,
		metrics: telemetryShotMetrics(4, false, false),
		metricsByRange: map[string]api.Metrics{
			api.MetricsRangeToday: todayMetrics,
		},
		perfSnap: perfSnap,
	}
	todayModel := newModel(todayClient)
	todayModel.telemetryTab = telemetryUsage
	todayModel.mu.Lock()
	todayModel.usageRange = api.MetricsRangeToday
	todayModel.mu.Unlock()
	refresh(todayModel)
	renderAll(todayModel, "t15-usage-today")

	// Latest read failed but old values remain (metrics and resources).
	staleClient := &fakeClient{status: status, cfg: cfg, hasCfg: true, metrics: telemetryShotMetrics(4, true, true), perfSnap: perfSnap}
	staleModel := newModel(staleClient)
	staleModel.telemetryTab = telemetryUsage
	setErr(staleClient, fmt.Errorf("metrics query failed: connection refused"), nil)
	refresh(staleModel)
	renderAll(staleModel, "t15-usage-stale")
	staleModel.telemetryTab = telemetryResources
	refresh(staleModel)
	setErr(staleClient, nil, fmt.Errorf("perf query failed: connection refused"))
	refresh(staleModel)
	renderAll(staleModel, "t15-resources-stale")

	// First read with no samples at all.
	emptyClient := &fakeClient{status: status, cfg: cfg, hasCfg: true}
	emptyModel := newModel(emptyClient)
	emptyModel.telemetryTab = telemetryUsage
	renderAll(emptyModel, "t15-usage-empty")
	emptyModel.telemetryTab = telemetryResources
	refresh(emptyModel)
	renderAll(emptyModel, "t15-resources-empty")

	// First read failure with no previous value.
	errorClient := &fakeClient{status: status, cfg: cfg, hasCfg: true}
	setErr(errorClient, fmt.Errorf("metrics first read failed"), fmt.Errorf("perf first read failed"))
	errorModel := newModel(errorClient)
	errorModel.telemetryTab = telemetryUsage
	renderAll(errorModel, "t15-usage-first-error")
	errorModel.telemetryTab = telemetryResources
	refresh(errorModel)
	renderAll(errorModel, "t15-resources-first-error")

	// Platform without system CPU samples.
	unsupported := perfSnap
	unsupported.SystemSupported = false
	unsupported.Live.SystemCPU = -1
	for i := range unsupported.Timeline {
		unsupported.Timeline[i].SystemCPU = -1
	}
	unsupportedClient := &fakeClient{status: status, cfg: cfg, hasCfg: true, metrics: telemetryShotMetrics(4, false, true), perfSnap: unsupported}
	unsupportedModel := newModel(unsupportedClient)
	unsupportedModel.telemetryTab = telemetryResources
	refresh(unsupportedModel)
	render(unsupportedModel, "t15-resources-unsupported-1180x760", 1180, 760)
}
