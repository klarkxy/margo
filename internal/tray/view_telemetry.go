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

type usageRangeOption struct {
	key      string
	labelKey string
}

var usageRangeOptions = []usageRangeOption{
	{key: api.MetricsRangeToday, labelKey: "uRangeToday"},
	{key: api.MetricsRange24h, labelKey: "uRange24h"},
	{key: api.MetricsRangeWeek, labelKey: "uRangeWeek"},
	{key: api.MetricsRange7d, labelKey: "uRange7d"},
	{key: api.MetricsRangeMonth, labelKey: "uRangeMonth"},
	{key: api.MetricsRange30d, labelKey: "uRange30d"},
	{key: api.MetricsRangeAll, labelKey: "uRangeAll"},
}

func usageRangeIndex(rng string) int {
	norm := normalizeUsageRange(rng)
	for i, opt := range usageRangeOptions {
		if opt.key == norm {
			return i
		}
	}
	return len(usageRangeOptions) - 1
}

func (m *Model) usageRangeLabel(rng string) string {
	return m.Text(usageRangeOptions[usageRangeIndex(rng)].labelKey)
}

func formatUsageRangeBounds(rangeName string, since, until *time.Time) string {
	if since == nil || since.IsZero() {
		return ""
	}
	s := since.Local()
	if until == nil || until.IsZero() {
		if rangeName == api.MetricsRangeToday || rangeName == api.MetricsRange24h {
			return s.Format("01-02 15:04")
		}
		return s.Format("01-02")
	}
	u := until.Local()
	sameDay := s.Year() == u.Year() && s.Month() == u.Month() && s.Day() == u.Day()
	switch rangeName {
	case api.MetricsRangeToday:
		if sameDay {
			return fmt.Sprintf("%s–%s", s.Format("15:04"), u.Format("15:04"))
		}
		return fmt.Sprintf("%s–%s", s.Format("01-02 15:04"), u.Format("01-02 15:04"))
	case api.MetricsRange24h:
		if sameDay {
			return fmt.Sprintf("%s–%s", s.Format("15:04"), u.Format("15:04"))
		}
		return fmt.Sprintf("%s–%s", s.Format("01-02 15:04"), u.Format("15:04"))
	default:
		if sameDay {
			return fmt.Sprintf("%s %s–%s", s.Format("01-02"), s.Format("15:04"), u.Format("15:04"))
		}
		if s.Year() != u.Year() {
			return fmt.Sprintf("%s–%s", s.Format("2006-01-02"), u.Format("2006-01-02"))
		}
		return fmt.Sprintf("%s–%s", s.Format("01-02"), u.Format("01-02"))
	}
}

func hasLegacyUsage(u llm.Usage) bool {
	return u.Total() > 0 || u.Reasoning > 0
}

// telemetryFinishedAttempts is the single definition of a finished attempt
// shared by the scope line, the success KPI, and usage coverage: succeeded and
// failed attempts count, while canceled and running attempts do not.
func telemetryFinishedAttempts(metrics api.Metrics) int {
	return metrics.DoneJobs + metrics.ErrorJobs
}

func (m *Model) telemetryFreshnessLine(freshness panelFreshness) (string, bool) {
	return m.telemetryFreshnessLineFor("navTelemetry", freshness)
}

