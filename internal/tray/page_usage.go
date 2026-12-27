package tray

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/chart"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
)

type usagePage struct {
	rangeIdx      int
	perf          bool
	repos, models sortedTable
}

type sortedTable struct {
	list     ui.ListState
	order    ui.SortOrder
	selected int
}

var metricWindows = []string{api.MetricsRangeToday, api.MetricsRange24h, api.MetricsRange7d, api.MetricsRange30d, api.MetricsRangeAll}

func reportedTokens(total int64, reported bool) string {
	if !reported && total == 0 {
		return "—"
	}
	return fmtTokens(total)
}

func cachePercent(usage llm.Usage) string {
	if usage.CacheRead+usage.CacheWrite+usage.UncachedInput == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*usage.CacheHitRate())
}

// Preserve the model name in a narrow table. Show the route as well when
// multiple providers serve the same name, and always keep it in the tooltip.
func modelLabels(models []api.ModelMetrics) map[string]string {
	short := make(map[string]string, len(models))
	count := make(map[string]int, len(models))
	for _, r := range models {
		name := r.Model[strings.LastIndexByte(r.Model, '/')+1:]
		short[r.Model] = name
		count[name]++
	}
	for route, name := range short {
		if name == "" || count[name] > 1 {
			short[route] = route
		}
	}
	return short
}

func (a *App) usageView(c *ui.Context) {
	p := &a.usage
	s := a.snap
	pageHeader(c, a.T("nav.usage"), func() {
		if !s.metricsAt.IsZero() && s.MetricsRange == metricWindows[p.rangeIdx] && !s.metricsUnsupported {
			muted(c, a.Tf("usage.updated", fmtClock(s.metricsAt)))
		}
		if ui.Button(c, a.T("common.refresh")).Disabled(!s.Online).Clicked() {
			a.requestReload(func(r *reloadFlags) { r.metrics = true })
		}
	})
	scrollPage(c, func() {
		if ui.Segmented(c, &p.rangeIdx, a.T("usage.today"), a.T("usage.24h"), a.T("usage.7d"), a.T("usage.30d"), a.T("pr.all")).Label(a.T("usage.range")).Changed() {
			a.setHints(func(h *fetchHints) { h.metricsRange = metricWindows[p.rangeIdx] })
			a.wake()
		}
		window := metricWindows[p.rangeIdx]
		if s.metricsRequest == window && s.metricsUnsupported {
			banner(c, toneWarning, a.T("usage.unsupported"), "")
			return
		}
		failed := s.metricsRequest == window && s.MetricsErr != nil
		if failed {
			banner(c, toneWarning, a.Tf("usage.stale", firstLine(errText(s.MetricsErr))), "")
		}
		if !s.MetricsLoaded || s.MetricsRange != window {
			if !failed {
				emptyState(c, a.T("common.loading"), "")
			}
			return
		}
		m := s.Metrics
		headline := func(label, main, detail string) {
			ui.Column(c).Grow(1).Gap(sp1).Children(func() {
				muted(c, label)
				ui.Text(c, main).FontSize(fsBig).Bold()
				muted(c, detail).MaxLines(2)
			})
		}
		ui.Row(c).FillWidth().Gap(sp4).Padding(sp3, 0, sp2, 0).Children(func() {
			total := m.Usage.Total()
			reported := m.UsageJobs > 0 || total > 0
			headline("Token", reportedTokens(int64(total), reported), a.Tf("usage.io", reportedTokens(int64(total-m.Usage.Output), reported), reportedTokens(int64(m.Usage.Output), reported)))
			headline(a.T("usage.cache"), cachePercent(m.Usage), a.Tf("usage.read", reportedTokens(int64(m.Usage.CacheRead), reported)))
			headline(a.T("usage.finished"), fmt.Sprint(m.DoneJobs+m.ErrorJobs), a.Tf("usage.result", m.DoneJobs, m.ErrorJobs))
			rate := "—"
			if m.DoneJobs+m.ErrorJobs > 0 {
				rate = fmt.Sprintf("%.1f%%", m.SuccessRate*100)
			}
			headline(a.T("usage.rate"), rate, a.Tf("usage.avg", fmtDuration(time.Duration(m.AvgDurationSec)*time.Second)))
		})
		if len(m.Trend) == 0 && m.TotalJobs > 0 {
			muted(c, a.T("usage.noTrend"))
		} else {
			a.usagePlot(c, m.Trend)
		}
		repo := func() {
			sectionTitle(c, a.T("usage.repos"), nil)
			rows := make([]usageRow, 0, len(m.ByRepo))
			for _, r := range m.ByRepo {
				rows = append(rows, usageRow{name: r.Repo, count: r.Runs, errors: r.Errors, reports: r.UsageRuns, usage: r.Usage, duration: r.AvgDuration})
			}
			a.usageTable(c.Key("repos"), &p.repos, rows, true)
		}
		models := func() {
			sectionTitle(c, a.T("usage.models"), nil)
			rows := make([]usageRow, 0, len(m.ByModel))
			labels := modelLabels(m.ByModel)
			for _, r := range m.ByModel {
				rows = append(rows, usageRow{name: r.Model, label: labels[r.Model], count: r.Runs, errors: r.Errors, reports: r.UsageRuns, usage: r.Usage, duration: r.AvgDuration})
			}
			a.usageTable(c.Key("models"), &p.models, rows, false)
		}
		w, _ := c.Size()
		if w >= 1100 {
			ui.Row(c).FillWidth().Gap(sp5).AlignItems(ui.Start).Children(func() {
				ui.Column(c).Width((w - navWidth(c) - 96) * .54).Gap(sp2).Children(repo)
				ui.Column(c).Grow(1).Gap(sp2).Children(models)
			})
		} else {
			repo()
			models()
		}
		if m.MissingUsageJobs > 0 {
			muted(c, a.Tf("usage.missing", m.MissingUsageJobs)).FillWidth()
		}
		if ui.Collapsible(c, a.T("usage.resources"), &p.perf, func() { a.resources(c) }).FillWidth().Margin(sp3, 0, 0, 0).Changed() {
			a.setHints(func(h *fetchHints) { h.perf = p.perf })
			a.wake()
		}
	})
	a.setHints(func(h *fetchHints) { h.perf = p.perf; h.metricsRange = metricWindows[p.rangeIdx] })
}

