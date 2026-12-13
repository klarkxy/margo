package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func hasLegacyUsage(u llm.Usage) bool {
	return u.Total() > 0 || u.Reasoning > 0
}

func (m *Model) telemetryFreshnessLine(freshness panelFreshness) (string, bool) {
	if freshness.err != nil {
		return m.panelWarning("navTelemetry", freshness), true
	}
	if freshness.lastSuccess.IsZero() {
		return m.Text("uLoadingMetrics"), false
	}
	return "", false
}

func (m *Model) telemetryUsageGapLine(metrics api.Metrics) string {
	if metrics.MissingUsageJobs <= 0 {
		return ""
	}
	return fmt.Sprintf(m.Text("uUsageGap"), metrics.FinishedUsageJobs, metrics.FinishedUsageJobs+metrics.MissingUsageJobs, metrics.MissingUsageJobs)
}

func (m *Model) telemetryPendingSub(freshness panelFreshness) (string, bool) {
	if !freshness.lastSuccess.IsZero() {
		return "", false
	}
	if freshness.err != nil {
		return "--", true
	}
	return m.Text("uLoadingMetrics"), true
}

func (m *Model) telemetryTokensKPI(metrics api.Metrics, freshness panelFreshness) (string, string) {
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		return "--", sub
	}
	inTok := metrics.Usage.UncachedInput + metrics.Usage.CacheRead + metrics.Usage.CacheWrite
	inOut := fmt.Sprintf("%s %s · %s %s", m.Text("uIn"), formatTokens(inTok), m.Text("uOut"), formatTokens(metrics.Usage.Output))
	if metrics.UsageJobs == 0 {
		if metrics.MissingUsageJobs > 0 {
			return "--", fmt.Sprintf(m.Text("uUsageMissOnly"), metrics.MissingUsageJobs)
		}
		if hasLegacyUsage(metrics.Usage) {
			return formatTokens(metrics.Usage.Total()), inOut
		}
		return "--", m.Text("uNoUsage")
	}
	return formatTokens(metrics.Usage.Total()), inOut
}

func (m *Model) telemetryCacheKPI(metrics api.Metrics, freshness panelFreshness) (string, string) {
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		return "--", sub
	}
	if metrics.UsageJobs == 0 && !(metrics.MissingUsageJobs == 0 && hasLegacyUsage(metrics.Usage)) {
		return "--", m.Text("uNoUsage")
	}
	return formatPercent(metrics.CacheHitRate), formatTokens(metrics.Usage.CacheRead)
}

func telemetryModelUsage(mm api.ModelMetrics) (tokens, cache string) {
	if mm.UsageRuns == 0 && !hasLegacyUsage(mm.Usage) {
		return "--", "--"
	}
	return formatTokens(mm.Usage.Total()), formatPercent(mm.CacheHitRate)
}

func telemetryRepoUsage(rm api.RepoMetrics) string {
	if rm.UsageRuns == 0 && !hasLegacyUsage(rm.Usage) {
		return "--"
	}
	return formatTokens(rm.Usage.Total())
}

func (m *Model) telemetrySpeedKPI(metrics api.Metrics, freshness panelFreshness) (string, string) {
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		return "--", sub
	}
	val := "--"
	if metrics.AvgTokSec > 0 {
		val = fmt.Sprintf("%.1f tok/s", metrics.AvgTokSec)
	}
	return val, fmt.Sprintf("%s %s", m.Text("uAvgDur"), formatDurationSec(metrics.AvgDurationSec))
}

func (m *Model) telemetrySuccessKPI(metrics api.Metrics, freshness panelFreshness) (string, string) {
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		return "--", sub
	}
	finished := metrics.DoneJobs + metrics.ErrorJobs
	val := "--"
	if finished > 0 {
		rate := metrics.SuccessRate
		if rate == 0 && metrics.DoneJobs > 0 {
			rate = float64(metrics.DoneJobs) / float64(finished)
		}
		val = formatPercent(rate)
	}
	sub := fmt.Sprintf("%d/%d", metrics.DoneJobs, finished)
	if metrics.ErrorJobs > 0 {
		sub += " · " + fmt.Sprintf("%s %d", m.Text("uFailed"), metrics.ErrorJobs)
	}
	return val, sub
}

