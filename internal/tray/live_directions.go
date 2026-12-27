package tray

import (
	"strings"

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

func (app *App) directionRows(c *ui.Context, detail *prDetails, plan []review.LiveDirection, workers []review.LiveWorker) {
	shown := make(map[string]bool)
	for _, direction := range plan {
		card(c.Key(direction.WorkerName)).Children(func() {
			matched := false
			for _, worker := range workers {
				if worker.Name != direction.WorkerName || worker.Label != "" && worker.Label != direction.Label {
					continue
				}
				matched, shown[worker.ID] = true, true
				worker.Label = direction.Label
				app.workerRow(c.Key(worker.ID), detail.key, worker)
			}
			if !matched {
				ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
					ui.Text(c, direction.Label).Grow(1).MinWidth(0).FontWeight(600).Selectable()
					state := fallback(direction.State, "queued")
					chip(c, app.stage(state), workerTone(review.WorkerState(state)))
				})
			}
			if direction.Focus != "" || len(direction.Questions)+len(direction.Files) > 0 {
				ui.Collapsible(c.Key(direction.WorkerName), app.T("stream.focus"), detail.expanded("focus-"+direction.WorkerName), func() {
					ui.Column(c).FillWidth().Gap(sp2).Padding(sp1, 0).Children(func() {
						if direction.Focus != "" {
							ui.Text(c, direction.Focus).FillWidth().LineHeight(1.4).Selectable()
						}
						for _, question := range direction.Questions {
							ui.Text(c, "• "+question).FillWidth().Selectable()
						}
						if len(direction.Files) > 0 {
							muted(c, strings.Join(direction.Files, "\n")).FillWidth().Selectable()
						}
					})
				}).FillWidth()
			}
		})
	}
	for _, worker := range workers {
		if !shown[worker.ID] {
			card(c.Key(worker.ID)).Children(func() { app.workerRow(c, detail.key, worker) })
		}
	}
}
