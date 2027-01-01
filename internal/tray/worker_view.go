package tray

import (
	"errors"
	"fmt"
	"github.com/ELY-Open-Source/CrychicUI/navigation"
	"math"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/button"
	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
)

var errStreamChanged = errors.New("worker identity changed")

type streamViewer struct {
	open, follow, pinned bool
	mode                 int
	scroll               *ui.ScrollState
	lastY, lastMaxY      float32
	revision             uint64
}

func (viewer *streamViewer) scrollState() *ui.ScrollState {
	if viewer.scroll == nil {
		viewer.scroll = ui.NewScrollState()
	}
	return viewer.scroll
}

func (viewer *streamViewer) track(revision uint64) {
	scroll := viewer.scrollState()
	y, maxY := scroll.Y(), scroll.MaxY()
	resized := viewer.follow && !viewer.pinned && maxY != viewer.lastMaxY && y == viewer.lastY
	if !resized {
		viewer.follow = y >= maxY
	}
	viewer.pinned = viewer.follow && (revision != viewer.revision || y < maxY)
	viewer.revision = revision
	if viewer.pinned {
		scroll.ScrollTo(0, math.MaxFloat32)
	} else {
		viewer.lastY, viewer.lastMaxY = y, maxY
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

func (app *App) workerFeedValid(feed *workerFeed) bool {
	if feed == nil {
		return false
	}
	return Page(app.page) == PagePRs && !app.setupNeeded() && app.snap.Online && !app.snap.accountPending &&
		app.snap.accountEpoch == feed.epoch && app.snap.generation == feed.generation && app.currentAccount(feed.epoch)
}

type streamTrackState struct {
	y, maxY  float32
	revision uint64
}

// sameStreamSnapshot reports whether two snapshots are equivalent for memo
// invalidation. Every mutation to worker metadata or entries increments
// revision, while connection/error lifecycle flags may change independently.
func sameStreamSnapshot(a, b streamSnapshot) bool {
	return a.revision == b.revision &&
		a.connected == b.connected &&
		a.ended == b.ended &&
		a.truncated == b.truncated &&
		a.reconnecting == b.reconnecting &&
		a.err == b.err
}

func (app *App) workerStreamDialog() {
	ui.Watch(func() uint64 { return app.watch() }, func(_, _ uint64) {
		if feed := app.activeWorkerFeed(); feed != nil && !app.workerFeedValid(feed) {
			app.closeWorkerStream()
			app.bump()
		}
	})

	size := ui.Current().Size()
	var lastFeed *workerFeed
	var feedKey uint64
	ui.DynamicOn(func() uint64 {
		app.watch()
		feed := app.activeWorkerFeed()
		if !app.workerFeedValid(feed) {
			lastFeed = nil
			return 0
		}
		if feed != lastFeed {
			lastFeed = feed
			feedKey++
		}
		return feedKey
	}, func(key uint64) {
		if key == 0 {
			return
		}
		feed := app.activeWorkerFeed()
		if !app.workerFeedValid(feed) {
			return
		}
		viewer := &feed.viewer
		scroll := viewer.scrollState()
		openSig := bindSignal(app, &viewer.open)
		ui.Watch(openSig.Get, func(v, prev bool) {
			if !v && prev {
				viewer.open = false
				app.closeWorkerStream()
				app.bump()
			}
		})

		viewMemo := ui.NewMemoFunc(func() streamSnapshot {
			app.watch()
			return feed.snapshot()
		}, sameStreamSnapshot)
		stepsOnlyMemo := ui.NewMemo(func() bool {
			app.watch()
			return viewer.mode == 1
		})
		rowsMemo := ui.NewMemoFunc(func() []streamEntry {
			return coalesceStreamEntries(viewMemo.Get().entries, stepsOnlyMemo.Get())
		}, slices.Equal)

		ui.Watch(func() streamTrackState {
			v := viewMemo.Get()
			return streamTrackState{y: scroll.Y(), maxY: scroll.MaxY(), revision: v.revision}
		}, func(st, _ streamTrackState) {
			prevFollow := viewer.follow
			viewer.track(st.revision)
			if viewer.follow != prevFollow {
				app.bump()
			}
		})

		modeLabels := []string{app.T("stream.all"), app.T("stream.steps")}
		modeSig := bindValue(app, func() string {
			return modeLabels[clampFilter(viewer.mode, len(modeLabels))]
		})

		ui.Dialog(openSig, func(panel ui.Element) {
			panel.Style(
				s.MaxWidth(func() s.Length { return s.Px(min(max(320, size.Get().Width-48), 1008)) }),
				s.MaxHeight(func() s.Length { return s.Px(min(max(280, size.Get().Height-48), 868)) }),
			)
			ui.Column().Style(
				s.Width(func() s.Length { return s.Px(min(max(320, size.Get().Width-96), 960)) }),
				s.Height(func() s.Length { return s.Px(min(max(280, size.Get().Height-96), 820)) }),
				s.Gap(sp3),
			).Children(func() {
				ui.Row().Style(fillW, s.Gap(sp3), s.Align(s.Center)).Children(func() {
					ui.Text(app.T("stream.title")).Style(s.FontWeight(s.Bold), s.FontSize(fsTitle), s.TextColor(s.Palette.Text))
					muted(feed.pr).Tooltip(feed.pr).Style(grow1, s.SingleLine(true)).Selectable()
					actionButton(app.T("common.close"), func() {
						viewer.open = false
						app.closeWorkerStream()
						app.bump()
					})
				})
				ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
					app.workerPicker(feed.pr, viewMemo)
					chipDyn(func() string {
						return app.workerStateLabel(viewMemo.Get().worker)
					}, func() tone {
						return workerTone(viewMemo.Get().worker.State)
					})
					ui.Show(func() bool { return viewMemo.Get().worker.Turn > 0 }, func() {
						muted(func() string {
							return app.Tf("stream.turn", viewMemo.Get().worker.Turn)
						}).Style(s.NoWrap(true))
					})
					ui.Show(func() bool {
						w := viewMemo.Get().worker
						return fallback(w.Model, w.HomeModel) != ""
					}, func() {
						muted(func() string {
							w := viewMemo.Get().worker
							return fallback(w.Model, w.HomeModel)
						}).TruncateMiddle().Tooltip(func() string {
							w := viewMemo.Get().worker
							return fallback(w.Model, w.HomeModel)
						}).Style(
							s.MaxWidth(func() s.Length { return s.Px(min(size.Get().Width*0.28, 290)) }),
							s.SingleLine(true),
						)
					})
				})
				ui.Show(func() bool {
					u := viewMemo.Get().worker.Usage
					return u != nil && u.Total() > 0
				}, func() {
					muted(func() string {
						if u := viewMemo.Get().worker.Usage; u != nil {
							return app.usageLine(*u)
						}
						return ""
					}).Tooltip(func() string {
						if u := viewMemo.Get().worker.Usage; u != nil {
							return app.Tf("stream.cache", u.CacheRead, u.Total()-u.Output)
						}
						return ""
					}).Style(fillW).Selectable()
				})
				ui.Show(func() bool { return viewMemo.Get().reconnecting > 0 }, func() {
					ui.DynamicOn(func() string {
						v := viewMemo.Get()
						if v.reconnecting <= 0 {
							return ""
						}
						return app.Tf("stream.reconnecting", v.reconnecting, maxWorkerReconnects)
					}, func(msg string) {
						if msg == "" {
							return
						}
						banner(toneInfo, msg, "", nil)
					})
				}, func() {
					ui.Show(func() bool { return viewMemo.Get().err != nil }, func() {
						ui.Dynamic(func() {
							v := viewMemo.Get()
							if v.err == nil {
								return
							}
							message, action := app.T("stream.interrupted"), app.T("common.retry")
							switch {
							case missingEndpoint(v.err):
								message, action = app.T("stream.expired"), ""
							case errors.Is(v.err, errStreamChanged), deniedRead(v.err):
								message, action = app.T("pr.changed"), ""
							}
							worker := v.worker
							banner(toneWarning, message, action, func() {
								app.openWorkerStream(feed.pr, worker)
							})
						})
					})
				})
				ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
					navigation.UnderlineTabs(app.T("stream.title"), modeLabels, modeSig).OnChange(func() {
						if idx := slices.Index(modeLabels, modeSig.Peek()); idx >= 0 {
							viewer.mode = idx
							viewer.follow = true
							scroll.ScrollTo(0, math.MaxFloat32)
							app.bump()
						}
					})
					ui.Spacer()
					ui.Show(func() bool { return viewMemo.Get().ended }, func() {
						muted(app.T("stream.ended"))
					}, func() {
						ui.Show(func() bool {
							app.watch()
							v := viewMemo.Get()
							return v.connected && v.err == nil && viewer.follow
						}, func() {
							ui.Row().Style(s.Gap(sp2), s.Align(s.Center)).Children(func() {
								dot(toneSuccess)
								muted(app.T("stream.following"))
							})
						})
					})
					ui.Show(func() bool {
						app.watch()
						return !viewer.follow
					}, func() {
						actionButton(app.T("stream.bottom"), func() {
							viewer.follow = true
							scroll.ScrollTo(0, math.MaxFloat32)
							app.bump()
						})
					})
					button.CopyButton(app.T("stream.copy"), func() string {
						return app.streamTranscript(feed.pr, viewMemo.Peek(), viewer.mode == 1)
					}, button.CopyButtonOptions{
						OnCopy: func() { app.toast(app.T("common.copied")) },
					}).Disabled(func() bool {
						return len(viewMemo.Get().entries) == 0
					})
				})
				ui.ScrollView().Key(fmt.Sprintf("events-%d", key)).TrackScroll(scroll).
					Style(fillW, growV, s.Background(s.Palette.Surface), s.Radius(radius)).Children(func() {
					ui.Column().Style(fillW, s.Padding(sp3, sp4), s.Gap(sp2)).Children(func() {
						ui.Show(func() bool { return viewMemo.Get().truncated }, func() {
							muted(app.T("stream.gap"))
						})
						ui.For(rowsMemo, func(entry streamEntry) uint64 { return entry.Seq }, func(entry streamEntry) {
							app.streamRow(entry)
						})
						ui.Show(func() bool { return len(rowsMemo.Get()) == 0 && viewMemo.Get().err == nil }, func() {
							ui.DynamicOn(func() bool { return viewMemo.Get().connected }, func(connected bool) {
								label := app.T("stream.empty")
								if !connected {
									label = app.T("stream.connecting")
								}
								emptyState(label, "")
							})
						})
					})
				})
			})
		})
	})
}

