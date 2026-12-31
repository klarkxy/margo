package tray

import (
	"cmp"
	"fmt"
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	"slices"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/chart"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
)

type usagePage struct {
	insights      bool
	rangeIdx      int
	perf          bool
	repos, models sortedTable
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

func sameTrend(x, y []api.MetricBucket) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if !x[i].Start.Equal(y[i].Start) || x[i].Tokens != y[i].Tokens || x[i].Reviews != y[i].Reviews {
			return false
		}
	}
	return true
}

func (a *App) usageView() {
	p := &a.usage
	size := ui.Current().Size()

	ui.Effect(func() {
		a.watch()
		a.setHint(func(h *fetchHints) { h.perf = p.perf })
	})
	ui.OnCleanup(func() {
		a.setHint(func(h *fetchHints) { h.perf = false })
	})

	window := func() string {
		if p.rangeIdx < 0 || p.rangeIdx >= len(metricWindows) {
			return metricWindows[0]
		}
		return metricWindows[p.rangeIdx]
	}

	pageHeader(a.T("nav.usage"), func() {
		ui.Show(func() bool {
			a.watch()
			snap := a.snap
			return size.Get().Width >= 1040 && !snap.metricsAt.IsZero() && snap.showMetrics(window(), time.Now())
		}, func() {
			muted(func() string {
				a.watch()
				return a.Tf("usage.updated", fmtClock(a.snap.metricsAt))
			})
		})
		actionButton(a.T("service.limits"), func() {
			a.jumpLimits()
		}).Disabled(func() bool {
			a.watch()
			return !a.cfg.loaded
		})
		actionButton(a.T("common.refresh"), func() {
			a.requestReload(func(r *reloadFlags) { r.metrics = true })
		}).Disabled(func() bool {
			a.watch()
			return !a.snap.Online
		})
	})

	rangeLabels := []string{
		a.T("usage.today"),
		a.T("usage.24h"),
		a.T("usage.7d"),
		a.T("usage.30d"),
		a.T("pr.all"),
	}
	rangeLabelFor := func(idx int) string {
		if idx < 0 || idx >= len(rangeLabels) {
			return rangeLabels[0]
		}
		return rangeLabels[idx]
	}
	rangeSel := bindValue(a, func() string { return rangeLabelFor(p.rangeIdx) })

	scrollPage(func() {
		navigation.UnderlineTabs(a.T("usage.range"), rangeLabels, rangeSel).OnChange(func() {
			if idx := slices.Index(rangeLabels, rangeSel.Peek()); idx >= 0 && idx != p.rangeIdx {
				p.rangeIdx = idx
				a.publishHints()
				a.bump()
			}
		})

		unsupported := ui.NewMemo(func() bool {
			a.watch()
			return a.snap.unsupportedMetrics(window())
		})
		staleErr := ui.NewMemo(func() string {
			a.watch()
			w := window()
			if a.snap.unsupportedMetrics(w) {
				return ""
			}
			if a.snap.metricsRequest == w && a.snap.MetricsErr != nil {
				return firstLine(errText(a.snap.MetricsErr))
			}
			return ""
		})
		ready := ui.NewMemo(func() bool {
			a.watch()
			w := window()
			if a.snap.unsupportedMetrics(w) {
				return false
			}
			return a.snap.showMetrics(w, time.Now())
		})

		ui.Show(unsupported, func() {
			banner(toneWarning, a.T("usage.unsupported"), "", nil)
		})

		ui.DynamicOn(staleErr.Get, func(msg string) {
			if msg != "" {
				banner(toneWarning, a.Tf("usage.stale", msg), "", nil)
			}
		})

		ui.Show(func() bool {
			return !unsupported.Get() && !ready.Get() && staleErr.Get() == ""
		}, func() {
			emptyState(a.T("common.loading"), "")
		})

		ui.Show(ready, func() {
			headline := func(label string, mainFn, detailFn func() string) {
				ui.Column().Style(grow1, s.Padding(sp2, 0), s.Gap(sp1)).Children(func() {
					// A fixed row keeps Latin and CJK labels on one baseline.
					ui.Row().Style(s.Height(18), s.Align(s.Center)).Children(func() { muted(label) })
					kit.Numeric(mainFn).Style(s.FontSize(fsBig), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
					muted(detailFn).Style(s.MaxLines(2)).Tooltip(detailFn)
				})
			}

			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Stretch), s.Padding(sp3, 0, sp2, 0)).Children(func() {
				headline("Token", func() string {
					a.watch()
					m := a.snap.Metrics
					total := m.Usage.Total()
					return reportedTokens(int64(total), m.UsageJobs > 0 || total > 0)
				}, func() string {
					a.watch()
					m := a.snap.Metrics
					total := m.Usage.Total()
					reported := m.UsageJobs > 0 || total > 0
					return a.Tf("usage.io", reportedTokens(int64(total-m.Usage.Output), reported), reportedTokens(int64(m.Usage.Output), reported))
				})

				headline(a.T("usage.cache"), func() string {
					a.watch()
					return cachePercent(a.snap.Metrics.Usage)
				}, func() string {
					a.watch()
					m := a.snap.Metrics
					total := m.Usage.Total()
					reported := m.UsageJobs > 0 || total > 0
					return a.Tf("usage.read", reportedTokens(int64(m.Usage.CacheRead), reported))
				})

				headline(a.T("usage.finished"), func() string {
					a.watch()
					m := a.snap.Metrics
					return fmt.Sprint(m.DoneJobs + m.ErrorJobs)
				}, func() string {
					a.watch()
					m := a.snap.Metrics
					return a.Tf("usage.result", m.DoneJobs, m.ErrorJobs)
				})

				headline(a.T("usage.rate"), func() string {
					a.watch()
					m := a.snap.Metrics
					if m.DoneJobs+m.ErrorJobs == 0 {
						return "—"
					}
					return fmt.Sprintf("%.1f%%", 100*float64(m.ErrorJobs)/float64(m.DoneJobs+m.ErrorJobs))
				}, func() string {
					a.watch()
					m := a.snap.Metrics
					return a.Tf("usage.avg", fmtDuration(time.Duration(m.AvgDurationSec)*time.Second))
				})
			})

			ui.DynamicOn(func() [3]int {
				a.watch()
				m := a.snap.Metrics
				return [3]int{m.RetryJobs, m.RetrySucceeded, m.CanceledJobs}
			}, func(counts [3]int) {
				if counts[0] == 0 && counts[2] == 0 {
					return
				}
				ui.Row().Style(fillW, s.Gap(sp2), s.Wrap(true), s.Align(s.Center)).Children(func() {
					if counts[0] > 0 {
						muted(a.Tf("usage.retries", counts[0], counts[1]))
					}
					if counts[2] > 0 {
						muted(a.Tf("usage.stopped", counts[2]))
					}
					actionButton(a.T("retry.settings"), func() { a.jumpSettings("advanced") }).Disabled(func() bool { a.watch(); return !a.cfg.loaded })
				})
			})
			a.usageObservations()
			trendMemo := ui.NewMemoFunc(func() []api.MetricBucket {
				a.watch()
				return a.snap.Metrics.Trend
			}, sameTrend)

			ui.Show(func() bool {
				a.watch()
				return len(trendMemo.Get()) == 0 && a.snap.Metrics.TotalJobs > 0
			}, func() {
				muted(a.T("usage.noTrend"))
			}, func() {
				ui.Dynamic(func() {
					a.usagePlot(trendMemo.Get())
				})
			})

			repoSection := func() {
				sectionTitle(a.T("usage.repos"), nil)
				a.usageTable("repos", &p.repos, func() []usageRow {
					a.watch()
					byRepo := a.snap.Metrics.ByRepo
					rows := make([]usageRow, 0, len(byRepo))
					for _, r := range byRepo {
						rows = append(rows, usageRow{
							name: r.Repo, count: r.Runs, errors: r.Errors,
							reports: r.UsageRuns, usage: r.Usage, duration: r.AvgDuration,
						})
					}
					return rows
				}, true)
			}

			modelSection := func() {
				sectionTitle(a.T("usage.models"), nil)
				a.usageTable("models", &p.models, func() []usageRow {
					a.watch()
					byModel := a.snap.Metrics.ByModel
					rows := make([]usageRow, 0, len(byModel))
					labels := modelLabels(byModel)
					for _, r := range byModel {
						rows = append(rows, usageRow{
							name: r.Model, label: labels[r.Model], count: r.Runs,
							errors: r.Errors, reports: r.UsageRuns, usage: r.Usage, duration: r.AvgDuration,
						})
					}
					return rows
				}, false)
			}

			wide := ui.NewMemo(func() bool { return size.Get().Width >= 1100 })
			ui.Show(wide, func() {
				ui.Row().Style(fillW, s.Gap(sp5), s.Align(s.Start)).Children(func() {
					ui.Column().Style(
						s.Width(func() s.Length {
							w := size.Get().Width
							return s.Px((w - navWidth(w) - 96) * .54)
						}),
						s.Gap(sp2),
					).Children(repoSection)
					ui.Column().Style(grow1, s.Gap(sp2)).Children(modelSection)
				})
			}, func() {
				repoSection()
				modelSection()
			})

			ui.Show(func() bool {
				a.watch()
				return a.snap.Metrics.MissingUsageJobs > 0
			}, func() {
				muted(func() string {
					a.watch()
					return a.Tf("usage.missing", a.snap.Metrics.MissingUsageJobs)
				}).Style(fillW)
			})

			perfSig := bindSignal(a, &p.perf)
			ui.Watch(perfSig.Get, func(v, prev bool) {
				if v != prev && p.perf != v {
					p.perf = v
					a.setHint(func(h *fetchHints) { h.perf = v })
					a.bump()
				}
			})
			ui.Collapsible(a.T("usage.resources"), perfSig, func() {
				a.resources()
			}).Style(fillW, s.Margin(sp3, 0, 0, 0))
		})
	})
}