func (a *App) resources(c *ui.Context) {
	s := a.snap
	if s.PerfErr != nil {
		muted(c, firstLine(errText(s.PerfErr)))
		return
	}
	if !s.PerfLoaded {
		muted(c, a.T("common.loading"))
		return
	}
	p := s.Perf
	if p.SystemSupported && p.Live.SystemCPU >= 0 {
		kv(c, a.T("usage.cpu"), fmt.Sprintf("%.1f%%", p.Live.SystemCPU))
	}
	kv(c, "Margo CPU", fmt.Sprintf("%.1f%%", p.Live.MargoCPU))
	kv(c, a.T("usage.memory"), fmt.Sprintf("%.0f MB", p.Live.MemoryMB))
	if p.DiskTotal != 0 {
		kv(c, a.T("usage.disk"), fmt.Sprintf("%.1f / %.1f GiB", float64(p.DiskFree)/(1<<30), float64(p.DiskTotal)/(1<<30)))
	}
	kv(c, a.T("usage.uptime"), fmtDuration(time.Duration(p.UptimeSec)*time.Second))
}

func (a *App) usagePlot(c *ui.Context, trend []api.MetricBucket) {
	if len(trend) == 0 {
		emptyState(c, a.T("usage.empty"), "")
		return
	}
	p := pal(c)
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
		dot(c, toneInfo)
		muted(c, "Token")
		ui.Spacer(c)
		dot(c, toneSuccess)
		muted(c, a.T("usage.finished"))
	})
	var maxTokens, maxRuns float64
	for _, v := range trend {
		maxTokens = max(maxTokens, float64(v.Tokens))
		maxRuns = max(maxRuns, float64(v.Reviews))
	}
	y1 := chart.NewLinear(0, max(1, maxTokens)).Nice(4)
	y2 := chart.NewLinear(0, max(1, maxRuns)).Nice(4)
	left, right := y1.Ticks(4), y2.Ticks(min(4, max(1, int(maxRuns))))
	for j := range left {
		left[j].Label = fmtTokens(int64(left[j].Value))
	}
	x := chart.NewLinear(-0.5, float64(len(trend))-.5)
	var xs, ys, rs []float32
	var bottom []chart.Tick
	dateFmt := "01-02"
	if len(trend) == 1 || trend[1].Start.Sub(trend[0].Start) <= time.Hour {
		dateFmt = "15:04"
	} else if trend[len(trend)-1].Start.Sub(trend[0].Start) > 300*24*time.Hour {
		dateFmt = "06-01-02"
	}
	step := (len(trend) + 6) / 7
	for j, b := range trend {
		xx := x.At(float64(j))
		xs = append(xs, xx)
		ys = append(ys, y1.At(float64(b.Tokens)))
		rs = append(rs, y2.At(float64(b.Reviews)))
		if j%step == 0 {
			bottom = append(bottom, chart.Tick{At: xx, Label: b.Start.Format(dateFmt)})
		}
	}
	chart.Plot(c, chart.Axes{Left: left, Right: right, Bottom: bottom, Label: func(side chart.Side, t chart.Tick) { muted(c, t.Label).NoWrap() }}, func(area ui.Element) {
		area.Draw(func(paint *ui.Painter, r ui.Rect) {
			for _, t := range left {
				yy := chart.Y(r, t.At)
				paint.Line(r.X, yy, r.X+r.W, yy, 1, p.Divider)
			}
			if len(xs) > 1 {
				paint.FillPath(chart.Area(r, xs, nil, ys, chart.CurveMonotone), p.Info.Alpha(.09))
				paint.StrokePath(chart.Line(r, xs, ys, chart.CurveMonotone), 2, p.Info)
				paint.StrokePath(chart.Line(r, xs, rs, chart.CurveMonotone), 1.8, p.Success)
			}
		})
		for j, b := range trend {
			if len(xs) == 1 {
				chart.Anchor(c, xs[j], ys[j], ui.Center, ui.Center, func() { dot(c, toneInfo) })
				chart.Anchor(c, xs[j], rs[j], ui.Center, ui.Center, func() { dot(c, toneSuccess) })
			}
			tip := fmt.Sprintf("%s    %s Token    %s %d", b.Start.Format("01-02 15:04"), fmtTokens(b.Tokens), a.T("usage.finished"), b.Reviews)
			chart.Rect(c, x.Span(float64(j)-.5, float64(j)+.5), chart.Span{Lo: 0, Hi: 1}).Tooltip(tip).Label(tip)
		}
	}).FillWidth().Height(174).Gap(sp2).Label(a.T("usage.trend"))
}