func (m *Model) telemetryFreshnessLineFor(label string, freshness panelFreshness) (string, bool) {
	if freshness.err != nil {
		return m.panelWarning(label, freshness), true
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
	return fmt.Sprintf(m.Text("uUsageGap"), metrics.FinishedUsageJobs, telemetryFinishedAttempts(metrics), metrics.MissingUsageJobs)
}

func (m *Model) telemetryUsageMetaLine(metrics api.Metrics, freshness panelFreshness) string {
	if freshness.lastSuccess.IsZero() {
		return ""
	}
	rng := normalizeUsageRange(metrics.Range)
	var line string
	if rng == api.MetricsRangeAll {
		line = fmt.Sprintf(m.Text("uUsageScope"),
			metrics.TotalJobs,
			telemetryFinishedAttempts(metrics),
			metrics.DoneJobs,
			metrics.ErrorJobs,
			metrics.CanceledJobs,
			metrics.RunningJobs,
		)
	} else {
		label := m.usageRangeLabel(rng)
		if span := formatUsageRangeBounds(rng, metrics.RangeSince, metrics.RangeUntil); span != "" {
			label = fmt.Sprintf("%s (%s)", label, span)
		}
		line = fmt.Sprintf(m.Text("uUsageScopeRange"),
			label,
			metrics.TotalJobs,
			telemetryFinishedAttempts(metrics),
			metrics.DoneJobs,
			metrics.ErrorJobs,
			metrics.CanceledJobs,
			metrics.RunningJobs,
		)
	}
	line += fmt.Sprintf(m.Text("uUsageQueued"), metrics.QueuedJobs)
	if freshness.err == nil {
		line += " · " + fmt.Sprintf(m.Text("uRefreshedAt"), freshness.lastSuccess.Local().Format("15:04:05"))
	}
	return line
}

func (m *Model) telemetryUsageCoverageLine(metrics api.Metrics, freshness panelFreshness) string {
	if freshness.lastSuccess.IsZero() {
		return ""
	}
	if gap := m.telemetryUsageGapLine(metrics); gap != "" {
		return gap
	}
	if finished := telemetryFinishedAttempts(metrics); finished > 0 {
		return fmt.Sprintf(m.Text("uUsageCoverageFull"), metrics.FinishedUsageJobs, finished)
	}
	return m.Text("uNoFinishedSamples")
}

func (m *Model) telemetryPerfMetaLine(snap perf.Snapshot, freshness panelFreshness) string {
	if freshness.lastSuccess.IsZero() {
		return ""
	}
	var line string
	if n := len(snap.Timeline); n > 0 {
		start := snap.Timeline[0].At.Local().Format("15:04")
		end := snap.Timeline[n-1].At.Local().Format("15:04")
		line = fmt.Sprintf(m.Text("uPerfRange"), start, end, n)
	} else {
		line = m.Text("uPerfRangeNone")
	}
	if freshness.err == nil {
		line += " · " + fmt.Sprintf(m.Text("uRefreshedAt"), freshness.lastSuccess.Local().Format("15:04:05"))
	}
	return line
}

func telemetryPerfCoverage(snap perf.Snapshot) ([]perfBucket, int) {
	if len(snap.Timeline) == 0 {
		return nil, 0
	}
	end := snap.Timeline[len(snap.Timeline)-1].At.Add(5 * time.Second)
	buckets := bucketPerfTimeline(snap.Timeline, end, 60, time.Minute)
	missing := 0
	for _, b := range buckets {
		if b.samples == 0 {
			missing++
		}
	}
	return buckets, missing
}

func telemetryCompositionValues(u llm.Usage) (cacheRead, cacheWrite, uncachedIn, output, reasoning int) {
	reasonShown := max(0, min(u.Reasoning, u.Output))
	return u.CacheRead, u.CacheWrite, u.UncachedInput, u.Output - reasonShown, reasonShown
}

func telemetryCardColumns(width float32, wideCols int) int {
	content := width - 48
	switch {
	case content >= 860:
		return wideCols
	case content >= 420:
		return 2
	default:
		return 1
	}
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
	inputTotal := metrics.Usage.UncachedInput + metrics.Usage.CacheRead + metrics.Usage.CacheWrite
	sub := fmt.Sprintf(m.Text("uCacheDenom"), formatTokens(metrics.Usage.CacheRead), formatTokens(inputTotal))
	return formatPercent(metrics.CacheHitRate), sub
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
	if metrics.AvgTokSec <= 0 && metrics.AvgDurationSec <= 0 && metrics.UsageJobs == 0 && metrics.MissingUsageJobs == 0 && !hasLegacyUsage(metrics.Usage) {
		return "--", m.Text("uNoUsage")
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
	finished := telemetryFinishedAttempts(metrics)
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
	start          time.Time
	sysPeak        float64
	margoPeak      float64
	workers        int
	workerLimit    int
	jobs           int
	memoryMB       float64
	subprocsActive int
	samples        int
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
		b.memoryMB = s.MemoryMB
		b.subprocsActive = s.SubprocsActive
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

type telemetryHeaderItem struct {
	text     string
	color    ui.Color
	bold     bool
	maxLines int
}

func (m *Model) telemetryHeaderPanel(c *ui.Context, pal palette, items []telemetryHeaderItem) {
	shown := make([]telemetryHeaderItem, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.text) != "" {
			shown = append(shown, it)
		}
	}
	if len(shown) == 0 {
		return
	}
	ui.Column(c).
		FillWidth().
		Padding(10, 14, 10, 14).
		Gap(4).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			for _, it := range shown {
				text := ui.Text(c, it.text).FontSize(12).TextColor(it.color)
				if it.bold {
					text.Bold()
				}
				if it.maxLines > 0 {
					text.MaxLines(it.maxLines).Ellipsis("...")
				}
			}
		})
}

