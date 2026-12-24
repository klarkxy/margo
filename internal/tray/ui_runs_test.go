package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestUIRunsReadOnlyDetailAndOrdering(t *testing.T) {
	status := api.Status{Language: "en", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}

	t.Run("failure detail orders result, runtime, resources and logs without action buttons", func(t *testing.T) {
		failed := testAttempt("run-fail-order", "o/r", 7, state.OutcomeFailed)
		failed.ErrorClass = policy.ErrClassInternal
		failed.Error = "first line\nsecond line with detail"
		failed.Model = "provider/model-full"
		failed.ModelSource = "route external-contributors"
		failed.Params = &state.ReviewParams{Effort: "high", Plan: "groups", Intensity: string(store.IntensityHeavy), Timeout: "20m"}
		failed.Usage = &state.Usage{UncachedInput: 12345, CacheRead: 6789, Output: 3456}
		failed.LogDir = ""
		view := testPRView("o/r", 7)
		view.Title = "failed ordering job"
		view.Current = &engine.RunStatus{State: "failed", Latest: &failed, LastFailure: &failed, Attempts: 1}
		view.Last = &failed
		other := testPRView("o/r", 99)
		other.Title = "other selected PR"
		f := &fakeClient{status: status, prs: []engine.PRView{other, view}, attempts: []engine.AttemptView{failed}}
		m := NewModel(f)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.navigate(navRuns)
		m.Select("o/r", 99)
		v := ui.NewTester(m.View, 1180, 760)
		if err := v.Click(view.Title); err != nil {
			t.Fatalf("open failed run: %v; texts=%q", err, v.Texts())
		}
		v.Frame()
		if m.selectedAttempt.ID != failed.ID || !v.HasText("second line with detail") {
			t.Fatalf("full multiline failure missing: selected=%q texts=%q", m.selectedAttempt.ID, v.Texts())
		}
		for _, forbidden := range []string{"customLinkToggle", "batchRetry", "jobRetryOriginal", "jobRerunCurrent", "jobViewPR", "openLog"} {
			if _, ok := v.AccessByRole(ui.RoleButton, m.Text(forbidden)); ok {
				t.Fatalf("unexpected button %q in read-only run detail: %q", forbidden, v.Texts())
			}
		}
		if !v.HasText(m.Text("jobNoLog")) {
			t.Fatalf("no-log path not explained: %q", v.Texts())
		}
		rects := make([]ui.Rect, 0, 4)
		for _, key := range []string{"jobResult", "jobRuntime", "jobResources", "jobLogs"} {
			rect, ok := v.Find(m.Text(key))
			if !ok {
				t.Fatalf("section %q missing: %q", key, v.Texts())
			}
			rects = append(rects, rect)
		}
		for i := 1; i < len(rects); i++ {
			if rects[i].Y <= rects[i-1].Y {
				t.Fatalf("run detail sections out of order: %+v", rects)
			}
		}

		// Dragging the sidebar across the 639/640 content boundary switches
		// the parameter rows between two columns and one.
		m.sidebarWidth = 540
		v.Frame()
		stage, stageOK := v.Find(m.Text("jobStage"))
		model, modelOK := v.Find(m.Text("jobModel"))
		if !stageOK || !modelOK || model.X <= stage.X {
			t.Fatalf("640px detail content is not two-column: stage=%+v(%t) model=%+v(%t)", stage, stageOK, model, modelOK)
		}
		m.sidebarWidth = 541
		v.Frame()
		stage, stageOK = v.Find(m.Text("jobStage"))
		model, modelOK = v.Find(m.Text("jobModel"))
		if !stageOK || !modelOK || model.X != stage.X {
			t.Fatalf("639px detail content is not single-column: stage=%+v(%t) model=%+v(%t)", stage, stageOK, model, modelOK)
		}
	})

	t.Run("closed PR history stays readable", func(t *testing.T) {
		attempt := testAttempt("run-closed-history", "o/r", 7, state.OutcomeSucceeded)
		attempt.Model = "provider/history-model"
		pr := closedJobPR("o/r", 7, "closed history job")
		f := &fakeClient{status: status, attempts: []engine.AttemptView{attempt}, prs: []engine.PRView{pr}}
		m := jobsModel(t, f)
		m.navigate(navRuns)
		v := ui.NewTester(m.View, 1180, 760)
		if err := v.Click(pr.Title); err != nil {
			t.Fatalf("open closed history: %v; texts=%q", err, v.Texts())
		}
		v.Frame()
		if m.selectedAttempt.ID != attempt.ID || !v.HasText(pr.Title) || !v.HasText(attempt.Model) {
			t.Fatalf("closed history detail missing: %q", v.Texts())
		}
	})
}