type usageRow struct {
	name     string
	label    string
	count    int
	errors   int
	reports  int
	usage    llm.Usage
	duration float64
}

func (a *App) usageTable(c *ui.Context, t *sortedTable, rows []usageRow, repos bool) {
	if len(rows) == 0 {
		muted(c, a.T("common.empty"))
		return
	}
	title := a.T("pr.model")
	if repos {
		title = a.T("nav.repos")
	}
	cols := []ui.TableColumn{
		{ID: "name", Title: title, Sortable: true},
		{ID: "runs", Title: a.T("usage.count"), Width: 58, Align: ui.End, Sortable: true},
		{ID: "errors", Title: a.T("usage.errors"), Width: 62, Align: ui.End, Sortable: true},
		{ID: "tokens", Title: "Token", Width: 76, Align: ui.End, Sortable: true},
	}
	if repos {
		cols = append(cols, ui.TableColumn{ID: "time", Title: a.T("usage.time"), Width: 84, Align: ui.End, Sortable: true})
	} else {
		cols = append(cols, ui.TableColumn{ID: "cache", Title: a.T("usage.hit"), Width: 82, Align: ui.End, Sortable: true})
	}
	slices.SortStableFunc(rows, func(x, y usageRow) int {
		var d int
		switch t.order.Column {
		case "name":
			d = strings.Compare(strings.ToLower(fallback(x.label, x.name)), strings.ToLower(fallback(y.label, y.name)))
		case "runs":
			d = cmp.Compare(x.count, y.count)
		case "errors":
			d = cmp.Compare(x.errors, y.errors)
		case "cache":
			d = cmp.Compare(x.usage.CacheHitRate(), y.usage.CacheHitRate())
		case "time":
			d = cmp.Compare(x.duration, y.duration)
		case "tokens":
			d = cmp.Compare(x.usage.Total(), y.usage.Total())
		default:
			d = cmp.Compare(y.usage.Total(), x.usage.Total())
		}
		if t.order.Descending {
			return -d
		}
		return d
	})
	t.list.Sort = &t.order
	t.list.Key = func(i int) any { return rows[i].name }
	if repos {
		if t.list.Selected == nil {
			t.selected = -1
		}
		t.list.Selected = &t.selected
	}
	tab := ui.Table(c, &t.list, cols, len(rows), func(i, j int) {
		r := rows[i]
		switch j {
		case 0:
			ui.Text(c, fallback(r.label, r.name)).SingleLine().TruncateMiddle().Tooltip(r.name)
		case 1:
			ui.Text(c, fmt.Sprint(r.count))
		case 2:
			label := ui.Text(c, fmt.Sprint(r.errors))
			if r.errors > 0 {
				label.TextColor(pal(c).Danger)
			}
		case 3:
			ui.Text(c, reportedTokens(int64(r.usage.Total()), r.reports > 0)).Tooltip(a.Tf("usage.coverage", r.reports, r.count))
		case 4:
			if repos {
				ui.Text(c, fmtDuration(time.Duration(r.duration)*time.Second))
			} else {
				ui.Text(c, cachePercent(r.usage)).Tooltip(a.T("usage.definition"))
			}
		}
	}).FillWidth().Height(float32(min(7, len(rows))*32 + 41))
	if repos && (tab.Changed() || tab.Submitted()) && t.selected >= 0 && t.selected < len(rows) {
		a.navigate(PagePRs)
		a.prs.filter, a.prs.filterChosen = prFilterAll, true
		a.prs.query = rows[t.selected].name + "#"
		a.prs.selected = ""
		t.list.Choose(-1)
	}
}