type perfBucket struct {
	start       time.Time
	sysPeak     float64
	margoPeak   float64
	workers     int
	workerLimit int
	jobs        int
	samples     int
}

func bucketPerfTimeline(samples []perf.Sample, end time.Time, bucketCount int, width time.Duration) []perfBucket {
	out := make([]perfBucket, bucketCount)
	if bucketCount < 1 || width <= 0 {
		return out[:0]
	}
	start0 := end.Add(-time.Duration(bucketCount) * width)
	for i := range out {
		out[i].start = start0.Add(time.Duration(i) * width)
		out[i].sysPeak = -1
	}
	for _, s := range samples {
		idx := int(s.At.Sub(start0) / width)
		if idx < 0 || idx >= bucketCount {
			continue
		}
		b := &out[idx]
		b.samples++
		if s.SystemCPU >= 0 && (b.sysPeak < 0 || s.SystemCPU > b.sysPeak) {
			b.sysPeak = s.SystemCPU
		}
		if s.MargoCPU > b.margoPeak {
			b.margoPeak = s.MargoCPU
		}
		b.workers = s.Workers
		b.workerLimit = s.WorkerLimit
		b.jobs = s.RunningJobs
	}
	return out
}

func perfSysCPUAvg(p state.Perf) float64 {
	if p.Samples == 0 {
		return 0
	}
	return p.SysCPUSum / float64(p.Samples)
}

func perfSubprocCPUSec(p state.Perf) float64 { return float64(p.SubprocCPUMs) / 1000 }

func perfToolSec(p state.Perf) float64 { return float64(p.ToolMs) / 1000 }

func attemptPerfTooltipLine(p state.Perf) string {
	line := fmt.Sprintf("CPU: subproc %.1fs (%d, peak %d) · tools %.1fs (%d)",
		perfSubprocCPUSec(p), p.Subprocs, p.PeakSubprocs, perfToolSec(p), p.ToolCalls)
	if p.Samples > 0 {
		line += fmt.Sprintf(" · sys avg %.0f%% peak %.0f%% · margo peak %.0f%%", perfSysCPUAvg(p), p.SysCPUPeak, p.MargoCPUPeak)
	}
	return line
}

func attemptPerfTooltip(p state.Perf) string {
	tip := fmt.Sprintf("Subprocess CPU: %.1fs (%d started, peak %d)\nTool time: %.1fs (%d calls)",
		perfSubprocCPUSec(p), p.Subprocs, p.PeakSubprocs, perfToolSec(p), p.ToolCalls)
	if p.Samples > 0 {
		tip += fmt.Sprintf("\nSystem CPU: avg %.0f%%, peak %.0f%% · margo peak %.0f%%", perfSysCPUAvg(p), p.SysCPUPeak, p.MargoCPUPeak)
	}
	return tip
}

func perfPercentText(v float64) string {
	if v < 0 {
		return "--"
	}
	return fmt.Sprintf("%.0f%%", v)
}

func perfMBText(mb float64) string {
	if mb <= 0 {
		return "--"
	}
	return fmt.Sprintf("%.0f MB", mb)
}

