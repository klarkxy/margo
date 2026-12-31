package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/review"
)

func (app *App) attemptWorkers(pr, attemptID string) []review.LiveWorker {
	if attemptID == "" || !app.snap.LiveLoaded || app.snap.LiveErr != nil || app.snap.accountPending || !app.snap.Online {
		return nil
	}
	var workers []review.LiveWorker
	for _, worker := range app.snap.Live.Workers {
		if worker.AttemptID == attemptID && (worker.PR == "" || strings.EqualFold(worker.PR, pr)) {
			workers = append(workers, worker)
		}
	}
	return workers
}

func (app *App) attemptPlan(pr, attemptID string) []review.LiveDirection {
	if attemptID == "" || !app.snap.LiveLoaded || app.snap.LiveErr != nil || app.snap.accountPending || !app.snap.Online {
		return nil
	}
	for _, run := range app.snap.Live.PRs {
		if run.AttemptID == attemptID && strings.EqualFold(pr, run.PR) {
			return run.Directions
		}
	}
	return nil
}

// A planned direction outlives the worker's short replay window. Keep its
// focus and final state visible even when the stream is no longer available.
type liveRow struct {
	key       string
	direction review.LiveDirection
	worker    review.LiveWorker
}

func (r liveRow) expandable() bool {
	d, w := r.direction, r.worker
	return d.Focus != "" || len(d.Questions)+len(d.Files) > 0 || w.ID != "" || w.Error != "" || w.LastActivity != ""
}

func directionKey(attempt, name string, pass uint64) string {
	return fmt.Sprintf("plan-%s-%d-%s", attempt, pass, name)
}

func workerRowKey(attempt string, w review.LiveWorker) string {
	if w.PassID != 0 {
		return directionKey(attempt, w.Name, w.PassID)
	}
	return "worker-" + attempt + "-" + w.ID
}

func liveRows(attempt string, plan []review.LiveDirection, workers []review.LiveWorker) []liveRow {
	rows := make([]liveRow, 0, len(plan)+len(workers))
	shown := make([]bool, len(workers))
	for _, d := range plan {
		r := liveRow{key: directionKey(attempt, d.WorkerName, d.PassID), direction: d,
			worker: review.LiveWorker{Label: d.Label, Name: d.WorkerName, State: review.WorkerState(fallback(d.State, "queued"))}}
		best := -1
		for i, w := range workers {
			if shown[i] || w.Name != d.WorkerName || w.PassID != d.PassID {
				continue
			}
			if d.PassID != 0 {
				best = i
				break
			}
			// Legacy services only supply names. Reused directions never
			// launch, and a queued direction cannot own a finished stream.
			if (w.Label != "" && w.Label != d.Label) || d.State == "reused" ||
				(d.State == "" || d.State == "queued") && w.State.Terminal() ||
				d.State == "done" && w.State.Terminal() && w.State != review.WorkerDone {
				continue
			}
			if best < 0 || workers[best].State.Terminal() && !w.State.Terminal() ||
				workers[best].State.Terminal() == w.State.Terminal() && w.StartedAt.After(workers[best].StartedAt) {
				best = i
			}
		}
		if best >= 0 {
			shown[best] = true
			r.worker = workers[best]
			r.worker.Label = d.Label
			// The service reads the plan after taking the worker snapshot.
			if d.State == "done" && !r.worker.State.Terminal() {
				r.worker.State = review.WorkerDone
				r.worker.ActiveTools = nil
			}
			// A completed stream does not guarantee complete coverage.
			if d.State == "failed" && r.worker.State == review.WorkerDone {
				r.worker.State = review.WorkerFailed
			}
		}
		rows = append(rows, r)
	}
	for i, w := range workers {
		if !shown[i] {
			rows = append(rows, liveRow{key: workerRowKey(attempt, w), worker: w})
		}
	}
	return rows
}

func (app *App) directionRows(d *prDetails, attempt string, plan []review.LiveDirection, workers []review.LiveWorker, running bool) {
	var current, waiting, finished, earlier []liveRow
	rows := liveRows(attempt, plan, workers)
	prevReplay := d.liveReplay
	replayFound := false
	for _, r := range rows {
		// Follow a legacy replay as it leaves or rejoins its plan row, but
		// match StartedAt so a later worker reusing an expired ID cannot
		// hijack the open selection.
		if d.liveReplay != "" && r.worker.ID != "" {
			sameReplay := workerRowKey(attempt, r.worker) == d.liveReplay &&
				(d.liveReplayStarted.IsZero() || r.worker.StartedAt.IsZero() || r.worker.StartedAt.Equal(d.liveReplayStarted))
			if sameReplay {
				replayFound = true
				d.liveRow = r.key
			} else if r.key == d.liveRow {
				d.liveRow = d.liveReplay
			}
		}
		if len(plan) > 0 && r.direction.WorkerName == "" && r.worker.Kind == "reviewer" {
			pass := plan[0].PassID
			if r.worker.State.Terminal() || pass != 0 && r.worker.PassID != 0 && r.worker.PassID != pass {
				earlier = append(earlier, r)
				continue
			}
		}
		switch r.worker.State {
		case review.WorkerDone, "reused":
			finished = append(finished, r)
		case review.WorkerQueued:
			waiting = append(waiting, r)
		default:
			current = append(current, r)
		}
	}
	if prevReplay != "" && !replayFound {
		d.liveReplay = ""
		d.liveReplayStarted = time.Time{}
		if d.liveRow == prevReplay {
			d.liveRow = ""
		}
	}
	draw := func(rows []liveRow, group string) {
		for _, r := range rows {
			app.directionRow(d, r, group)
		}
	}
	group := func(name string, rows []liveRow, fold bool) {
		if len(rows) == 0 {
			return
		}
		if !fold {
			draw(rows, "")
			return
		}
		key := name + "-" + attempt
		open := d.expanded(key)
		// A fold only hides a selection last shown inside this group.
		if !*open && d.liveRow != "" && d.liveGroup != key {
			for i, r := range rows {
				if r.key == d.liveRow && r.expandable() {
					app.directionRow(d, r, "")
					rows = append(rows[:i], rows[i+1:]...)
					break
				}
			}
		}
		if len(rows) > 0 {
			sig := app.disclosureSignal(open)
			ready := false
			ui.Watch(sig.Get, func(v, prev bool) {
				if !ready {
					ready = true
					return
				}
				if v != prev {
					app.bump()
				}
			})
			ui.Collapsible(app.Tf(name, len(rows)), sig, func() {
				ui.Column().Style(fillW).Children(func() { draw(rows, key) })
			}).Key(key).Style(fillW)
		}
	}
	ui.Column().Style(fillW).Children(func() {
		draw(current, "")
		group("stream.queued", waiting, running && len(waiting) > 3)
		group("stream.finished", finished, running)
		group("stream.earlier", earlier, running)
	})
}