func (m *Model) telemetryUsageHeader(c *ui.Context, pal palette, metrics api.Metrics, freshness panelFreshness, rangeUnsupported bool) {
	loaded := !freshness.lastSuccess.IsZero()
	var items []telemetryHeaderItem
	if meta := m.telemetryUsageMetaLine(metrics, freshness); meta != "" {
		items = append(items, telemetryHeaderItem{text: meta, color: pal.TextMuted})
	}
	if rangeUnsupported {
		items = append(items, telemetryHeaderItem{text: m.Text("uRangeUnsupported"), color: pal.Warning, bold: true, maxLines: 2})
	}
	if line, stale := m.telemetryFreshnessLineFor("navTelemetry", freshness); line != "" {
		color := pal.Warning
		if stale {
			color = pal.Danger
		}
		items = append(items, telemetryHeaderItem{text: line, color: color, bold: true, maxLines: 3})
	}
	if loaded {
		if cover := m.telemetryUsageCoverageLine(metrics, freshness); cover != "" {
			color := pal.TextMuted
			bold := false
			if metrics.MissingUsageJobs > 0 {
				color = pal.Warning
				bold = true
			}
			items = append(items, telemetryHeaderItem{text: cover, color: color, bold: bold})
		}
	}
	m.telemetryHeaderPanel(c, pal, items)
}

func (m *Model) telemetryPerfHeader(c *ui.Context, pal palette, snap perf.Snapshot, freshness panelFreshness, missing int) {
	loaded := !freshness.lastSuccess.IsZero()
	var items []telemetryHeaderItem
	if meta := m.telemetryPerfMetaLine(snap, freshness); meta != "" {
		items = append(items, telemetryHeaderItem{text: meta, color: pal.TextMuted})
	}
	if line, stale := m.telemetryFreshnessLineFor("uLocalResources", freshness); line != "" {
		color := pal.Warning
		if stale {
			color = pal.Danger
		}
		items = append(items, telemetryHeaderItem{text: line, color: color, bold: true, maxLines: 3})
	}
	if loaded && len(snap.Timeline) > 0 {
		const total = 60
		color := pal.TextMuted
		bold := false
		if missing > 0 {
			color = pal.Warning
			bold = true
		}
		items = append(items, telemetryHeaderItem{
			text:  fmt.Sprintf(m.Text("uPerfCoverage"), total-missing, total, missing),
			color: color,
			bold:  bold,
		})
	}
	if loaded && !snap.SystemSupported && (len(snap.Timeline) > 0 || !snap.Live.At.IsZero()) {
		items = append(items, telemetryHeaderItem{text: m.Text("uPerfSystemUnsupported"), color: pal.Warning})
	}
	m.telemetryHeaderPanel(c, pal, items)
}

