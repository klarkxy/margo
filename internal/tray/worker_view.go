package tray

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
)

var errStreamChanged = errors.New("worker identity changed")

type streamViewer struct {
	open, follow, pinned bool
	mode                 int
	scroll               ui.ScrollState
	lastY, lastMaxY      float32
	revision             uint64
}

func (viewer *streamViewer) track(revision uint64) {
	scroll := &viewer.scroll
	resized := viewer.follow && !viewer.pinned && scroll.MaxY != viewer.lastMaxY && scroll.Y == viewer.lastY
	if !resized {
		viewer.follow = scroll.Y >= scroll.MaxY
	}
	viewer.pinned = viewer.follow && (revision != viewer.revision || scroll.Y < scroll.MaxY)
	viewer.revision = revision
	if viewer.pinned {
		scroll.Y = math.MaxFloat32
	} else {
		viewer.lastY, viewer.lastMaxY = scroll.Y, scroll.MaxY
	}
}

func workerTone(state review.WorkerState) tone {
	switch state {
	case review.WorkerDone:
		return toneSuccess
	case review.WorkerFailed:
		return toneDanger
	case review.WorkerQueued, review.WorkerRetrying:
		return toneWarning
	case review.WorkerCanceled:
		return toneNeutral
	default:
		return toneInfo
	}
}

func (app *App) workerStateLabel(worker review.LiveWorker) string {
	if worker.State == review.WorkerRetrying && worker.Retry > 0 && worker.MaxRetries > 0 {
		return app.Tf("stage.retryingCount", worker.Retry, worker.MaxRetries)
	}
	return app.stage(string(worker.State))
}

func (app *App) workerLabel(worker review.LiveWorker) string {
	if worker.Label != "" {
		return worker.Label
	}
	switch worker.Kind {
	case "survey", "recheck", "filter":
		return app.stage(worker.Kind)
	case "planner":
		return app.stage("plan")
	}
	return fallback(worker.Name, worker.ID)
}

func (app *App) workerStreamDialog(c *ui.Context) {
	feed := app.activeWorkerFeed()
	if feed == nil {
		return
	}
	if Page(app.page) != PagePRs || app.setupNeeded() || !app.snap.Online || app.snap.accountPending ||
		app.snap.accountEpoch != feed.epoch || app.snap.generation != feed.generation || !app.currentAccount(feed.epoch) {
		app.closeWorkerStream()
		return
	}
	view := feed.snapshot()
	viewer := &feed.viewer
	worker := view.worker
	viewer.track(view.revision)
	ui.Modal(c.Key("worker-stream"), &viewer.open, func() {
		width, height := c.Size()
		colors := pal(c)
		ui.Column(c).Width(min(width-90, 960)).Height(min(height-96, 820)).Gap(sp3).Children(func() {
			ui.Row(c).FillWidth().Gap(sp3).AlignItems(ui.Center).Children(func() {
				ui.Text(c, app.T("stream.title")).Bold().FontSize(fsTitle)
				muted(c, feed.pr).Grow(1).SingleLine().Tooltip(feed.pr).Selectable()
				if ui.Button(c, app.T("common.close")).Clicked() {
					viewer.open = false
				}
			})
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				app.workerPicker(c, feed.pr, worker)
				chip(c, app.workerStateLabel(worker), workerTone(worker.State))
				if worker.Turn > 0 {
					muted(c, app.Tf("stream.turn", worker.Turn)).NoWrap()
				}
				model := fallback(worker.Model, worker.HomeModel)
				if model != "" {
					muted(c, model).MaxWidth(min(width*0.28, 290)).TruncateMiddle().SingleLine().Tooltip(model)
				}
			})
			if worker.Usage != nil {
				app.workerUsage(c, *worker.Usage)
			}
			if view.err != nil {
				message, action := app.T("stream.interrupted"), app.T("common.retry")
				switch {
				case missingEndpoint(view.err):
					message, action = app.T("stream.expired"), ""
				case errors.Is(view.err, errStreamChanged), deniedRead(view.err):
					message, action = app.T("pr.changed"), ""
				}
				if banner(c, toneWarning, message, action) {
					app.openWorkerStream(feed.pr, worker)
				}
			}
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				if ui.Segmented(c, &viewer.mode, app.T("stream.all"), app.T("stream.steps")).Label(app.T("stream.title")).Changed() {
					viewer.follow, viewer.scroll.Y = true, math.MaxFloat32
				}
				ui.Spacer(c)
				if view.ended {
					muted(c, app.T("stream.ended"))
				} else if view.connected && view.err == nil && viewer.follow {
					dot(c, toneSuccess)
					muted(c, app.T("stream.following"))
				}
				if !viewer.follow && ui.Button(c, app.T("stream.bottom")).Clicked() {
					viewer.follow, viewer.scroll.Y = true, math.MaxFloat32
				}
				if ui.Button(c, app.T("stream.copy")).Disabled(len(view.entries) == 0).Clicked() {
					c.WriteClipboard(app.streamTranscript(feed.pr, view, viewer.mode == 1))
					app.toast(app.T("common.copied"))
				}
			})
			ui.Scroll(c.Key("events-" + worker.ID)).TrackScroll(&viewer.scroll).FillWidth().Grow(1).MinHeight(0).Background(colors.Surface).Radius(radius).Children(func() {
				ui.Column(c).FillWidth().Padding(sp3, sp4).Gap(sp2).Children(func() {
					rows := coalesceStreamEntries(view.entries, viewer.mode == 1)
					if view.truncated {
						muted(c, app.T("stream.gap"))
					}
					for _, entry := range rows {
						app.streamRow(c.Key(fmt.Sprint(entry.Seq)), entry)
					}
					if len(rows) == 0 && view.err == nil {
						label := app.T("stream.empty")
						if !view.connected {
							label = app.T("stream.connecting")
						}
						emptyState(c, label, "")
					}
				})
			})
		})
	})
	if !viewer.open {
		app.closeWorkerStream()
	}
}

