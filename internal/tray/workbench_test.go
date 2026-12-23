package tray

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestInboxOnlyDisplaysActionablePRs(t *testing.T) {
	f := &fakeClient{prs: []engine.PRView{testPRView("o/r", 3)}}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.Select("o/r", 3)
	view := ui.NewTester(m.View, 1180, 760)
	if view.HasText(f.prs[0].Title) || !view.HasText(m.Text("inboxEmpty")) {
		t.Fatalf("idle PR in inbox: %q", view.Texts())
	}
	f.prs = append(f.prs, errorPRView("another/repo", 7, "latest"))
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if repo, n := m.Selection(); repo != "another/repo" || n != 7 {
		t.Fatalf("selection %s#%d is not the first actionable PR", repo, n)
	}
}

func TestQueuedRunRecordOpensPRDetail(t *testing.T) {
	other := testPRView("o/r", 7)
	other.Title = "unrelated open PR"
	pr := testPRView("o/r", 8)
	pr.Request = &state.Request{Via: "tray"}
	pr.Current = &engine.RunStatus{State: "candidate"}
	m := NewModel(&fakeClient{prs: []engine.PRView{other, pr}})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.navigate(navRuns)
	m.queueFilter = queueFilterWaiting
	m.Select("o/r", 7)
	v := ui.NewTester(m.View, 1180, 760)
	if !v.HasText(pr.Title) {
		t.Fatalf("waiting runs missing queued PR: %q", v.Texts())
	}
	if err := v.Click(pr.Title); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if repo, n := m.Selection(); repo != "o/r" || n != 8 || m.ActivePage() != PageRuns {
		t.Fatalf("run record did not reveal its PR without leaving records: %s#%d page=%d", repo, n, m.ActivePage())
	}
	if !v.HasText(m.Text("jobPROverview")) {
		t.Fatalf("runs detail without a selected run is not labeled PR overview: %q", v.Texts())
	}
}