func (m *Model) telemetryLocalResources(c *ui.Context, pal palette) {
	snap, freshness := m.perfSnapshot()
	loaded := !freshness.lastSuccess.IsZero()
	hasLive := loaded && !snap.Live.At.IsZero()
	buckets, missing := telemetryPerfCoverage(snap)
	m.telemetryPerfHeader(c, pal, snap, freshness, missing)

	startedHour := 0
	for _, s := range snap.Timeline {
		startedHour += s.SubprocsStarted
	}
	placeholderSub := m.Text("uNoSamples")
	if !loaded && freshness.err != nil {
		placeholderSub = "--"
	}
	sysVal := "--"
	sysSub := placeholderSub
	if hasLive {
		sysVal = perfPercentText(snap.Live.SystemCPU)
		sysSub = ""
		switch {
		case !snap.SystemSupported:
			sysSub = m.Text("uPerfSystemUnsupportedShort")
		case snap.Live.SystemCPU < 0:
			sysSub = m.Text("uNoSamples")
		}
	}
	margoVal, margoSub := "--", placeholderSub
	if hasLive {
		margoVal, margoSub = perfPercentText(snap.Live.MargoCPU), ""
	}
	memVal, memSub := "--", placeholderSub
	if hasLive {
		memVal, memSub = perfMBText(snap.Live.MemoryMB), ""
	}
	workersVal, workersSub := "--", placeholderSub
	prVal, prSub := "--", placeholderSub
	statusSnap, _, _, _, _, _ := m.Snapshot()
	if hasLive {
		workersVal = fmt.Sprintf("%d/%d", snap.Live.Workers, snap.Live.WorkerLimit)
		workersSub = m.Text("uWorkerSlotsSub")
		if statusSnap.Workers != nil && statusSnap.Workers.Waiting > 0 {
			workersSub = fmt.Sprintf(m.Text("liveWorkerLimitSub"), statusSnap.Workers.Waiting)
		}
		prLimit := effectivePRConcurrency(statusSnap)
		prVal = fmt.Sprintf("%d/%d", snap.Live.RunningJobs, prLimit)
		prSub = m.Text("uPRConcurrencySub")
	}
	subVal, subSub := "--", placeholderSub
	if hasLive {
		subVal = fmt.Sprintf("%d / %d", snap.Live.SubprocsActive, startedHour)
		subSub = m.Text("uSubprocsSub")
	}
	priority, prioritySub := "--", placeholderSub
	if hasLive {
		priority, prioritySub = snap.Priority, ""
		if priority == "" {
			priority = "--"
		}
	}

	width, _ := c.Size()
	ui.Column(c).
		FillWidth().
		Padding(14, 18, 14, 18).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Text(c, m.Text("uLocalResources")).FontSize(12).Bold().TextColor(pal.TextMuted)
			ui.Grid(c).FillWidth().Gap(12).Columns(telemetryCardColumns(width, 3)).Children(func() {
				uiKPICard(c, m.Text("uSysCPU"), sysVal, sysSub, nil)
				uiKPICard(c, m.Text("uMargoCPU"), margoVal, margoSub, nil)
				uiKPICard(c, m.Text("uMemory"), memVal, memSub, nil)
				uiKPICard(c, m.Text("uSubprocs"), subVal, subSub, nil)
				uiKPICard(c, m.Text("uPRConcurrency"), prVal, prSub, func() { m.JumpToLiveRuns() })
				workerCard := uiKPICard(c, m.Text("uWorkerSlots"), workersVal, workersSub, func() { m.JumpToLiveRuns() })
				if statusSnap.Workers != nil {
					if tip := poolBucketsTooltip(statusSnap.Workers.Buckets); tip != "" {
						workerCard.Tooltip(tip)
					}
				}
				uiKPICard(c, m.Text("uPriority"), priority, prioritySub, nil)
			})

			if len(snap.Timeline) > 0 {
				var sysBars, margoBars []uiBarItem
				for i, b := range buckets {
					local := b.start.Local()
					label := ""
					if local.Minute()%15 == 0 {
						label = local.Format("15:04")
					}
					sysMissing := b.sysPeak < 0
					margoMissing := b.samples == 0
					sysVal := b.sysPeak
					if sysMissing {
						sysVal = 0
					}
					margoVal := b.margoPeak
					if margoMissing {
						margoVal = 0
					}
					tooltip := fmt.Sprintf("%s · %s %s · margo %s · %s %d/%d · %s %d · %s %.0f MB · %s %d",
						local.Format("15:04"),
						m.Text("uSysCPU"), perfPercentText(b.sysPeak),
						perfPercentText(b.margoPeak),
						m.Text("uWorkerSlots"), b.workers, b.workerLimit,
						m.Text("uJobs"), b.jobs,
						m.Text("uMemory"), b.memoryMB,
						m.Text("uSubprocs"), b.subprocsActive)
					sysTip := tooltip
					if sysMissing {
						sysTip = fmt.Sprintf("%s · %s %s", local.Format("15:04"), m.Text("uSysCPU"), m.Text("uPerfMissingTooltip"))
					}
					margoTip := tooltip
					if margoMissing {
						margoTip = fmt.Sprintf("%s · %s %s", local.Format("15:04"), m.Text("uMargoCPU"), m.Text("uPerfMissingTooltip"))
					}
					sysBars = append(sysBars, uiBarItem{
						Key:     fmt.Sprintf("sys:%d", i),
						Label:   label,
						Value:   max(0, sysVal),
						Tooltip: sysTip,
						Color:   pal.Info,
						Missing: sysMissing,
					})
					margoBars = append(margoBars, uiBarItem{
						Key:     fmt.Sprintf("margo:%d", i),
						Label:   label,
						Value:   max(0, margoVal),
						Tooltip: margoTip,
						Color:   pal.Accent,
						Missing: margoMissing,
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
				if missing > 0 {
					ui.Text(c, m.Text("uPerfMissingHint")).FontSize(12).TextColor(pal.TextMuted)
				}
			}
		})
}

func doctorProbeFailed(dr store.DoctorResult) bool {
	return !dr.SystemOK || !dr.ToolsOK || !dr.CacheOK || strings.TrimSpace(dr.Error) != ""
}

func (m *Model) telemetryTableHeader(c *ui.Context, pal palette, tracks []ui.Track, labels []string) {
	ui.Column(c).FillWidth().Padding(0, 8, 2, 8).Children(func() {
		ui.Grid(c).FillWidth().ColumnTracks(tracks...).GapX(8).AlignItems(ui.Center).Children(func() {
			for i, label := range labels {
				text := ui.Text(c, label).FontSize(11.5).Bold().TextColor(pal.TextMuted).FillWidth().MaxLines(1).Ellipsis("...")
				if i > 0 {
					text.TextAlign(ui.End)
				}
			}
		})
	})
}

func telemetryNumberCell(c *ui.Context, pal palette, text string, color ui.Color) {
	ui.Text(c, text).
		FontSize(12).
		Bold().
		TextColor(color).
		FillWidth().
		TextAlign(ui.End).
		NoWrap()
}

func telemetryRepoLink(c *ui.Context, pal palette, name string) ui.Element {
	btn := ui.ButtonBase(c).
		Label(name).
		Tooltip(name).
		FillWidth().
		MinWidth(0).
		Padding(2, 6, 2, 6).
		Cursor(ui.CursorPointer).
		Radius(4)
	if btn.Hovered() {
		btn.Background(pal.SurfaceHover)
	}
	btn.Children(func() {
		ui.Text(c, name).
			FontSize(12.5).
			TextColor(pal.Accent).
			FillWidth().
			MinWidth(0).
			MaxLines(1).
			Ellipsis("...")
	})
	return btn
}

func (m *Model) telemetryModelPanel(c *ui.Context, pal palette, rows []api.ModelMetrics) {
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
			if len(rows) == 0 {
				ui.Text(c, m.Text("uNoMetrics")).FontSize(12).TextColor(pal.TextMuted)
				return
			}
			tracks := []ui.Track{ui.Fr(1).Min(0), ui.Fixed(44), ui.Fixed(62), ui.Fixed(56)}
			m.telemetryTableHeader(c, pal, tracks, []string{
				m.Text("uColModel"), m.Text("uColRuns"), m.Text("uColTokens"), m.Text("uColCache"),
			})
			for _, mm := range rows {
				tokText, cacheText := telemetryModelUsage(mm)
				ui.Column(c).
					Key("model:"+mm.Model).
					FillWidth().
					Padding(6, 8, 6, 8).
					Background(pal.SurfaceMuted).
					Radius(6).
					Children(func() {
						ui.Grid(c).FillWidth().ColumnTracks(tracks...).GapX(8).AlignItems(ui.Center).Children(func() {
							ui.Text(c, mm.Model).
								FontSize(12.5).
								TextColor(pal.Text).
								FillWidth().
								MinWidth(0).
								MaxLines(1).
								Ellipsis("...").
								Tooltip(mm.Model)
							telemetryNumberCell(c, pal, fmt.Sprintf("%d", mm.Runs), pal.TextDim)
							telemetryNumberCell(c, pal, tokText, pal.Text)
							telemetryNumberCell(c, pal, cacheText, pal.Text)
						})
					})
			}
		})
}

