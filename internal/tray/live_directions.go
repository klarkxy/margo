package tray

import (
	"strings"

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

func (app *App) directionRows(detail *prDetails, plan []review.LiveDirection, workers []review.LiveWorker) {
	shown := make(map[string]bool)
	for _, dir := range plan {
		direction := dir
		detailGroup(func() {
			matched := false
			for _, w := range workers {
				if w.Name != direction.WorkerName || w.Label != "" && w.Label != direction.Label {
					continue
				}
				matched, shown[w.ID] = true, true
				worker := w
				worker.Label = direction.Label
				app.workerRow(detail.key, worker).Key(worker.ID)
			}
			if !matched {
				ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
					ui.Text(direction.Label).Style(grow1, s.FontWeight(s.Semibold)).Selectable()
					state := fallback(direction.State, "queued")
					chip(app.stage(state), workerTone(review.WorkerState(state)))
				})
			}
			if direction.Focus != "" || len(direction.Questions)+len(direction.Files) > 0 {
				app.collapsible("focus-"+direction.WorkerName, app.T("stream.focus"), detail.expanded("focus-"+direction.WorkerName), func() {
					ui.Column().Style(fillW, s.Gap(sp2), s.Padding(sp1, 0)).Children(func() {
						if direction.Focus != "" {
							ui.Text(direction.Focus).Style(fillW, s.LineHeight(1.4)).Selectable()
						}
						for _, question := range direction.Questions {
							ui.Text("• " + question).Style(fillW).Selectable()
						}
						if len(direction.Files) > 0 {
							muted(strings.Join(direction.Files, "\n")).Style(fillW).Selectable()
						}
					})
				})
			}
		}).Key(direction.WorkerName)
	}
	for _, w := range workers {
		if !shown[w.ID] {
			worker := w
			detailGroup(func() { app.workerRow(detail.key, worker) }).Key(worker.ID)
		}
	}
}