func (a *App) resources() {
	ui.Dynamic(func() {
		a.watch()
		snap := a.snap
		if snap.PerfErr != nil {
			muted(firstLine(errText(snap.PerfErr)))
			return
		}
		if !snap.PerfLoaded {
			muted(a.T("common.loading"))
			return
		}
		p := snap.Perf
		if p.SystemSupported && p.Live.SystemCPU >= 0 {
			kv(a.T("usage.cpu"), fmt.Sprintf("%.1f%%", p.Live.SystemCPU))
		}
		kv("Margo CPU", fmt.Sprintf("%.1f%%", p.Live.MargoCPU))
		kv(a.T("usage.memory"), fmt.Sprintf("%.0f MB", p.Live.MemoryMB))
		if p.DiskTotal != 0 {
			kv(a.T("usage.disk"), fmt.Sprintf("%.1f / %.1f GiB", float64(p.DiskFree)/(1<<30), float64(p.DiskTotal)/(1<<30)))
		}
		kv(a.T("usage.uptime"), fmtDuration(time.Duration(p.UptimeSec)*time.Second))
	})
}

func (a *App) usagePlot(trend []api.MetricBucket) {
	if len(trend) == 0 {
		emptyState(a.T("usage.empty"), "")
		return
	}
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

	ui.Column().Style(fillW, s.Padding(sp3, 0), s.Gap(sp2)).Children(func() {
		ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
			dot(toneInfo)
			muted("Token")
			ui.Spacer()
			dot(toneSuccess)
			muted(a.T("usage.finished"))
		})
		chart.Plot(chart.Axes{
			Left:   left,
			Right:  right,
			Bottom: bottom,
			Gap:    sp2,
			Label: func(_ chart.Side, t chart.Tick) {
				muted(t.Label).Style(s.NoWrap(true))
			},
		}, func(area ui.Element) {
			area.Draw(func(paint *ui.Painter, r ui.Rect) {
				p := pal()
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
					chart.Anchor(xs[j], ys[j], s.Center, s.Center, func() { dot(toneInfo) })
					chart.Anchor(xs[j], rs[j], s.Center, s.Center, func() { dot(toneSuccess) })
				}
				tip := fmt.Sprintf("%s    %s Token    %s %d", b.Start.Format("01-02 15:04"), fmtTokens(b.Tokens), a.T("usage.finished"), b.Reviews)
				chart.Rect(x.Span(float64(j)-.5, float64(j)+.5), chart.Span{Lo: 0, Hi: 1}).Tooltip(tip).Label(tip)
			}
		}).Style(fillW, s.Height(174)).Label(a.T("usage.trend"))
	})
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

