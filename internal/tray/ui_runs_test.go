package tray

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func focusTextField(t *testing.T, view *ui.Tester) {
	t.Helper()
	for _, a := range view.AccessAll() {
		if a.Role == ui.RoleTextField {
			view.ClickAt(a.Bounds.X+a.Bounds.W/2, a.Bounds.Y+a.Bounds.H/2)
			view.Frame()
			return
		}
	}
	t.Fatalf("no text field: %q", view.Texts())
}

func TestUIRunsAndManualIsolation(t *testing.T) {
	status := api.Status{Language: "en", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}
	t.Run("manual editor separates A, B adjustment, in-flight A and newer C", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Model, cfg.Effort, cfg.Intensity = "base", "high", store.IntensityLight
		cfg.Repos = []store.RepoConfig{{Name: "o/r"}}
		base := &fakeClient{
			status: status, cfg: cfg, hasCfg: true,
			prs: []engine.PRView{testPRView("o/r", 7), testPRView("o/r", 8)},
		}
		gate := &gatedEnqueueClient{fakeClient: base, started: make(chan struct{}), release: make(chan struct{})}
		m := NewModel(gate)
		m.SetWindowVisible(true)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		m.SetWBMode(wbModePRs)
		m.Select("o/r", 7)
		v := ui.NewTester(m.View, 1180, 760)
		click := func(label string) {
			t.Helper()
			if err := v.Click(label); err != nil {
				t.Fatalf("click %q: %v; texts=%q", label, err, v.Texts())
			}
			v.Frame()
		}

		// Enter A in the temporary manual editor on the Runs page.
		click(m.Text("customLinkToggle"))
		if !m.enqueueAdvOpen || m.ActivePage() != PageRuns {
			t.Fatalf("manual editor did not open on Runs: open=%v page=%d", m.enqueueAdvOpen, m.ActivePage())
		}
		if !v.HasText(m.Text("qManualDraft")) {
			t.Fatalf("manual editor lost its local-only note: %q", v.Texts())
		}
		v.Type("o/r#7")
		v.Frame()
		if m.enqueuePR != "o/r#7" || !v.HasText("o/r#7") || !v.HasText(m.Text("manualFinalTarget")) || m.suspendedInput != nil {
			t.Fatalf("draft A or its final target missing: input=%q suspended=%v texts=%q", m.enqueuePR, m.suspendedInput, v.Texts())
		}
		sessionA := m.enqueueFormSession

		// Switch to B's adjustment editor from the PR detail; A is parked.
		click(m.Text("navWorkbench"))
		click("pull o/r#8")
		if repo, n := m.Selection(); repo != "o/r" || n != 8 {
			t.Fatalf("selection did not move to B: %s#%d", repo, n)
		}
		click(m.Text("manualAdjust"))
		if !m.enqueueAdvOpen || m.ActivePage() != PageRuns || m.enqueuePR != "o/r#8" || !m.enqueueOverridesOpen {
			t.Fatalf("B adjustment editor not active: open=%v page=%d input=%q overrides=%v", m.enqueueAdvOpen, m.ActivePage(), m.enqueuePR, m.enqueueOverridesOpen)
		}
		if m.suspendedInput == nil || m.suspendedInput.enqueuePR != "o/r#7" || m.enqueueFormSession == sessionA {
			t.Fatalf("A was not parked for B: suspended=%+v session=%d", m.suspendedInput, m.enqueueFormSession)
		}
		if !v.HasText(m.Text("manualFinalTarget")) || !v.HasText("o/r#8") {
			t.Fatalf("B target not shown: %q", v.Texts())
		}

		// Restore A through the manual review entry.
		sessionB := m.enqueueFormSession
		click(m.Text("customLinkToggle"))
		if !m.enqueueAdvOpen || m.enqueuePR != "o/r#7" || m.suspendedInput != nil || m.enqueueFormSession == sessionB {
			t.Fatalf("A was not restored: input=%q suspended=%v session=%d", m.enqueuePR, m.suspendedInput, m.enqueueFormSession)
		}
		if !v.HasText(m.Text("manualFinalTarget")) {
			t.Fatalf("restored A target not shown: %q", v.Texts())
		}

		// Submit A, then keep editing C while the old request is still in flight.
		click(m.Text("qEnqueueBtn"))
		select {
		case <-gate.started:
		case <-time.After(3 * time.Second):
			t.Fatal("request A did not start")
		}
		v.Frame()
		focusTextField(t, v)
		v.Key(ui.Cmd, ui.KeyA)
		v.Type("o/s#9")
		v.Frame()
		if m.enqueuePR != "o/s#9" {
			t.Fatalf("in-flight editor did not accept newer draft C: %q", m.enqueuePR)
		}
		if !v.HasText(m.Text("manualFinalTarget")) || !v.HasText("o/s#9") {
			t.Fatalf("newer draft C target not shown: %q", v.Texts())
		}
		if submit, ok := v.AccessByRole(ui.RoleButton, m.Text("qEnqueueBtn")); !ok || !submit.Disabled {
			t.Fatalf("submit must stay disabled while the earlier request is in flight: %+v found=%t", submit, ok)
		}

		close(gate.release)
		waitPhaseB(t, func() bool { v.Frame(); return !m.manualEnqueueBusy() })
		v.Frame()
		if m.enqueuePR != "o/s#9" || m.enqueueSuccess != "" || m.enqueueFormError != nil {
			t.Fatalf("late success A changed newer draft C: input=%q success=%q err=%v", m.enqueuePR, m.enqueueSuccess, m.enqueueFormError)
		}
		if v.HasText(fmt.Sprintf(m.Text("reviewRequested"), "o/r#7")) || !v.HasText("o/s#9") {
			t.Fatalf("late success receipt belonged to A or C vanished: %q", v.Texts())
		}
		if got := state.NewPRKey("o", "r", 7); m.enqueueEarlierAccepted.String() != got.String() {
			t.Fatalf("earlier accepted guard = %q, want %q", m.enqueueEarlierAccepted.String(), got.String())
		}
		base.mu.Lock()
		defer base.mu.Unlock()
		if len(base.reviewRequests) != 1 || base.reviewRequests[0] != (reviewRequest{pr: "o/r#7", via: "tray"}) {
			t.Fatalf("request payload = %+v, want only the explicit empty settings for A", base.reviewRequests)
		}
	})

	t.Run("failure detail orders result, actions, params, resources and logs", func(t *testing.T) {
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
		if !v.HasText(m.Text("jobRetryOriginal")) || !v.HasText(m.Text("jobRerunCurrent")) || !v.HasText(m.Text("jobViewPR")) {
			t.Fatalf("available actions missing or not distinguished: %q", v.Texts())
		}
		if !v.HasText(m.Text("jobNoLog")) {
			t.Fatalf("no-log path not explained: %q", v.Texts())
		}
		if _, ok := v.AccessByRole(ui.RoleButton, m.Text("openLog")); ok {
			t.Fatal("open log rendered without a log directory")
		}
		rects := make([]ui.Rect, 0, 5)
		for _, key := range []string{"jobResult", "jobActions", "jobRuntime", "jobResources", "jobLogs"} {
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

	t.Run("closed PR history stays readable without view PR", func(t *testing.T) {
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
		if _, ok := v.AccessByRole(ui.RoleButton, m.Text("jobViewPR")); ok {
			t.Fatal("View PR appeared for a closed PR outside review groups")
		}
	})

	t.Run("narrow window round trip and detail width breakpoint", func(t *testing.T) {
		running := testRunningAttempt("run-narrow", "o/r", 7)
		running.Stage = "review"
		pr := testPRView("o/r", 7)
		pr.Title = "narrow run title"
		pr.Current = &engine.RunStatus{State: "running", Latest: &running, Attempts: 1}
		pr.Running = &running
		f := &fakeClient{status: status, prs: []engine.PRView{pr}, attempts: []engine.AttemptView{running}}
		m := NewModel(f)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.navigate(navRuns)
		v := ui.NewTester(m.View, 480, 750)
		if !v.HasText(fmt.Sprintf(m.Text("runsActiveCount"), 1)) {
			t.Fatalf("runs header count is not the active run count: %q", v.Texts())
		}
		for _, key := range []string{"qAllJobs", "qRunning", "qWaiting", "filterError", "qDone"} {
			visibleLabel(t, v, m.Text(key), 480, 750)
		}
		visibleLabel(t, v, m.Text("navRuns"), 480, 750)
		visibleLabel(t, v, m.Text("customLinkToggle"), 480, 750)
		if !v.HasText(pr.Title) {
			t.Fatalf("narrow runs list missing row: %q", v.Texts())
		}
		if err := v.Click(pr.Title); err != nil {
			t.Fatalf("open narrow run detail: %v; texts=%q", err, v.Texts())
		}
		v.Frame()
		if !m.compactDetail || !v.HasText(m.Text("backToList")) || !v.HasText(m.Text("jobRuntime")) {
			t.Fatalf("narrow detail did not open: %q", v.Texts())
		}
		visibleLabel(t, v, m.Text("cancel"), 480, 750)
		if err := v.Click(m.Text("backToList")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.compactDetail || v.HasText(m.Text("backToList")) || !v.HasText(pr.Title) {
			t.Fatalf("back did not restore runs list: %q", v.Texts())
		}
		if err := v.Click(m.Text("customLinkToggle")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.enqueueAdvOpen || !v.HasText(m.Text("qManualDraft")) {
			t.Fatalf("narrow manual editor did not open: %q", v.Texts())
		}
		visibleLabel(t, v, m.Text("qEnqueueBtn"), 480, 750)
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.enqueueAdvOpen || !v.HasText(pr.Title) {
			t.Fatalf("cancelling narrow editor did not restore list: %q", v.Texts())
		}

		v.SetSize(360, 550)
		v.Frame()
		visibleLabel(t, v, m.Text("navRuns"), 360, 550)
		visibleLabel(t, v, m.Text("customLinkToggle"), 360, 550)
		if err := v.Click(m.Text("customLinkToggle")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.enqueueAdvOpen || !v.HasText(m.Text("qManualDraft")) {
			t.Fatalf("360 narrow manual editor did not open: %q", v.Texts())
		}
		visibleLabel(t, v, m.Text("cancel"), 360, 550)
		visibleLabel(t, v, m.Text("qEnqueueBtn"), 360, 550)
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}

		m.sidebarWidth = 540
		if !m.jobDetailWideAt(1180) {
			t.Fatal("640px detail width should use two-column params")
		}
		m.sidebarWidth = 541
		if m.jobDetailWideAt(1180) {
			t.Fatal("639px detail width should use single-column params")
		}
		if m.jobDetailWideAt(779) {
			t.Fatal("compact stacked detail should not use two-column params")
		}
	})

	t.Run("notification focus never closes manual editors", func(t *testing.T) {
		m, _ := manualTestModel(t)
		m.SetWBMode(wbModePRs)
		m.Select("o/r", 7)
		m.mu.Lock()
		m.notification = &notificationDetail{repo: "o/r", number: 7, loading: true}
		m.mu.Unlock()
		v := ui.NewTester(m.View, 1180, 760)
		v.Frame()
		if err := v.Click(m.Text("customLinkToggle")); err != nil {
			t.Fatalf("open manual review from notification focus: %v; texts=%q", err, v.Texts())
		}
		v.Frame()
		v.Frame()
		if !m.enqueueAdvOpen || m.notificationView() != nil || !v.HasText(m.Text("qManualDraft")) {
			t.Fatalf("notification focus closed the manual editor: open=%v target=%+v texts=%q", m.enqueueAdvOpen, m.notificationView(), v.Texts())
		}
	})

	t.Run("row adjustment survives notification focus", func(t *testing.T) {
		m, _ := manualTestModel(t)
		m.SetWBMode(wbModePRs)
		m.Select("o/r", 7)
		m.mu.Lock()
		m.notification = (&notificationDetail{repo: "o/r", number: 7}).prOnly()
		m.mu.Unlock()
		v := ui.NewTester(m.View, 1180, 760)
		v.Frame()
		if err := v.Click(m.Text("manualAdjust")); err != nil {
			t.Fatalf("open row adjustment from notification focus: %v; texts=%q", err, v.Texts())
		}
		v.Frame()
		v.Frame()
		if !m.enqueueAdvOpen || m.ActivePage() != PageRuns || m.notificationView() != nil ||
			m.enqueuePR != "o/r#7" || !m.enqueueOverridesOpen || !v.HasText(m.Text("manualFinalTarget")) {
			t.Fatalf("notification focus discarded the row adjustment: open=%v page=%d target=%+v input=%q overrides=%v texts=%q",
				m.enqueueAdvOpen, m.ActivePage(), m.notificationView(), m.enqueuePR, m.enqueueOverridesOpen, v.Texts())
		}
	})

	t.Run("narrow manual adjustment cancel returns to runs queue", func(t *testing.T) {
		for _, action := range []string{"cancel", "escape"} {
			t.Run(action, func(t *testing.T) {
				m, _ := manualTestModel(t)
				m.SetWBMode(wbModePRs)
				m.Select("o/r", 7)
				m.openReview("o/r", 7)
				v := ui.NewTester(m.View, 480, 750)
				v.Frame()
				if !m.compactDetail {
					t.Fatal("narrow PR detail did not open")
				}
				if err := v.Click(m.Text("manualAdjust")); err != nil {
					t.Fatalf("open manual adjustment: %v; texts=%q", err, v.Texts())
				}
				v.Frame()
				v.Frame()
				if !m.enqueueAdvOpen || m.ActivePage() != PageRuns || m.compactDetail || m.notificationView() != nil || !v.HasText(m.Text("manualFinalTarget")) {
					t.Fatalf("narrow adjustment did not open on the run queue: open=%v page=%d compactDetail=%v target=%+v texts=%q",
						m.enqueueAdvOpen, m.ActivePage(), m.compactDetail, m.notificationView(), v.Texts())
				}
				if action == "cancel" {
					if err := v.Click(m.Text("cancel")); err != nil {
						t.Fatalf("cancel adjustment: %v", err)
					}
				} else {
					v.Key(0, ui.KeyEscape)
				}
				v.Frame()
				v.Frame()
				if m.enqueueAdvOpen || m.compactDetail || v.HasText(m.Text("backToList")) || !v.HasText(m.Text("qAllJobs")) {
					t.Fatalf("narrow cancel did not return to the runs queue: open=%v compactDetail=%v texts=%q", m.enqueueAdvOpen, m.compactDetail, v.Texts())
				}
			})
		}
	})

	t.Run("narrow runs navigation from notification shows the queue", func(t *testing.T) {
		m, _ := manualTestModel(t)
		m.SetWBMode(wbModePRs)
		m.Select("o/r", 7)
		m.mu.Lock()
		m.notification = &notificationDetail{repo: "o/r", number: 7, loading: true}
		m.mu.Unlock()
		v := ui.NewTester(m.View, 480, 750)
		v.Frame()
		if err := v.Click(m.Text("navRuns")); err != nil {
			t.Fatalf("navigate to runs from notification focus: %v; texts=%q", err, v.Texts())
		}
		v.Frame()
		v.Frame()
		if m.compactDetail || m.notificationView() != nil || v.HasText(m.Text("backToList")) {
			t.Fatalf("narrow runs navigation kept notification detail: compactDetail=%v target=%+v texts=%q", m.compactDetail, m.notificationView(), v.Texts())
		}
		for _, key := range []string{"qAllJobs", "qRunning", "qWaiting", "filterError", "qDone"} {
			if !v.HasText(m.Text(key)) {
				t.Fatalf("narrow runs navigation skipped the queue: missing %q in %q", key, v.Texts())
			}
		}
		if repo, n := m.Selection(); repo != "o/r" || n != 7 {
			t.Fatalf("narrow runs navigation changed selection to %s#%d", repo, n)
		}
	})

	t.Run("orphan run detail clears residual notification focus", func(t *testing.T) {
		orphan := engine.AttemptView{
			ID: "run-orphan", Head: "head", Trigger: policy.TriggerWatch,
			StartedAt: time.Now().Add(-time.Minute), Outcome: state.OutcomeSucceeded,
			Model: "provider/orphan-model", ModelSource: "route orphan",
		}
		f := &fakeClient{status: status, prs: []engine.PRView{testPRView("o/r", 7)}, attempts: []engine.AttemptView{orphan}}
		m := NewModel(f)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.navigate(navRuns)
		m.mu.Lock()
		m.notification = (&notificationDetail{repo: "o/r", number: 7}).prOnly()
		m.mu.Unlock()
		m.compactDetail = true
		v := ui.NewTester(m.View, 1180, 760)
		v.Frame()
		if m.notificationView() == nil {
			t.Fatal("notification focus fixture was not active")
		}
		m.openJob(orphan)
		v.Frame()
		if m.notificationView() != nil || m.selectedAttempt.ID != orphan.ID || !v.HasText(m.Text("jobRuntime")) {
			t.Fatalf("orphan run detail stayed on PR overview: target=%+v selected=%q texts=%q", m.notificationView(), m.selectedAttempt.ID, v.Texts())
		}
	})

	t.Run("in-flight bare number binds the single repository", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Model, cfg.Effort, cfg.Intensity = "base", "high", store.IntensityLight
		cfg.Repos = []store.RepoConfig{{Name: "o/r"}}
		base := &fakeClient{
			status: status, cfg: cfg, hasCfg: true,
			inventory: &api.WatchInventory{State: "complete", Login: "one", Repos: []api.WatchRepo{{Name: "o/r", InScope: true, Scan: "success"}}},
			prs:       []engine.PRView{testPRView("o/r", 7)},
		}
		gate := &gatedEnqueueClient{fakeClient: base, started: make(chan struct{}), release: make(chan struct{})}
		m := NewModel(gate)
		m.SetWindowVisible(true)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		m.setManualReviewOpen(true)
		v := ui.NewTester(m.View, 1180, 760)
		v.Type("o/r#7")
		v.Frame()
		if m.selectedEnqRepo != "" {
			t.Fatalf("complete reference kept a hidden repository choice: %q", m.selectedEnqRepo)
		}
		if err := v.Click(m.Text("qEnqueueBtn")); err != nil {
			t.Fatalf("submit complete reference: %v; texts=%q", err, v.Texts())
		}
		select {
		case <-gate.started:
		case <-time.After(3 * time.Second):
			t.Fatal("request A did not start")
		}
		v.Frame()
		focusTextField(t, v)
		v.Key(ui.Cmd, ui.KeyA)
		v.Type("#9")
		v.Frame()
		if m.enqueuePR != "#9" || m.selectedEnqRepo != "o/r" || !m.autoRepo {
			t.Fatalf("in-flight bare number did not bind the unique repository: input=%q repo=%q auto=%v", m.enqueuePR, m.selectedEnqRepo, m.autoRepo)
		}
		if !v.HasText(m.Text("manualFinalTarget")) || !v.HasText("o/r#9") || v.HasText(m.Text("refInvalid")) {
			t.Fatalf("in-flight bare number lost its target or reported invalid: %q", v.Texts())
		}
		if submit, ok := v.AccessByRole(ui.RoleButton, m.Text("qEnqueueBtn")); !ok || !submit.Disabled {
			t.Fatalf("submit must stay disabled while the earlier request is in flight: %+v found=%t", submit, ok)
		}
		close(gate.release)
		waitPhaseB(t, func() bool { v.Frame(); return !m.manualEnqueueBusy() })
		v.Frame()
		if m.enqueuePR != "#9" || m.enqueueSuccess != "" {
			t.Fatalf("late success A changed newer bare draft C: input=%q success=%q", m.enqueuePR, m.enqueueSuccess)
		}
	})

	t.Run("in-flight bare number still allows choosing among repositories", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Model, cfg.Effort, cfg.Intensity = "base", "high", store.IntensityLight
		cfg.Repos = []store.RepoConfig{{Name: "o/r"}, {Name: "o/s"}}
		repos := []api.WatchRepo{
			{Name: "o/r", InScope: true, Scan: "success"},
			{Name: "o/s", InScope: true, Scan: "success"},
		}
		base := &fakeClient{
			status: status, cfg: cfg, hasCfg: true,
			inventory: &api.WatchInventory{State: "complete", Login: "one", Repos: repos},
			prs:       []engine.PRView{testPRView("o/r", 7)},
		}
		gate := &gatedEnqueueClient{fakeClient: base, started: make(chan struct{}), release: make(chan struct{})}
		m := NewModel(gate)
		m.SetWindowVisible(true)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
		m.setManualReviewOpen(true)
		v := ui.NewTester(m.View, 1180, 760)
		v.Type("o/r#7")
		v.Frame()
		if err := v.Click(m.Text("qEnqueueBtn")); err != nil {
			t.Fatalf("submit complete reference: %v; texts=%q", err, v.Texts())
		}
		select {
		case <-gate.started:
		case <-time.After(3 * time.Second):
			t.Fatal("request A did not start")
		}
		v.Frame()
		focusTextField(t, v)
		v.Key(ui.Cmd, ui.KeyA)
		v.Type("#9")
		v.Frame()
		if m.enqueuePR != "#9" || m.selectedEnqRepo != "" {
			t.Fatalf("multi-repo bare draft bound or lost input unexpectedly: input=%q repo=%q", m.enqueuePR, m.selectedEnqRepo)
		}
		if err := v.Click("o/s"); err != nil {
			t.Fatalf("choose repository during in-flight request: %v; texts=%q", err, v.Texts())
		}
		v.Frame()
		if m.selectedEnqRepo != "o/s" || m.autoRepo || !v.HasText(m.Text("manualFinalTarget")) || !v.HasText("o/s#9") || v.HasText(m.Text("refInvalid")) {
			t.Fatalf("in-flight repository choice did not reach the target: repo=%q auto=%v texts=%q", m.selectedEnqRepo, m.autoRepo, v.Texts())
		}
		close(gate.release)
		waitPhaseB(t, func() bool { v.Frame(); return !m.manualEnqueueBusy() })
		v.Frame()
		if m.enqueuePR != "#9" || m.selectedEnqRepo != "o/s" || m.enqueueSuccess != "" {
			t.Fatalf("late success A changed newer chosen draft C: input=%q repo=%q success=%q", m.enqueuePR, m.selectedEnqRepo, m.enqueueSuccess)
		}
	})
}