func TestManualReviewValidateRetryAndSubmit(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "a/app"}, {Name: "b/app"}}
	f := &fakeClient{cfg: cfg, hasCfg: true, reviewErr: errors.New("try again")}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.setup.escaped = true // existing installation with its own manual review entry
	redraw := make(chan struct{}, 4)
	m.Redraw = func() { redraw <- struct{}{} }
	v := ui.NewTester(m.View, 1180, 760)
	if err := v.Click(m.Text("customLinkToggle")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	v.Type("#42")
	v.Key(0, ui.KeyEnter)
	if !v.HasText(m.Text("manualPickRepo")) || m.manualEnqueueBusy() {
		t.Fatalf("ambiguous repo was accepted: %q", v.Texts())
	}
	if err := v.Click("b/app"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText("b/app#42") {
		t.Fatal("missing target preview")
	}
	if err := v.Click(m.Text("qEnqueueBtn")); err != nil {
		t.Fatal(err)
	}
	wait := func() {
		t.Helper()
		// A cold inbox can redraw for a provider read before the submission.
		timeout := time.After(3 * time.Second)
		for {
			select {
			case <-redraw:
				if !m.manualEnqueueBusy() {
					v.Frame()
					return
				}
			case <-timeout:
				t.Fatal("no submit result")
			}
		}
	}
	wait()
	if m.enqueuePR != "#42" || m.enqueueFormError == nil || m.enqueueFormError.Error() != "try again" || len(f.reviewRequests) != 1 {
		t.Fatalf("failed request changed input or submitted twice: %q / %q / %d", m.enqueuePR, m.enqueueFormError, len(f.reviewRequests))
	}
	f.reviewErr = nil
	clickTestFieldPlaceholder(t, v, m.Text("qPRPlaceholder"))
	v.Key(0, ui.KeyEnter)
	wait()
	if m.enqueuePR != "" || m.enqueueSuccess != "b/app#42" || len(f.reviewRequests) != 2 {
		t.Fatalf("retry failed: %q", v.Texts())
	}
}

func TestCompactReviewAndBack(t *testing.T) {
	for _, lang := range []string{"zh", "ja", "en"} {
		m := NewModel(&fakeClient{status: api.Status{Language: lang, Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}, prs: []engine.PRView{errorPRView("o/r", 7, "err")}})
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		v := ui.NewTester(m.View, 480, 740)
		if err := v.Click("o/r#7"); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if !m.compactDetail || !v.HasText(m.Text("backToList")) {
			t.Fatalf("%s did not open detail", lang)
		}
		if err := v.Click(m.Text("backToList")); err != nil {
			t.Fatal(err)
		}
		v.Frame()
		if m.compactDetail || v.HasText(m.Text("backToList")) ||
			!v.HasText(m.Text("wbModePRs")) || !v.HasText("o/r#7") {
			t.Fatalf("%s back did not restore the compact list: %q", lang, v.Texts())
		}
	}
}

func TestDraftSelectionBarAndDiscardGuard(t *testing.T) {
	d := draft("focused")
	m := NewModel(&fakeClient{drafts: []store.Draft{d}})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	v := ui.NewTester(m.View, 1180, 760)
	for deadline := time.Now().Add(2 * time.Second); !v.HasText(m.Text("localOnly")) && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
		v.Frame()
	}
	if !v.HasText(m.Text("localOnly")) || v.HasText(m.Text("skippedBtn")) {
		t.Fatalf("local investigation was misclassified: %q", v.Texts())
	}
	if err := v.Click(m.Text("publish")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !v.HasText(fmt.Sprintf(m.Text("draftWillPublish"), 1, 2)) {
		t.Fatalf("selection count stale: %q", v.Texts())
	}
	if err := v.Click(m.Text("discardDraft")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if prompt, _ := m.discardState(); prompt == nil || prompt.draftID != d.ID || !v.HasText(m.Text("discardDraftQuestion")) {
		t.Fatalf("discard did not request confirmation: %q", v.Texts())
	}
	if err := v.Click(m.Text("cancel")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if prompt, _ := m.discardState(); prompt != nil || !v.HasText(m.Text("draftPreviewPublish")) {
		t.Fatal("cancel did not restore actions")
	}
}

func TestRepositoryFilterPreservesOriginalIndex(t *testing.T) {
	rows := []repoRow{{Name: "other/app", Index: 0}, {Name: "team/app", Index: 1}, {Name: "team/new", Index: -1}}
	got := filterRepoRows(rows, " TEAM/ ")
	if len(got) != 2 || got[0].Index != 1 || got[1].Index != -1 {
		t.Fatalf("wrong rows: %+v", got)
	}
}

func TestPreviousReceiptStaysWithOriginalPR(t *testing.T) {
	m := NewModel(&fakeClient{})
	m.postFeedbackDraft, m.postFeedbackRepo, m.postFeedbackNumber = "posted", "project/app", 90
	m.postFeedback.ReviewID = 123
	m.postFeedback.Warnings = []string{"example warning"}
	v := ui.NewTester(func(c *ui.Context) { m.previousReceipt(c, PRItem{Repo: "other/app", Number: 2}) }, 760, 220)
	if !v.HasText("project/app#90") || !v.HasText("example warning") {
		t.Fatalf("receipt lost: %q", v.Texts())
	}
	if err := v.Click("X"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if v.HasText("project/app#90") {
		t.Fatal("receipt did not close")
	}
}
func TestStatusBarQuotaShortcutNavigatesToLimits(t *testing.T) {
	m := NewModel(&fakeClient{})
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubUI)
	status := api.Status{Language: "en"}
	status.Watch.Hour = 7
	status.Watch.HourLimit = 20
	status.Watch.Day = 32
	status.Watch.DayLimit = 100
	v := ui.NewTester(func(c *ui.Context) { m.statusBar(c, status, nil, true, "", nil) }, 640, 60)
	label := fmt.Sprintf("%s 7/20", m.Text("statusQuotaHour"))
	if err := v.Click(label); err != nil {
		t.Fatalf("status bar quota shortcut %q not clickable: %v", label, err)
	}
	if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubPolling {
		t.Fatalf("quota shortcut landed on page=%d sub=%d", m.ActivePage(), m.ConfigSubPage())
	}
}

func TestRepositoryShortcutFilterIsClearableAndDoesNotStick(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "o/current"}}
	m := NewModel(&fakeClient{cfg: cfg, hasCfg: true})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.openRepoList("o/historical")
	v := ui.NewTester(m.View, 1180, 760)
	if !v.HasText(m.Text("noMatches")) {
		t.Fatalf("expected missing historical repository: %q", v.Texts())
	}
	if err := v.Click(m.Text("clearFilters")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.repoQuery != "" || !v.HasText("o/current") {
		t.Fatalf("clearing filter did not restore repositories: %q", v.Texts())
	}
	m.openRepoList("o/historical")
	m.navigate(navSettings)
	m.navigate(navRepositories)
	v.Frame()
	if m.repoQuery != "" || !v.HasText("o/current") {
		t.Fatalf("shortcut filter persisted across navigation: %q", v.Texts())
	}
	m.repoQuery = "current"
	m.navigate(navSettings)
	m.navigate(navRepositories)
	if m.repoQuery != "current" {
		t.Fatal("ordinary search was not retained")
	}
}

func TestPoolsPageShowsInvalidDefaultModel(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Model = "missing/some-model"
	m, _ := phaseBFixture(t, cfg)
	m.navigate(navModels)
	m.modelTab = modelsPools
	v := ui.NewTester(m.View, 1180, 760)
	notice := fmt.Sprintf(m.Text("invalidModelSelection"), cfg.Model, "missing")
	if !v.HasText(notice) {
		t.Fatalf("missing default-model warning: %q", v.Texts())
	}
}

func TestPendingFilterCountsSamePRsAsDestination(t *testing.T) {
	for _, tc := range []struct {
		name   string
		drafts []store.Draft
		want   []string
	}{
		{
			name: "draft and uncertain publication on one PR",
			drafts: []store.Draft{
				{ID: "review", Owner: "o", Repo: "r", Number: 7, Status: store.DraftOpen},
				{ID: "uncertain", Owner: "o", Repo: "r", Number: 7, Status: store.DraftOpen, PublishIntent: &store.PublishIntent{ID: "receipt"}},
			},
			want: []string{"o/r#7"},
		},
		{
			name:   "publishing PR remains in pending filter",
			drafts: []store.Draft{{ID: "publishing", Owner: "o", Repo: "r", Number: 8, Status: store.DraftOpen, Posting: true}},
			want:   []string{"o/r#8"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModel(&fakeClient{
				prs:    []engine.PRView{testPRView("o/r", 7), testPRView("o/r", 8), testPRView("o/r", 9)},
				drafts: tc.drafts,
			})
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.setup.escaped = true // existing installation with its own PR lists
			v := ui.NewTester(m.View, 690, 760)
			if err := v.Click(m.Text("wbModePRs")); err != nil {
				t.Fatalf("open compact PR list: %v", err)
			}
			if err := v.Click(m.Text("filterPending")); err != nil {
				t.Fatalf("pending filter is not clickable: %v", err)
			}
			if m.WBMode() != wbModePRs || m.filterTab != 1 || v.HasText(m.Text("backToList")) {
				t.Fatalf("pending filter did not keep the compact filtered list: %q", v.Texts())
			}
			for _, ref := range []string{"o/r#7", "o/r#8", "o/r#9"} {
				want := 0
				if ref == tc.want[0] {
					want = 1
				}
				if got := exactTextCount(v.Texts(), "pull "+ref); got != want {
					t.Fatalf("%s occurred %d times in pending list, want %d: %q", ref, got, want, v.Texts())
				}
			}
		})
	}
}

func TestManualReviewOldSuccessIsNotShownAfterReopening(t *testing.T) {
	for _, route := range []string{"cancel", "navRepos"} {
		t.Run(route, func(t *testing.T) {
			f := &fakeClient{}
			m := NewModel(f)
			m.setup.escaped = true // existing installation with its own manual review entry
			v := ui.NewTester(m.View, 1180, 760)
			click := func(key string) {
				t.Helper()
				if err := v.Click(m.Text(key)); err != nil {
					t.Fatal(err)
				}
			}
			click("customLinkToggle")
			v.Type("o/r#7")
			click("qEnqueueBtn")
			receipt := fmt.Sprintf(m.Text("reviewRequested"), "o/r#7")
			waitPhaseB(t, func() bool {
				v.Frame()
				return v.HasText(receipt)
			})
			click(route)
			if route == "navRepos" {
				click("navWorkbench")
			}
			click("customLinkToggle")
			if m.enqueuePR != "" || v.HasText(receipt) || !v.HasText(m.Text("qEnqueueBtn")) {
				t.Fatalf("new session showed previous success: %q", v.Texts())
			}
			f.mu.Lock()
			calls := len(f.reviewRequests)
			f.mu.Unlock()
			if calls != 1 {
				t.Fatalf("reopening made more than one request: %d", calls)
			}
		})
	}
}

func TestManualReviewFailureIsDismissedWhenFormReopens(t *testing.T) {
	const reason = "daemon refused the request"
	f := &fakeClient{reviewErr: errors.New(reason)}
	m := NewModel(f)
	m.setup.escaped = true // existing installation with its own manual review entry
	v := ui.NewTester(m.View, 1180, 760)
	click := func(key string) {
		t.Helper()
		if err := v.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
	}
	click("customLinkToggle")
	v.Type("o/r#7")
	click("qEnqueueBtn")
	waitPhaseB(t, func() bool {
		v.Frame()
		return v.HasText(reason)
	})
	click("cancel")
	click("customLinkToggle")
	if m.enqueuePR != "o/r#7" || v.HasText(reason) {
		t.Fatalf("reopening lost the draft or retained its old error: %q", v.Texts())
	}
	f.mu.Lock()
	f.reviewErr = nil
	f.mu.Unlock()
	click("qEnqueueBtn")
	waitPhaseB(t, func() bool {
		v.Frame()
		return v.HasText(fmt.Sprintf(m.Text("reviewRequested"), "o/r#7"))
	})
}

func TestManualReviewResultAcrossSessionsPreservesDraft(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed=%t", fail), func(t *testing.T) {
			const ref, reason = "o/r#7", "daemon returned an old failure"
			f := &gatedEnqueueClient{
				fakeClient: &fakeClient{}, started: make(chan struct{}), release: make(chan struct{}),
			}
			if fail {
				f.fakeClient.reviewErr = errors.New(reason)
			}
			m := NewModel(f)
			v := ui.NewTester(m.View, 1180, 760)
			click := func(key string) {
				t.Helper()
				if err := v.Click(m.Text(key)); err != nil {
					t.Fatal(err)
				}
			}
			click("customLinkToggle")
			v.Type(ref)
			click("qEnqueueBtn")
			select {
			case <-f.started:
			case <-time.After(3 * time.Second):
				t.Fatal("request did not start")
			}
			click("cancel")
			click("customLinkToggle")
			if !m.manualEnqueueBusy() || m.enqueuePR != ref {
				t.Fatal("closing the busy form discarded its in-flight draft")
			}
			submitButton := func() ui.AccessInfo {
				t.Helper()
				submit, found := v.AccessByRole(ui.RoleButton, m.Text("qEnqueueBtn"))
				if !found {
					t.Fatal("submit button missing")
				}
				return submit
			}
			if !submitButton().Disabled {
				t.Fatal("the reopened form allowed a second enqueue while busy")
			}
			close(f.release)
			waitPhaseB(t, func() bool {
				v.Frame()
				return !m.manualEnqueueBusy()
			})
			v.Frame()
			if m.enqueuePR != ref || v.HasText(reason) || v.HasText(fmt.Sprintf(m.Text("reviewRequested"), ref)) {
				t.Fatalf("an old request changed the reopened draft or showed old feedback: %q", v.Texts())
			}
			if fail {
				if submitButton().Disabled {
					t.Fatal("an earlier failed request blocked retry")
				}
				return
			}
			if !v.HasText(fmt.Sprintf(m.Text("reviewAlreadyRequested"), ref)) || !submitButton().Disabled {
				t.Fatalf("accepted earlier enqueue not distinguished or same target not guarded: %q", v.Texts())
			}
			v.Key(0, ui.KeyEnter)
			f.mu.Lock()
			calls := len(f.reviewRequests)
			f.mu.Unlock()
			if calls != 1 {
				t.Fatalf("accepted request was submitted twice: %d calls", calls)
			}
			// Mode changes and alternate spellings cannot resubmit the same target.
			m.enqueuePR = "https://github.com/O/R/pull/07"
			m.enqueueEffortIdx = 1
			m.manualEnqueueEdited()
			v.Frame()
			if !submitButton().Disabled || m.prepareManualEnqueue() != nil {
				t.Fatal("rewriting the accepted PR reference allowed a duplicate")
			}
			m.enqueuePR = "o/r#8"
			m.manualEnqueueEdited()
			v.Frame()
			if submitButton().Disabled || v.HasText(fmt.Sprintf(m.Text("reviewAlreadyRequested"), ref)) {
				t.Fatal("an earlier success leaked into the draft for another PR")
			}
		})
	}
}