func (m *Model) telemetryRepoPanel(c *ui.Context, pal palette, rows []api.RepoMetrics) {
	ui.Column(c).
		Grow(1).
		MinWidth(260).
		Padding(14).
		Gap(8).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Text(c, m.Text("uRepoRanking")).FontSize(12).Bold().TextColor(pal.TextMuted)
			if len(rows) == 0 {
				ui.Text(c, m.Text("uNoMetrics")).FontSize(12).TextColor(pal.TextMuted)
				return
			}
			tracks := []ui.Track{ui.Fr(1).Min(0), ui.Fixed(44), ui.Fixed(62), ui.Fixed(68)}
			m.telemetryTableHeader(c, pal, tracks, []string{
				m.Text("uColRepo"), m.Text("uColRuns"), m.Text("uColTokens"), m.Text("uColAvgDur"),
			})
			const previewSize = 5
			const allReposKey = "telemetry:all-repos"
			if len(rows) > previewSize {
				open := m.IsExpanded(allReposKey)
				if uiDisclosure(c, fmt.Sprintf(m.Text("uAllRepos"), len(rows)), open).AlignSelf(ui.Start).Clicked() {
					m.SetExpanded(allReposKey, !open)
				}
				if !open {
					rows = rows[:previewSize]
				}
			}
			for _, rm := range rows {
				ui.Column(c).
					Key("repo:"+rm.Repo).
					FillWidth().
					Padding(6, 8, 6, 8).
					Background(pal.SurfaceMuted).
					Radius(6).
					Children(func() {
						ui.Grid(c).FillWidth().ColumnTracks(tracks...).GapX(8).AlignItems(ui.Center).Children(func() {
							link := telemetryRepoLink(c, pal, rm.Repo)
							if link.Clicked() {
								m.openRepoList(rm.Repo)
							}
							telemetryNumberCell(c, pal, fmt.Sprintf("%d", rm.Runs), pal.TextDim)
							telemetryNumberCell(c, pal, telemetryRepoUsage(rm), pal.Text)
							telemetryNumberCell(c, pal, formatDurationSec(rm.AvgDuration), pal.TextMuted)
						})
					})
			}
		})
}