func (app *App) usageLine(usage llm.Usage) string {
	input := usage.Total() - usage.Output
	return app.Tf("stream.usage", fmtTokens(int64(input)), fmtTokens(int64(usage.Output)), cachePercent(usage))
}

func (app *App) workerUsage(c *ui.Context, usage llm.Usage) {
	if usage.Total() > 0 {
		muted(c, app.usageLine(usage)).FillWidth().Selectable().Tooltip(app.Tf("stream.cache", usage.CacheRead, usage.Total()-usage.Output))
	}
}

func (app *App) workerPicker(c *ui.Context, pr string, worker review.LiveWorker) {
	workers := app.attemptWorkers(pr, worker.AttemptID)
	if !slices.ContainsFunc(workers, func(item review.LiveWorker) bool { return item.ID == worker.ID }) {
		workers = append(workers, worker)
	}
	var choices []string
	var selected string
	for index, item := range workers {
		label := app.workerLabel(item)
		if slices.Contains(choices, label) {
			label = fmt.Sprintf("%s (%d)", label, index+1)
		}
		choices = append(choices, label)
		if item.ID == worker.ID {
			selected = label
		}
	}
	if ui.Select(c.Key("switch-worker"), &selected, choices).Grow(1).MinWidth(0).Tooltip(selected).Label(app.T("stream.switch")).Disabled(len(choices) < 2).Changed() {
		if index := slices.Index(choices, selected); index >= 0 && workers[index].ID != worker.ID {
			app.openWorkerStream(pr, workers[index])
		}
	}
}

func (app *App) entryLabel(entry streamEntry) (string, tone) {
	switch entry.Kind {
	case "turn_start":
		return app.Tf("stream.turn", entry.Turn), toneAccent
	case "turn_done":
		return app.Tf("stream.turnDone", entry.Turn), toneNeutral
	case "reasoning":
		return app.T("stream.reasoning"), toneNeutral
	case "text":
		return app.T("stream.output"), toneAccent
	case "tool_start":
		return app.T("stream.call"), toneInfo
	case "tool_done":
		if entry.IsError {
			return app.T("stream.toolError"), toneDanger
		}
		return app.T("stream.toolDone"), toneSuccess
	case "error":
		return app.T("stream.error"), toneDanger
	case "done":
		return app.T("stage.done"), toneSuccess
	default:
		return app.T("stream.status"), toneNeutral
	}
}

func (app *App) streamRow(c *ui.Context, entry streamEntry) {
	label, style := app.entryLabel(entry)
	colors := pal(c)
	if entry.gapBefore {
		muted(c, app.T("stream.gap")).TextColor(colors.Warning)
	}
	row := ui.Column(c).FillWidth().Gap(sp1)
	if streamText(entry.Kind) {
		row.Background(colors.Bg).Radius(radius).Padding(sp2, sp3)
	}
	row.Children(func() {
		ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
			chip(c, label, style)
			if entry.Tool != "" {
				ui.Text(c, entry.Tool).FontWeight(600).Grow(1).SingleLine().Tooltip(entry.Tool).Selectable()
			} else {
				ui.Spacer(c)
			}
			if entry.DurationMs > 0 {
				muted(c, fmt.Sprintf("%d ms", entry.DurationMs))
			}
			if !entry.At.IsZero() {
				muted(c, entry.At.Local().Format("15:04:05"))
			}
		})
		if entry.ArgsSummary != "" {
			muted(c, entry.ArgsSummary).FillWidth().Selectable()
		}
		app.workerUsage(c, entry.Usage)
		if entry.Text != "" && entry.Kind != "done" {
			ink := colors.Text
			if entry.Kind == "reasoning" || entry.Kind == "status" {
				ink = colors.Muted
			} else if style == toneDanger {
				ink = colors.Danger
			}
			ui.Text(c, strings.TrimSpace(entry.Text)).FillWidth().LineHeight(1.45).TextColor(ink).Selectable()
		}
	})
}

func (app *App) streamTranscript(pr string, view streamSnapshot, stepsOnly bool) string {
	var text strings.Builder
	fmt.Fprintln(&text, pr, app.workerLabel(view.worker), view.worker.Model)
	if view.worker.Usage != nil && view.worker.Usage.Total() > 0 {
		fmt.Fprintln(&text, app.usageLine(*view.worker.Usage))
	}
	if view.truncated {
		fmt.Fprintln(&text, app.T("stream.gap"))
	}
	for _, entry := range coalesceStreamEntries(view.entries, stepsOnly) {
		if entry.gapBefore {
			fmt.Fprintln(&text, app.T("stream.gap"))
		}
		label, _ := app.entryLabel(entry)
		if !entry.At.IsZero() {
			fmt.Fprint(&text, entry.At.Local().Format("15:04:05"), " ")
		}
		fmt.Fprintln(&text, strings.TrimSpace(strings.Join([]string{label, entry.Tool, entry.ArgsSummary, entry.Text}, " ")))
		if entry.Usage.Total() > 0 {
			fmt.Fprintln(&text, app.usageLine(entry.Usage))
		}
	}
	return text.String()
}