// An unrendered response and the click releasing Cancel can reach the same
// frame. Closing must still take precedence over clearing or showing a result.
func TestManualReviewCancelWinsOverUnrenderedSuccess(t *testing.T) {
	const ref = "o/r#7"
	f := &gatedEnqueueClient{
		fakeClient: &fakeClient{}, started: make(chan struct{}), release: make(chan struct{}),
	}
	m := NewModel(f)
	m.setup.escaped = true // existing installation with its own manual review entry
	v := ui.NewTester(m.View, 1180, 760)
	if err := v.Click(m.Text("customLinkToggle")); err != nil {
		t.Fatal(err)
	}
	v.Type(ref)
	if err := v.Click(m.Text("qEnqueueBtn")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not start")
	}
	cancel := visibleLabel(t, v, m.Text("cancel"), 1180, 760)
	x, y := cancel.X+cancel.W/2, cancel.Y+cancel.H/2
	v.Press(x, y)
	close(f.release)
	waitPhaseB(t, func() bool { return !m.manualEnqueueBusy() })
	v.Release(x, y)
	// The old request also triggers the background refresh that turns the
	// service warning banner on; wait for that layout to settle before the
	// next click so its coordinates match the frame being clicked.
	m.refreshMu.Lock()
	m.refreshMu.Unlock()
	v.Frame()
	if err := v.Click(m.Text("customLinkToggle")); err != nil {
		t.Fatal(err)
	}
	if m.enqueuePR != ref || !v.HasText(fmt.Sprintf(m.Text("reviewAlreadyRequested"), ref)) {
		t.Fatalf("Cancel lost to an unrendered success: open=%v busy=%v page=%d raw=%q texts=%q", m.enqueueAdvOpen, m.manualEnqueueBusy(), m.ActivePage(), m.enqueuePR, v.Texts())
	}
}