func (m *Model) telemetryUsageRangeBar(c *ui.Context, pal palette, selectedRange string) {
	idx := usageRangeIndex(selectedRange)
	labels := make([]string, len(usageRangeOptions))
	for i, opt := range usageRangeOptions {
		labels[i] = m.Text(opt.labelKey)
	}
	next := idx
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
		ui.Text(c, m.Text("uRangeLabel")).FontSize(12).Bold().TextColor(pal.TextMuted).NoWrap()
		uiSegmentedCompact(c, &next, labels, "telemetry-usage-range").Shrink(1).MinWidth(0)
	})
	if next != idx && next >= 0 && next < len(usageRangeOptions) {
		m.SetUsageRange(usageRangeOptions[next].key)
	}
}

func (m *Model) telemetryUsageContent(c *ui.Context, pal palette) {
	snap := m.usageMetricsSnapshot()
	m.telemetryUsageRangeBar(c, pal, snap.selectedRange)

	metrics := snap.metrics
	freshness := snap.freshness
	effectiveRange := snap.selectedRange
	rangeUnsupported := false
	if snap.selectedRange != snap.loadedRange {
		if snap.unsupported {
			effectiveRange = api.MetricsRangeAll
			metrics.Range = api.MetricsRangeAll
			rangeUnsupported = true
		} else if snap.loading {
			metrics = api.Metrics{Range: snap.selectedRange}
			freshness = panelFreshness{}
		} else {
			metrics = api.Metrics{Range: snap.selectedRange}
			freshness = panelFreshness{err: snap.freshness.err}
		}
	}
	loaded := !freshness.lastSuccess.IsZero()
	m.telemetryUsageHeader(c, pal, metrics, freshness, rangeUnsupported)
	tokVal, tokSub := m.telemetryTokensKPI(metrics, freshness)
	successVal, successSub := m.telemetrySuccessKPI(metrics, freshness)
	finishedVal, finishedSub := "--", ""
	if sub, pending := m.telemetryPendingSub(freshness); pending {
		finishedSub = sub
	} else {
		finishedVal = fmt.Sprint(telemetryFinishedAttempts(metrics))
	}
	width, _ := c.Size()
	ui.Grid(c).FillWidth().Gap(12).Columns(telemetryCardColumns(width, 3)).Children(func() {
		uiKPICard(c, m.Text("uTotalTokens"), tokVal, tokSub, nil)
		uiKPICard(c, m.Text("uFinishedAttempts"), finishedVal, finishedSub, nil)
		uiKPICard(c, m.Text("uSuccessRate"), successVal, successSub, nil)
	})

	if metrics.TotalJobs == 0 {
		emptyMsg := m.Text("uNoMetrics")
		if effectiveRange != api.MetricsRangeAll {
			emptyMsg = m.Text("uNoMetricsInRange")
		}
		if !loaded {
			if freshness.err != nil {
				emptyMsg = m.panelWarning("navTelemetry", freshness)
			} else {
				emptyMsg = m.Text("uLoadingMetrics")
			}
		}
		m.sidebarEmpty(c, emptyMsg)
		return
	}

	m.telemetryRepoPanel(c, pal, metrics.ByRepo)
	const detailsKey = "telemetry:usage-details"
	open := m.IsExpanded(detailsKey)
	if uiDisclosure(c, m.Text("uUsageDetails"), open).AlignSelf(ui.Start).Clicked() {
		m.SetExpanded(detailsKey, !open)
	}
	if open {
		m.telemetryUsageDetails(c, pal, metrics, freshness)
	}
}