func (m *Model) telemetryLocalResources(c *ui.Context, pal palette) {
	snap, freshness := m.perfSnapshot()
	loaded := !freshness.lastSuccess.IsZero()

	startedHour := 0
	for _, s := range snap.Timeline {
		startedHour += s.SubprocsStarted
	}
	priority := snap.Priority
	if priority == "" {
		priority = "--"
	}
	workersVal := fmt.Sprintf("%d/%d", snap.Live.Workers, snap.Live.WorkerLimit)
	if !loaded {
		workersVal = "--"
	}
	subVal := fmt.Sprintf("%d / %d", snap.Live.SubprocsActive, startedHour)
	if !loaded {
		subVal = "--"
	}

	ui.Column(c).
		FillWidth().
		Padding(14, 18, 14, 18).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Text(c, m.Text("uLocalResources")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
				uiKPICard(c, m.Text("uSysCPU"), perfPercentText(snap.Live.SystemCPU), "", nil)
				uiKPICard(c, m.Text("uMargoCPU"), perfPercentText(snap.Live.MargoCPU), "", nil)
				uiKPICard(c, m.Text("uMemory"), perfMBText(snap.Live.MemoryMB), "", nil)
				uiKPICard(c, m.Text("uSubprocs"), subVal, m.Text("uSubprocsSub"), nil)
				uiKPICard(c, m.Text("uWorkerSlots"), workersVal, m.Text("uWorkerSlotsSub"), nil)
				uiKPICard(c, m.Text("uPriority"), priority, "", nil)
			})

			if len(snap.Timeline) > 0 {
				end := snap.Timeline[len(snap.Timeline)-1].At.Add(5 * time.Second)
				buckets := bucketPerfTimeline(snap.Timeline, end, 60, time.Minute)
				var sysBars, margoBars []uiBarItem
				for i, b := range buckets {
					label := ""
					local := b.start.Local()
					if local.Minute()%15 == 0 {
						label = local.Format("15:04")
					}
					tooltip := fmt.Sprintf("%s · %s %s · margo %s · %s %d/%d · %s %d",
						local.Format("15:04"),
						m.Text("uSysCPU"), perfPercentText(b.sysPeak),
						perfPercentText(b.margoPeak),
						m.Text("uWorkerSlots"), b.workers, b.workerLimit,
						m.Text("uJobs"), b.jobs)
					sysVal := b.sysPeak
					if sysVal < 0 {
						sysVal = 0
					}
					sysBars = append(sysBars, uiBarItem{
						Key:     fmt.Sprintf("sys:%d", i),
						Label:   label,
						Value:   sysVal,
						Tooltip: tooltip,
						Color:   pal.Info,
					})
					margoBars = append(margoBars, uiBarItem{
						Key:     fmt.Sprintf("margo:%d", i),
						Label:   label,
						Value:   b.margoPeak,
						Tooltip: tooltip,
						Color:   pal.Accent,
					})
				}
				ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
					ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
						ui.Text(c, m.Text("uSystemCPUHour")).FontSize(12).Bold().TextColor(pal.TextMuted)
						uiBarChart(c, sysBars, 0, 150)
					})
					ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
						ui.Text(c, m.Text("uMargoCPUHour")).FontSize(12).Bold().TextColor(pal.TextMuted)
						uiBarChart(c, margoBars, 0, 150)
					})
				})
			}
		})
}

func doctorProbeFailed(dr store.DoctorResult) bool {
	return !dr.SystemOK || !dr.ToolsOK || !dr.CacheOK || strings.TrimSpace(dr.Error) != ""
}