func (app *App) directionRow(d *prDetails, r liveRow, group string) {
	w := r.worker
	label := app.workerLabel(w)
	status := app.workerStateLabel(w)
	color := workerTone(w.State)
	if w.State == review.WorkerDone || w.State == "reused" || w.State == review.WorkerQueued {
		color = toneNeutral
	} else if w.Turn > 0 {
		status = app.Tf("pr.workerTurn", w.Turn, status)
	}
	canOpen := r.expandable()
	open := canOpen && d.liveRow == r.key
	if open {
		d.liveGroup = group
		if w.PassID == 0 && w.ID != "" {
			d.liveReplay = workerRowKey(w.AttemptID, w)
			d.liveReplayStarted = w.StartedAt
		}
	}
	ui.Column().Key(r.key).Style(fillW).Children(func() {
		var row ui.Element
		if canOpen {
			row = ui.ButtonBase().Label(label+"  "+status).Role(ui.RoleToggleButton).Checked(open).
				Style(s.Direction(s.Horizontal), s.Hover(s.Background(s.Palette.SurfaceHover)), s.Pressed(s.Background(colAccentSoft))).
				OnClick(func() {
					d.liveReplay = ""
					d.liveReplayStarted = time.Time{}
					if open {
						d.liveRow = ""
					} else {
						d.liveRow = r.key
					}
					app.bump()
				})
		} else {
			row = ui.Row()
		}
		row.Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Padding(sp2, 0)).Children(func() {
			if canOpen {
				glyph := "chevron-right"
				if open {
					glyph = "chevron-down"
				}
				ui.Icon(icon.Must(glyph)).Style(s.Width(14), s.Height(14), s.NoShrink(true), s.TextColor(colFaint))
			} else {
				ui.Box().Style(s.Width(14), s.NoShrink(true))
			}
			ui.Text(label).TooltipTruncated().Style(grow1, s.MaxLines(2), s.TextColor(s.Palette.Text))
			chip(status, color)
		})
		if w.Error != "" {
			ui.Text(firstLine(w.Error)).Tooltip(w.Error).Style(fillW, s.Padding(0, 0, sp1, 22), s.FontSize(fsSmall), s.TextColor(colDangerInk), s.MaxLines(2)).Selectable()
		} else if w.State == review.WorkerRetrying && w.LastActivity != "" {
			muted(firstLine(w.LastActivity)).Tooltip(w.LastActivity).Style(fillW, s.Padding(0, 0, sp1, 22), s.SingleLine(true)).Selectable()
		}
		if len(w.ActiveTools) > 0 && (open || r.direction.WorkerName == "") {
			tools := strings.Join(w.ActiveTools, ", ")
			muted(tools).Tooltip(tools).Style(fillW, s.Padding(0, 0, sp1, 22), s.SingleLine(true)).Selectable()
		}
		if open {
			app.directionDetails(d.key, r)
		}
	})
}

func (app *App) directionDetails(pr string, r liveRow) {
	w, d := r.worker, r.direction
	ui.Column().Style(fillW, s.Gap(sp2), s.Padding(0, 0, sp3, 22)).Children(func() {
		if w.ID != "" {
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				model := fallback(w.Model, w.HomeModel)
				muted(model).TruncateMiddle().TooltipTruncated().Style(grow1, s.SingleLine(true)).Selectable()
				if !w.UpdatedAt.IsZero() {
					muted(app.relTime(w.UpdatedAt)).Tooltip(app.Tf("pr.updated", app.fmtClock(w.UpdatedAt))).Style(s.NoShrink(true))
				}
				actionButton(app.T("stream.view"), func() { app.openWorkerStream(pr, w) }).
					Label(app.Tf("stream.openWorker", app.workerLabel(w))).Disabled(func() bool {
					app.watch()
					return w.AttemptID == "" || !app.snap.Online
				}).Style(s.NoShrink(true))
			})
		}
		if w.Usage != nil {
			app.workerUsage(*w.Usage)
		}
		if d.Focus != "" {
			ui.Text(d.Focus).Style(fillW, s.LineHeight(1.4)).Selectable()
		}
		for _, q := range d.Questions {
			ui.Text("• " + q).Style(fillW).Selectable()
		}
		if len(d.Files) > 0 {
			muted(strings.Join(d.Files, "\n")).Style(fillW).Selectable()
		}
	})
}