func (m *Model) telemetryUsageDetails(c *ui.Context, pal palette, metrics api.Metrics, freshness panelFreshness) {
	cacheVal, cacheSub := m.telemetryCacheKPI(metrics, freshness)
	speedVal, speedSub := m.telemetrySpeedKPI(metrics, freshness)
	width, _ := c.Size()
	ui.Grid(c).FillWidth().Gap(12).Columns(telemetryCardColumns(width, 2)).Children(func() {
		uiKPICard(c, m.Text("uCacheRate"), cacheVal, cacheSub, nil)
		uiKPICard(c, m.Text("uAvgSpeed"), speedVal, speedSub, nil)
	})

	if metrics.Usage.Total() > 0 {
		cacheRead, cacheWrite, uncachedIn, output, reasoning := telemetryCompositionValues(metrics.Usage)
		segs := []uiSegment{
			{m.Text("uCacheRead"), float64(cacheRead), pal.Info},
			{m.Text("uCacheWrite"), float64(cacheWrite), pal.Accent},
			{m.Text("uUncachedIn"), float64(uncachedIn), pal.Warning},
			{m.Text("uOutput"), float64(output), pal.Success},
			{m.Text("uReasoning"), float64(reasoning), pal.Danger},
		}
		ui.Column(c).
			FillWidth().
			Padding(14, 18, 14, 18).
			Gap(10).
			Draw(func(p *ui.Painter, r ui.Rect) {
				drawPanel(p, r, pal.Surface, pal.Border)
			}).
			Children(func() {
				ui.Text(c, m.Text("uComposition")).FontSize(12).Bold().TextColor(pal.TextMuted)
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

	m.telemetryModelPanel(c, pal, metrics.ByModel)
}

func (m *Model) telemetryPage(c *ui.Context) {
	pal := pal(c)
	ui.Scroll(c).Key(fmt.Sprintf("telemetry:%d", m.telemetryTab)).Fill().Grow(1).Background(pal.Canvas).Children(func() {
		ui.Column(c).Key("page:telemetry").Padding(20, 24, 24, 24).Gap(16).Transition(uiPanelTransition).Children(func() {
			if m.telemetryTab == telemetryResources {
				m.telemetryLocalResources(c, pal)
				return
			}
			m.telemetryUsageContent(c, pal)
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