func (a *App) usageTable(keyName string, t *sortedTable, readRows func() []usageRow, repos bool) {
	title := a.T("pr.model")
	tableLabel := a.T("usage.models")
	if repos {
		title = a.T("nav.repos")
		tableLabel = a.T("usage.repos")
	}
	cols := []ui.TableColumn{
		{ID: "name", Title: title, Sortable: true},
		{ID: "runs", Title: a.T("usage.count"), Width: 58, Align: s.End, Sortable: true},
		{ID: "errors", Title: a.T("usage.errors"), Width: 62, Align: s.End, Sortable: true},
		{ID: "tokens", Title: "Token", Width: 76, Align: s.End, Sortable: true},
	}
	if repos {
		cols = append(cols, ui.TableColumn{ID: "time", Title: a.T("usage.time"), Width: 84, Align: s.End, Sortable: true})
	} else {
		cols = append(cols, ui.TableColumn{ID: "cache", Title: a.T("usage.hit"), Width: 82, Align: s.End, Sortable: true})
	}

	sortedRows := ui.NewMemoFunc(func() []usageRow {
		a.watch()
		rows := readRows()
		order := t.order
		slices.SortStableFunc(rows, func(x, y usageRow) int {
			var d int
			switch order.Column {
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
			if order.Descending {
				return -d
			}
			return d
		})
		return rows
	}, slices.Equal)

	var onPick func(string)
	if repos {
		onPick = func(repoName string) {
			a.showRepoPRs(repoName)
		}
	}

	ui.Show(func() bool {
		return len(sortedRows.Get()) > 0
	}, func() {
		sortedDataTable(a, tableLabel, sortedRows, func(r usageRow) string { return r.name }, cols, func(r usageRow, col int) {
			switch col {
			case 0:
				ui.Text(fallback(r.label, r.name)).Style(s.SingleLine(true)).Tooltip(r.name)
			case 1:
				ui.Text(fmt.Sprint(r.count))
			case 2:
				label := ui.Text(fmt.Sprint(r.errors))
				if r.errors > 0 {
					label.Style(s.TextColor(colDangerInk))
				}
			case 3:
				ui.Text(reportedTokens(int64(r.usage.Total()), r.reports > 0)).Tooltip(a.Tf("usage.coverage", r.reports, r.count))
			case 4:
				if repos {
					ui.Text(fmtDuration(time.Duration(r.duration) * time.Second))
				} else {
					ui.Text(cachePercent(r.usage)).Tooltip(a.T("usage.definition"))
				}
			}
		}, t, 0, onPick).Key(keyName).Style(fillW, s.Height(func() s.Length {
			return s.Px(float32(min(7, max(1, len(sortedRows.Get())))*32 + 41))
		}))
	}, func() {
		muted(a.T("common.empty"))
	})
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
		"usage.rate":        {"失败率", "Failure rate", "失敗率"},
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