func init() {
	register(map[string]msg{
		"usage.today":       {"今天", "Today", "今日"},
		"usage.24h":         {"24 小时", "24 hours", "24 時間"},
		"usage.7d":          {"7 天", "7 days", "7 日"},
		"usage.30d":         {"30 天", "30 days", "30 日"},
		"usage.updated":     {"更新于 %s", "Updated %s", "更新 %s"},
		"usage.cache":       {"输入缓存命中率", "Input cache hits", "入力キャッシュ命中率"},
		"usage.read":        {"命中 %s Token", "%s cached tokens", "ヒット %s トークン"},
		"usage.hit":         {"命中率", "Cache hit", "命中率"},
		"usage.errors":      {"失败", "Failed", "失敗"},
		"usage.coverage":    {"%d / %d 次有用量记录", "Usage reported for %d of %d runs", "%d / %d 件で使用量を取得"},
		"usage.definition":  {"命中输入量占全部已上报输入量的比例，包含冷启动和新增输入。", "Cached input divided by all reported input, including first turns and new content.", "初回と追加入力を含め、報告済みの全入力に対するキャッシュヒットの割合です。"},
		"usage.unsupported": {"服务未返回所选时段的数据。请选择全部或更新服务。", "The service did not return this time range. Choose All or update the service.", "指定期間のデータが返されませんでした。すべてを選ぶかサービスを更新してください。"},
		"usage.stale":       {"用量刷新失败。%s", "Usage refresh failed. %s", "使用量の更新に失敗しました。%s"},
		"usage.range":       {"统计范围", "Time range", "集計期間"},
		"usage.finished":    {"审查次数", "Reviews", "レビュー数"},
		"usage.io":          {"输入 %s · 输出 %s", "In %s · Out %s", "入力 %s · 出力 %s"},
		"usage.result":      {"成功 %d · 失败 %d", "%d passed · %d failed", "成功 %d · 失敗 %d"},
		"usage.rate":        {"成功率", "Success rate", "成功率"},
		"usage.avg":         {"平均耗时 %s", "Average %s", "平均 %s"},
		"usage.repos":       {"按仓库", "By repository", "リポジトリ別"},
		"usage.models":      {"按模型", "By model", "モデル別"},
		"usage.missing":     {"%d 次审查缺少用量记录，未计入 Token 总数。", "%d reviews without usage data are excluded from token totals.", "使用量不明の %d 件はトークン合計に含まれません。"},
		"usage.resources":   {"本机资源", "Local resources", "ローカルリソース"},
		"usage.cpu":         {"系统 CPU", "System CPU", "システム CPU"},
		"usage.memory":      {"服务内存", "Service memory", "サービスのメモリ"},
		"usage.disk":        {"数据盘可用空间", "Free disk space", "ディスク空き容量"},
		"usage.uptime":      {"服务运行时间", "Service uptime", "稼働時間"},
		"usage.empty":       {"此时段暂无审查", "No reviews in this period", "この期間のレビューなし"},
		"usage.trend":       {"Token 与审查次数趋势", "Tokens and reviews over time", "トークンとレビュー数の推移"},
		"usage.count":       {"次数", "Runs", "回数"},
		"usage.time":        {"平均耗时", "Avg time", "平均時間"},
	})
}