func TestManualReviewCanIntentionallyRequestSamePRAgain(t *testing.T) {
	const input, key = "https://github.com/O/R/pull/07", "o/r#7"
	f := &gatedEnqueueClient{
		fakeClient: &fakeClient{status: api.Status{Language: "en", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}},
		started:    make(chan struct{}), release: make(chan struct{}),
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.setup.escaped = true // existing installation with its own manual review entry
	v := ui.NewTester(m.View, 1180, 760)
	click := func(label string) {
		t.Helper()
		if err := v.Click(m.Text(label)); err != nil {
			t.Fatal(err)
		}
	}
	assertSubmit := func(enabled bool) {
		t.Helper()
		button, ok := v.AccessByRole(ui.RoleButton, m.Text("qEnqueueBtn"))
		if !ok || enabled == button.Disabled {
			t.Fatalf("submit enabled=%t, want %t: %q", ok && !button.Disabled, enabled, v.Texts())
		}
	}
	assertRequests := func(want int) {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.reviewRequests) != want {
			t.Fatalf("got %d enqueue calls, want %d", len(f.reviewRequests), want)
		}
	}
	click("customLinkToggle")
	v.Type(input)
	click("qEnqueueBtn")
	select {
	case <-f.started:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not start")
	}
	click("cancel")
	click("customLinkToggle")
	close(f.release)
	waitPhaseB(t, func() bool {
		v.Frame()
		return v.HasText(fmt.Sprintf(m.Text("reviewAlreadyRequested"), key))
	})
	assertSubmit(false)
	click("reviewAgain")
	assertRequests(1) // Arming a new request must not enqueue it.
	assertSubmit(true)
	click("cancel")
	click("customLinkToggle")
	assertSubmit(false) // Previous permission belonged to the closed form.
	click("reviewAgain")
	click("manualAdjust")
	click("fullReviewCheckbox")
	assertSubmit(false) // Changing the review draft requires a new explicit intent.
	click("reviewAgain")
	if m.enqueuePR != input {
		t.Fatalf("starting another review changed the draft input: %q", m.enqueuePR)
	}
	assertRequests(1)
	const rejected = "daemon rejected the repeat"
	f.mu.Lock()
	f.reviewErr = errors.New(rejected)
	f.mu.Unlock()
	click("qEnqueueBtn")
	waitPhaseB(t, func() bool {
		v.Frame()
		return v.HasText(rejected)
	})
	assertSubmit(false) // The failed send consumed permission; it did not lock out retry.
	assertRequests(2)
	f.mu.Lock()
	f.reviewErr = nil
	f.mu.Unlock()
	click("reviewAgain")
	assertSubmit(true)
	click("qEnqueueBtn")
	waitPhaseB(t, func() bool {
		v.Frame()
		return v.HasText(fmt.Sprintf(m.Text("reviewRequested"), key))
	})
	if m.enqueuePR != "" {
		t.Fatal("the successful new request did not clear its own draft")
	}
	assertRequests(3)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.reviewRequests[2].params.Full {
		t.Fatalf("the explicit new request did not use the chosen review mode: %+v", f.reviewRequests[2])
	}
}

func TestManualReviewReceiptUsesCanonicalPR(t *testing.T) {
	m := NewModel(&fakeClient{})
	v := ui.NewTester(m.View, 1180, 760)
	if err := v.Click(m.Text("customLinkToggle")); err != nil {
		t.Fatal(err)
	}
	v.Type("https://github.com/O/R/pull/07")
	if err := v.Click(m.Text("qEnqueueBtn")); err != nil {
		t.Fatal(err)
	}
	waitPhaseB(t, func() bool {
		v.Frame()
		return m.enqueuePR == ""
	})
	if !v.HasText(fmt.Sprintf(m.Text("reviewRequested"), "o/r#7")) {
		t.Fatalf("manual review receipt did not show the canonical PR: %q", v.Texts())
	}
}