func (m *Model) telemetryPage(c *ui.Context) {
	pal := pal(c)
	metrics, freshness := m.metricsSnapshot()
	loaded := !freshness.lastSuccess.IsZero()
	freshLine, stale := m.telemetryFreshnessLine(freshness)
	usageGapLine := m.telemetryUsageGapLine(metrics)
	tokVal, tokSub := m.telemetryTokensKPI(metrics, freshness)
	cacheVal, cacheSub := m.telemetryCacheKPI(metrics, freshness)
	speedVal, speedSub := m.telemetrySpeedKPI(metrics, freshness)
	successVal, successSub := m.telemetrySuccessKPI(metrics, freshness)
	totalTok := metrics.Usage.Total()

	ui.Scroll(c).Key(fmt.Sprintf("telemetry:%d", m.telemetryTab)).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:telemetry").Padding(20, 24, 24, 24).Gap(16).Transition(uiPanelTransition).Children(func() {
			if freshLine != "" || usageGapLine != "" {
				bannerColor := pal.TextMuted
				if stale {
					bannerColor = pal.Danger
				}
				ui.Column(c).
					FillWidth().
					Padding(10, 14, 10, 14).
					Gap(4).
					Draw(func(p *ui.Painter, r ui.Rect) {
						drawPanel(p, r, pal.Surface, pal.Border)
					}).
					Children(func() {
						if freshLine != "" {
							ui.Text(c, freshLine).FontSize(12).Bold().TextColor(bannerColor).MaxLines(2).Ellipsis("...")
						}
						if usageGapLine != "" {
							ui.Text(c, usageGapLine).FontSize(12).Bold().TextColor(pal.Warning).MaxLines(2).Ellipsis("...")
						}
					})
			}

			switch m.telemetryTab {
			case telemetryResources:
				m.telemetryLocalResources(c, pal)
				return
			}

			ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
				uiKPICard(c, m.Text("uTotalTokens"), tokVal, tokSub, nil)
				uiKPICard(c, m.Text("uCacheRate"), cacheVal, cacheSub, nil)
				uiKPICard(c, m.Text("uAvgSpeed"), speedVal, speedSub, nil)
				uiKPICard(c, m.Text("uSuccessRate"), successVal, successSub, nil)
			})

			if totalTok > 0 {
				ui.Column(c).
					FillWidth().
					Padding(14, 18, 14, 18).
					Gap(10).
					Draw(func(p *ui.Painter, r ui.Rect) {
						drawPanel(p, r, pal.Surface, pal.Border)
					}).
					Children(func() {
						ui.Text(c, m.Text("uComposition")).FontSize(12).Bold().TextColor(pal.TextMuted)
						reasonShown := max(0, min(metrics.Usage.Reasoning, metrics.Usage.Output))
						nonReasonOut := metrics.Usage.Output - reasonShown
						segs := []uiSegment{
							{m.Text("uCacheRead"), float64(metrics.Usage.CacheRead), pal.Info},
							{m.Text("uCacheWrite"), float64(metrics.Usage.CacheWrite), pal.Accent},
							{m.Text("uUncachedIn"), float64(metrics.Usage.UncachedInput), pal.Warning},
							{m.Text("uOutput"), float64(nonReasonOut), pal.Success},
							{m.Text("uReasoning"), float64(reasonShown), pal.Danger},
						}
						uiStackedBar(c, segs)
						ui.Row(c).FillWidth().Gap(16).Wrap().Children(func() {
							for _, s := range segs {
								ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
									ui.Box(c).Size(10, 8).Background(s.Color).Shrink(0)
									ui.Text(c, s.Label).FontSize(12).Bold().TextColor(pal.TextMuted)
									ui.Text(c, formatTokens(int(s.Value))).FontSize(12).Bold().TextColor(pal.Text)
								})
							}
						})
					})
			}

			if metrics.TotalJobs == 0 {
				emptyMsg := m.Text("uNoMetrics")
				if !loaded {
					if freshness.err != nil {
						emptyMsg = m.panelWarning("navTelemetry", freshness)
					} else {
						emptyMsg = m.Text("uLoadingMetrics")
					}
				}
				m.sidebarEmpty(c, emptyMsg)
			} else {
				if len(metrics.Recent) > 0 {
					var tokBars, durBars, cpuBars []uiBarItem
					for i := len(metrics.Recent) - 1; i >= 0; i-- {
						rm := metrics.Recent[i]
						tokColor := pal.Accent
						if rm.Status == "error" {
							tokColor = pal.Danger
						}
						hasRunUsage := rm.HasUsage || hasLegacyUsage(rm.Usage) || rm.OutputTokSec > 0
						tokTooltip := fmt.Sprintf("%s#%d (%s)\nTokens: -- (%s)", rm.Repo, rm.Number, rm.Model, m.Text("uUsageMiss"))
						if hasRunUsage {
							tokTooltip = fmt.Sprintf("%s#%d (%s)\nTokens: %s | Cache: %s", rm.Repo, rm.Number, rm.Model, formatTokens(rm.Usage.Total()), formatPercent(rm.CacheHitRate))
						}
						if rm.Perf != nil {
							tokTooltip += fmt.Sprintf("\n%s", attemptPerfTooltipLine(*rm.Perf))
						}
						tokBars = append(tokBars, uiBarItem{Key: fmt.Sprintf("tok:%s", rm.AttemptID), Value: float64(rm.Usage.Total()), Tooltip: tokTooltip, Color: tokColor})
						cpuTooltip := fmt.Sprintf("%s#%d\n%s", rm.Repo, rm.Number, m.Text("uPerfMiss"))
						var cpuVal float64
						if rm.Perf != nil {
							cpuVal = perfSubprocCPUSec(*rm.Perf)
							cpuTooltip = fmt.Sprintf("%s#%d\n%s", rm.Repo, rm.Number, attemptPerfTooltip(*rm.Perf))
						}
						cpuBars = append(cpuBars, uiBarItem{Key: fmt.Sprintf("cpu:%s", rm.AttemptID), Value: cpuVal, Tooltip: cpuTooltip, Color: pal.Warning})
						durTooltip := fmt.Sprintf("%s#%d\nDuration: %s | E2E: --", rm.Repo, rm.Number, formatDurationSec(rm.DurationSec))
						if hasRunUsage && rm.OutputTokSec > 0 {
							durTooltip = fmt.Sprintf("%s#%d\nDuration: %s | E2E: %.1f tok/s", rm.Repo, rm.Number, formatDurationSec(rm.DurationSec), rm.OutputTokSec)
						}
						durBars = append(durBars, uiBarItem{Key: fmt.Sprintf("dur:%s", rm.AttemptID), Value: rm.DurationSec, Tooltip: durTooltip, Color: pal.Info})
					}

					ui.Row(c).FillWidth().Gap(14).Wrap().Children(func() {
						ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
							ui.Text(c, m.Text("uRecentTokens")).FontSize(12).Bold().TextColor(pal.TextMuted)
							uiBarChart(c, tokBars, 0, 150)
						})
						ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
							ui.Text(c, m.Text("uRecentSpeed")).FontSize(12).Bold().TextColor(pal.TextMuted)
							uiBarChart(c, durBars, 0, 150)
						})
						ui.Column(c).Grow(1).MinWidth(260).Gap(8).Children(func() {
							ui.Text(c, m.Text("uRecentCPU")).FontSize(12).Bold().TextColor(pal.TextMuted)
							uiBarChart(c, cpuBars, 0, 150)
						})
					})
				}

				ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Wrap().Children(func() {
					ui.Column(c).
						Grow(1).
						MinWidth(260).
						Padding(14).
						Gap(8).
						Draw(func(p *ui.Painter, r ui.Rect) {
							drawPanel(p, r, pal.Surface, pal.Border)
						}).
						Children(func() {
							ui.Text(c, m.Text("uByModel")).FontSize(12).Bold().TextColor(pal.TextMuted)
							for _, mm := range metrics.ByModel {
								tokText, cacheText := telemetryModelUsage(mm)
								ui.Row(c).FillWidth().Wrap().Padding(8).Background(pal.SurfaceMuted).Radius(6).Gap(8).AlignItems(ui.Center).Children(func() {
									uiCodeChip(c, mm.Model)
									ui.Text(c, fmt.Sprintf("%d %s", mm.Runs, m.Text("uRuns"))).FontSize(12).Bold().TextColor(pal.TextDim)
									ui.Spacer(c)
									ui.Text(c, tokText).FontSize(12).Bold().TextColor(pal.Text)
									uiBadge(c, cacheText, toneSuccess)
								})
							}
						})

					ui.Column(c).
						Grow(1).
						MinWidth(260).
						Padding(14).
						Gap(8).
						Draw(func(p *ui.Painter, r ui.Rect) {
							drawPanel(p, r, pal.Surface, pal.Border)
						}).
						Children(func() {
							ui.Text(c, m.Text("uByRepo")).FontSize(12).Bold().TextColor(pal.TextMuted)
							for _, rm := range metrics.ByRepo {
								ui.Row(c).FillWidth().Wrap().Padding(8).Background(pal.SurfaceMuted).Radius(6).Gap(8).AlignItems(ui.Center).Children(func() {
									if uiButtonSmall(c, rm.Repo, btnSecondary).Tooltip(m.Text("navRepos")).Clicked() {
										m.openRepoList(rm.Repo)
									}
									ui.Text(c, fmt.Sprintf("%d %s", rm.Runs, m.Text("uRuns"))).FontSize(12).Bold().TextColor(pal.TextDim)
									ui.Spacer(c)
									ui.Text(c, telemetryRepoUsage(rm)).FontSize(12).Bold().TextColor(pal.Text)
									ui.Text(c, formatDurationSec(rm.AvgDuration)).FontSize(12).Bold().TextColor(pal.TextMuted)
								})
							}
						})
				})
			}

		})
	})
}

func doctorPill(c *ui.Context, label string, ok bool) {
	t := toneSuccess
	if !ok {
		t = toneDanger
	}
	uiBadge(c, label, t)
}