func (app *App) usageLine(usage llm.Usage) string {
	input := usage.Total() - usage.Output
	return app.Tf("stream.usage", fmtTokens(int64(input)), fmtTokens(int64(usage.Output)), cachePercent(usage))
}

func (app *App) workerUsage(usage llm.Usage) {
	if usage.Total() > 0 {
		muted(app.usageLine(usage)).Tooltip(app.Tf("stream.cache", usage.CacheRead, usage.Total()-usage.Output)).Style(fillW).Selectable()
	}
}

func (app *App) workerPicker(pr string, viewMemo *ui.Memo[streamSnapshot]) {
	type workerMenu struct {
		workers  []review.LiveWorker
		choices  []string
		selected string
	}
	menu := ui.NewMemoFunc(func() workerMenu {
		app.watch()
		worker := viewMemo.Get().worker
		workers := app.attemptWorkers(pr, worker.AttemptID)
		if !slices.ContainsFunc(workers, func(item review.LiveWorker) bool { return sameLiveWorker(item, worker) }) {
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
			if sameLiveWorker(item, worker) {
				selected = label
			}
		}
		if selected == "" && len(choices) > 0 {
			selected = choices[0]
		}
		return workerMenu{workers, choices, selected}
	}, func(a, b workerMenu) bool {
		return a.selected == b.selected && slices.Equal(a.choices, b.choices) && slices.EqualFunc(a.workers, b.workers, sameLiveWorker)
	})

	ui.Dynamic(func() {
		m := menu.Get()
		if len(m.choices) == 0 {
			return
		}
		selSig := ui.NewSignal(m.selected)
		cuiChoice.Dropdown(app.T("stream.switch"), m.choices, selSig).
			Key("switch-worker").
			Tooltip(m.selected).
			Disabled(len(m.choices) < 2).
			Style(grow1).
			OnChange(func() {
				// Resolve the displayed label before consulting the latest order.
				index := slices.Index(m.choices, selSig.Peek())
				if index < 0 || selSig.Peek() == m.selected {
					return
				}
				target := m.workers[index]
				for _, w := range app.attemptWorkers(pr, target.AttemptID) {
					if sameLiveWorker(w, target) {
						app.openWorkerStream(pr, w)
						return
					}
				}
			})
	})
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

func (app *App) streamRow(entry streamEntry) {
	label, style := app.entryLabel(entry)
	if entry.gapBefore {
		muted(app.T("stream.gap")).Style(s.TextColor(s.Palette.Warning))
	}
	attrs := []s.Attr{fillW, s.Gap(sp1)}
	if streamText(entry.Kind) {
		attrs = append(attrs, s.Background(s.Palette.Background), s.Radius(radius), s.Padding(sp2, sp3))
	}
	ui.Column().Key(fmt.Sprint(entry.Seq)).Style(attrs...).Children(func() {
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
			chip(label, style)
			if entry.Tool != "" {
				ui.Text(entry.Tool).Tooltip(entry.Tool).Style(s.FontWeight(s.Semibold), grow1, s.SingleLine(true)).Selectable()
			} else {
				ui.Spacer()
			}
			if entry.DurationMs > 0 {
				muted(fmt.Sprintf("%d ms", entry.DurationMs))
			}
			if !entry.At.IsZero() {
				muted(entry.At.Local().Format("15:04:05"))
			}
		})
		if entry.ArgsSummary != "" {
			muted(entry.ArgsSummary).Style(fillW).Selectable()
		}
		app.workerUsage(entry.Usage)
		if entry.Text != "" && entry.Kind != "done" {
			ink := s.Palette.Text
			if entry.Kind == "reasoning" || entry.Kind == "status" {
				ink = s.Palette.TextMuted
			} else if style == toneDanger {
				ink = colDangerInk
			}
			ui.Text(strings.TrimSpace(entry.Text)).Style(fillW, s.LineHeight(1.45), s.TextColor(ink)).Selectable()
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
