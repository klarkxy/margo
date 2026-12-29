package tray

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func newWindow(t testing.TB, f *fakeClient) (*App, *ui.Tester) {
	t.Helper()
	a := newTestApp(f)
	a.OpenURL = func(link string) error { f.record("url " + link); return nil }
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	settleFrames(tt)
	return a, tt
}

func click(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if err := tt.Click(label); err != nil {
		t.Fatalf("click %q: %v; visible = %q", label, err, tt.Texts())
	}
	tt.Frame()
	if tt.Animating() {
		tt.Advance(300 * time.Millisecond)
	}
}

func framesUntil(t *testing.T, tt *ui.Tester, ok func() bool) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(until) {
			t.Fatalf("condition did not settle: %q", tt.Texts())
		}
		time.Sleep(time.Millisecond)
		tt.Frame()
	}
	tt.Frame()
}

func settle(t *testing.T, a *App, ok func() bool) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for {
		a.drain()
		if ok() {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("action did not finish: %v, save=%q, toast=%v", a.busy, a.cfg.saveErr, a.toasts)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPRSelectionAndFilters(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	if a.prs.filter != prFilterAttention || a.prs.selected != "acme/web-app#4616" {
		t.Fatalf("initial selection %d %q", a.prs.filter, a.prs.selected)
	}
	click(t, tt, a.T("pr.active"))
	if a.prs.filter != prFilterActive || !tt.HasText(f.prs[0].Title) {
		t.Fatal(tt.Texts())
	}
	click(t, tt, a.T("pr.all"))
	click(t, tt, a.T("pr.search"))
	tt.Type("chat")
	tt.Frame()
	if a.prs.selected != "example/chat#7" {
		t.Fatalf("search selected %q, texts %q", a.prs.selected, tt.Texts())
	}
	a.OpenNotification(EventReviewError{Repo: "acme/web-app", Number: 4616})
	tt.Frame()
	if a.prs.query != "" || a.prs.selected != "acme/web-app#4616" {
		t.Fatalf("notification not selected: %q", a.prs.selected)
	}
	click(t, tt, a.T("common.more"))
	click(t, tt, a.T("common.openGH"))
	if !f.called("url https://github.com/acme/web-app/pull/4616") {
		t.Fatal("wrong external link")
	}
}

func TestDraftKeepsPlanAndAssessmentAfterWorkerExpiry(t *testing.T) {
	client := sampleClient()
	draft := client.full["draft-chat-7"]
	draft.ReviewDirections = []string{"1. Canceling a response", "2. Retry boundaries"}
	draft.Assessment.Direction = "Keep cancellation scoped to one response."
	client.full[draft.ID] = draft
	app, tester := newWindow(t, client)
	app.openPR("example/chat", 7)
	syncFrame(app, tester)
	framesUntil(t, tester, func() bool { return tester.HasText(app.T("stream.assessment")) })
	click(t, tester, app.Tf("stream.planned", 2))
	click(t, tester, app.T("stream.assessment"))
	if !tester.HasText("Retry boundaries") || !tester.HasText("Keep cancellation scoped") || app.hints.live {
		t.Fatal(tester.Texts())
	}
}

func TestDraftPreviewGuardsAndPublish(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	a.OpenNotification(EventDraftReady{Repo: "example/chat", Number: 7})
	framesUntil(t, tt, func() bool { return a.prs.detail != nil && a.prs.detail.draft.ID == "draft-chat-7" })
	if !tt.HasText(a.T("pr.conclusion")) {
		t.Fatal(tt.Texts())
	}
	click(t, tt, a.T("pr.publish"))
	framesUntil(t, tt, func() bool { return a.prs.dialog.open })
	if f.called("post draft-chat-7") {
		t.Fatal("preview posted without confirmation")
	}
	q := a.prs.dialog
	if !a.reviewValid(q) {
		t.Fatalf("invalid initial preview: %+v", q)
	}
	for _, change := range []func(*reviewDialog){
		func(q *reviewDialog) { q.head = "new" }, func(q *reviewDialog) { q.identity = "other" }, func(q *reviewDialog) { q.key = "wrong/repo#3" }, func(q *reviewDialog) { q.revision = "newer" }, func(q *reviewDialog) { q.preview.HeadSHA = "other" },
	} {
		bad := q
		change(&bad)
		if a.reviewValid(bad) {
			t.Fatalf("accepted changed preview %+v", bad)
		}
		a.executeReview(bad)
	}
	if f.called("post draft-chat-7") || a.isBusy("pr.action") {
		t.Fatal("started a stale publication")
	}
	click(t, tt, a.T("common.cancel"))
	if f.called("post draft-chat-7") {
		t.Fatal("cancel posted a draft")
	}
	a.executeReview(q)
	settle(t, a, func() bool { return !a.isBusy("pr.action") })
	if !f.called("post draft-chat-7") {
		t.Fatalf("publish did not reach service, toasts %q", a.toasts)
	}
}

func TestChangedAccountBlocksPostEvenBeforeRefresh(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	a.openPR("example/chat", 7)
	it, ok := a.selectedPR()
	if !ok {
		t.Fatal("missing draft")
	}
	d := a.details(it)
	settle(t, a, func() bool { return !d.fetching && !d.loading })
	a.previewPublication(it, d)
	settle(t, a, func() bool { return !a.isBusy("pr.preview") })
	f.mu.Lock()
	f.auth.VerifiedLogin = "someoneelse"
	f.mu.Unlock()
	a.executeReview(a.prs.dialog)
	settle(t, a, func() bool { return !a.isBusy("pr.action") })
	if f.called("post draft-chat-7") {
		t.Fatal("publication crossed accounts")
	}
}

func TestDiscardNeedsConfirmation(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	a.OpenNotification(EventDraftReady{Repo: "example/chat", Number: 7})
	tt.Frame()
	click(t, tt, a.T("common.more"))
	click(t, tt, a.T("pr.discard"))
	if !a.prs.dialog.open || f.called("discard draft-chat-7") {
		t.Fatal("missing confirmation")
	}
	click(t, tt, a.T("common.cancel"))
	if f.called("discard draft-chat-7") {
		t.Fatal("cancel discarded draft")
	}
}

func TestPastePRForSearchAndManualReview(t *testing.T) {
	for _, input := range []string{"https://github.com/example/core/pull/414/files#diff-abcd", "example/core#414"} {
		client := sampleClient()
		app, tester := newWindow(t, client)
		app.prs.filter, app.prs.filterChosen, app.prs.query = prFilterAll, true, input
		syncFrame(app, tester)
		if rows := app.visiblePRs(); len(rows) != 1 || rows[0].Key != sampleStreamPR {
			t.Fatalf("unexpected matches for %q", input)
		}
		click(t, tester, app.T("pr.manual"))
		app.prs.manual.repo, app.prs.manual.number = input, "88"
		syncFrame(app, tester)
		if app.isBusy("pr.action") || client.called("review "+sampleStreamPR) {
			t.Fatal("paste submitted the review")
		}
		click(t, tester, app.T("pr.start"))
		framesUntil(t, tester, func() bool { return !app.isBusy("pr.action") })
		if !client.called("review " + sampleStreamPR) {
			t.Fatal("request did not use the pasted PR")
		}
	}
	for _, input := range []string{"https://example.org/o/r/pull/23", "https://github.com/o/r/issues/23", "o/r#0", "o/r#9999999999999999999999999"} {
		if _, _, ok := pastedPR(input); ok {
			t.Fatalf("invalid PR accepted: %q", input)
		}
	}
}

func TestManualReviewAndBatchPreview(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	click(t, tt, a.T("pr.manual"))
	if !a.prs.manual.open {
		t.Fatal("manual dialog closed")
	}
	a.prs.manual.repo = "example/cli"
	a.prs.manual.number = "12"
	syncFrame(a, tt)
	click(t, tt, a.T("pr.start"))
	framesUntil(t, tt, func() bool { return !a.isBusy("pr.action") })
	if !f.called("review example/cli#12") {
		t.Fatalf("manual review not started: %q", tt.Texts())
	}
	if ids := failedIDs(a.snap.Items); !slices.Equal(ids, []string{"att-fail"}) {
		t.Fatalf("batch scope %v", ids)
	}
	a.previewRetry([]string{"att-fail"})
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if !f.called("batch preview") || f.called("batch commit") {
		t.Fatal("retry missing preview")
	}
	a.retryBatch("commit")
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if !f.called("batch commit") || !a.prs.batch.running() {
		t.Fatal("no batch progress")
	}
	id := a.prs.batch.id
	a.retryBatch("stop")
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if !f.called("stop "+id) || !a.prs.batch.progress.Stopped || !a.prs.batch.running() {
		t.Fatal("stop must keep unfinished work visible")
	}
	a.retryBatch("refresh")
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if a.prs.batch.running() || !a.prs.batch.progress.Done {
		t.Fatal("finished batch did not settle")
	}
}

func TestRepositorySummaryAndAssistantHandoff(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	click(t, tt, a.T("nav.repos"))
	click(t, tt, "Acme/Web-App")
	if !tt.HasText(a.T("repo.mode")) || !tt.HasText(a.T("repo.adjustOne")) {
		t.Fatalf("missing repo detail: %q", tt.Texts())
	}
	if a.cfg.dirty() || tt.HasExactText(a.T("repo.owners")) || tt.HasExactText(a.T("repo.forks")) {
		t.Fatal("opening a repository changed the draft or mounted the scope editor")
	}
	click(t, tt, a.T("repo.adjustOne"))
	if a.page != string(PageRepos) || !a.assistant.drawer || a.assistant.focus.Repo != "Acme/Web-App" || !strings.Contains(a.assistant.input, "Acme/Web-App") {
		t.Fatalf("adjust button did not hand off to assistant: page=%s input=%q", a.page, a.assistant.input)
	}
	if f.called("save config") {
		t.Fatal("repository handoff made unexpected service write")
	}
}

func TestRepositoryAndRuleInteraction(t *testing.T) {
	client := sampleClient()
	client.config.Config.Watch.AutoPost = false
	app, tester := newWindow(t, client)
	showScope(app, queueRunning)
	syncFrame(app, tester)
	click(t, tester, app.T("nav.repos"))
	click(t, tester, "Acme/Web-App")
	click(t, tester, app.T("repo.viewPRs"))
	if app.page != string(PagePRs) || app.prs.scope != "" || app.prs.filter != prFilterAll || !strings.EqualFold(app.prs.query, "acme/web-app#") {
		t.Fatalf("lost repository filter or kept an old queue filter: %s %s", app.prs.scope, app.prs.query)
	}
	click(t, tester, app.T("nav.repos"))
	click(t, tester, app.T("rule.test"))
	if !tester.HasExactText(app.T("rule.run")) || tester.HasExactText(app.T("rule.add")) || tester.HasExactText(app.T("rule.addPerson")) {
		t.Fatal("repository rule testing must remain separate from editing")
	}
	click(t, tester, app.T("repo.rules"))
	settleFrames(tester)
	if app.page != string(PageSettings) || !app.settings.expanded["rules"] || !tester.HasExactText(app.T("rule.addPerson")) {
		t.Fatal("rules link did not open the shared settings row")
	}
	click(t, tester, app.T("rule.add"))
	if !app.repos.rule.edit {
		t.Fatal("no rule editor")
	}
	app.repos.rule.draft.Name = "review changes"
	syncFrame(app, tester)
	click(t, tester, app.T("common.done"))
	waitForApplied(t, app, tester)
	if app.cfg.dirty() || len(app.cfg.base.Routes) != 2 || !client.called("save config") {
		t.Fatal("confirmed rule did not apply")
	}
}

func TestUsageDrillDownAndWindowChange(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	click(t, tt, a.T("nav.usage"))
	click(t, tt, a.T("usage.7d"))
	if a.hints.metricsRange != api.MetricsRange7d {
		t.Fatalf("time filter %q", a.hints.metricsRange)
	}
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	click(t, tt, "acme/web-app")
	if a.page != string(PagePRs) || a.prs.query != "acme/web-app#" || a.prs.filter != prFilterAll {
		t.Fatalf("navigation %s %q", a.page, a.prs.query)
	}
}

func TestGroupedSettingsAndLocalTheme(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	click(t, tt, a.T("nav.settings"))
	if !tt.HasText(a.T("overview.model")) || !tt.HasText(a.T("overview.post")) || !tt.HasText(a.T("set.search")) {
		t.Fatalf("settings missing core sections: %q", tt.Texts())
	}
	if tt.HasText(a.T("field.plan")) || tt.HasText(a.T("field.timeout")) || tt.HasText(a.T("field.globs")) {
		t.Fatalf("hidden review knobs still rendered in settings: %q", tt.Texts())
	}
	click(t, tt, a.T("set.search"))
	tt.Type(a.T("set.theme"))
	tt.Frame()
	if tt.HasText(a.T("set.defaultModel")) || !tt.HasText(a.T("set.dark")) {
		t.Fatalf("search did not isolate appearance controls: %q", tt.Texts())
	}
	a.jumpSettings("general")
	syncFrame(a, tt)
	tt.Frame()
	click(t, tt, a.T("set.dark"))
	if a.theme != 2 || a.cfg.dirty() || f.called("save config") {
		t.Fatal("theme did not remain local")
	}
}

func TestReviewerIntervalRejectsInvalidText(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	label := a.T("set.reviewerInterval")
	a.jumpSettings("review")
	syncFrame(a, tt)
	click(t, tt, a.T("set.search"))
	tt.Type(label)
	settleFrames(tt)
	row, ok := tt.Find(label)
	if !ok {
		t.Fatal("missing interval field")
	}
	// The caption and the input have the same accessible label.
	p := row.Center()
	p.X += 190
	tt.ClickAt(p)
	tt.Frame()
	if !tt.Focused(label) || !tt.TextInputState().Active {
		t.Fatalf("interval input not focused: row=%+v point=%+v state=%+v", row, p, tt.TextInputState())
	}
	for _, bad := range []string{"-1", "abc", "999999999999999999999999999"} {
		tt.Type(bad)
		tt.Frame()
		if tt.TextInputState().Text != "" || a.cfg.work.ReviewerTurns.Interval != 0 {
			t.Logf("input value: %q", tt.TextInputState().Text)
			t.Fatalf("invalid interval %q retained: %q", bad, tt.Texts())
		}
	}
	tt.Type("7")
	tt.Frame()
	if a.cfg.work.ReviewerTurns.Interval != 7 {
		t.Fatalf("valid edit failed: %q", tt.TextInputState().Text)
	}
	if f.called("save config") {
		t.Fatal("saved an unfinished interval")
	}
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	waitForApplied(t, a, tt)
	if a.cfg.base.ReviewerTurns.Interval != 7 || !f.called("save config") {
		t.Fatal("interval not saved")
	}
}

func TestSaveIndependentTurnLimits(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	a.cfg.work.SurveyTurns = store.TurnLimits{FirstReminder: 6, SecondReminder: 6, Max: 12}
	a.saveConfig()
	if a.cfg.saveErr != a.T("set.surveyInvalid") || f.called("save config") {
		t.Fatalf("accepted overlapping reminders: %s", a.cfg.saveErr)
	}
	a.cfg.work.SurveyTurns.SecondReminder = 9
	a.cfg.work.ReviewerTurns = store.ReviewerTurns{FirstReminder: 3, Interval: -1}
	a.saveConfig()
	if a.cfg.saveErr != a.T("set.reviewerInvalid") || f.called("save config") {
		t.Fatalf("accepted invalid reviewer schedule: %s", a.cfg.saveErr)
	}
	a.cfg.work.ReviewerTurns.Interval = 6
	wantReviewer := a.cfg.work.ReviewerTurns
	want := a.cfg.work.SurveyTurns
	a.saveConfig()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.cfg.dirty() || a.cfg.base.SurveyTurns != want || a.cfg.base.ReviewerTurns != wantReviewer || !f.called("save config") {
		t.Fatalf("survey settings not saved: %+v, %s", a.cfg.base.SurveyTurns, a.cfg.saveErr)
	}
}

func TestConfigSavePreviewAndStop(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	f.preview = api.WatchPreview{Login: "reviewer", RequiresConfirmation: true, InventoryVersion: "inv-1", UnknownCountsKnown: true}
	a := newTestApp(f)
	a.drain()
	a.cfg.work.Watch.AutoPost = true
	a.saveConfig()
	settle(t, a, func() bool { return !a.isBusy("config.preview") })
	if a.cfg.confirm == nil || f.called("save config") {
		t.Fatalf("unguarded save, err=%s", a.cfg.saveErr)
	}
	proposal := *a.cfg.confirm
	a.cfg.work.Effort = "high"
	a.commitConfig(proposal, false)
	if a.isBusy("config.save") {
		t.Fatal("approved stale edits")
	}
	a.cfg.work.Effort = ""
	a.commitConfig(proposal, false)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if !a.cfg.base.Watch.AutoPost || a.cfg.dirty() {
		t.Fatalf("save failed %q", a.cfg.saveErr)
	}
	a.cfg.work.Timeout = "30m"
	a.disablePosting()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if a.cfg.base.AnyAutoPostEnabled() || a.cfg.work.AnyAutoPostEnabled() || a.cfg.base.Timeout != "" || a.cfg.work.Timeout != "30m" || !a.cfg.dirty() {
		t.Fatal("stop either saved unrelated changes, lost edits or retained posting")
	}
}

func TestConfigConflictAndWriteErrors(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	a.cfg.work.Effort = "high"
	f.saveErr = errors.New("disk full")
	a.saveConfig()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if !a.cfg.dirty() || !strings.Contains(a.cfg.saveErr, "disk full") {
		t.Fatalf("lost edits after %q", a.cfg.saveErr)
	}
	f.config.Revision = "other"
	f.config.Config.Effort = "low"
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.drain()
	if a.cfg.remoteRev != "other" || a.cfg.work.Effort != "high" || a.configReady() {
		t.Fatal("conflicting config became writable")
	}
	a.cfg.discard()
	a.cfg.sync(a.snap)
	if a.cfg.work.Effort != "low" {
		t.Fatal("did not load new revision")
	}
}

func TestHiddenRefreshCoalescesWithoutLosingActions(t *testing.T) {
	f := sampleClient()
	a := NewApp(f)
	a.OpenNotification(nil)
	var got []int
	for j := range 40 {
		if j%10 == 0 {
			a.post(func() { got = append(got, j) })
		}
		if _, err := a.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.pending) > 8 {
		t.Fatalf("retained %d closures for a hidden window", len(a.pending))
	}
	a.drain()
	if !slices.Equal(got, []int{0, 10, 20, 30}) {
		t.Fatalf("actions reordered %v", got)
	}
}

func TestOnboardingAndCredentials(t *testing.T) {
	f := sampleClient()
	f.auth = api.GitHubAuthStatus{}
	f.config.Config.GitHub = store.GitHubConfig{}
	f.config.ActiveGitHubUser = ""
	f.config.Config.Model = ""
	f.config.Config.Providers = nil
	f.config.Config.Watch.Owners = nil
	f.providers = nil
	a, tt := newWindow(t, f)
	if !tt.HasText(a.T("setup.welcome")) {
		t.Fatal(tt.Texts())
	}
	click(t, tt, a.T("gh.token"))
	check := "placeholder-for-ui-test"
	a.settings.github.token = check
	syncFrame(a, tt)
	if strings.Contains(strings.Join(tt.Texts(), " "), check) {
		t.Fatal("unmasked token in account dialog")
	}
	click(t, tt, a.T("common.cancel"))
	if a.settings.github.token != "" || f.called("token login") {
		t.Fatal("token retained after cancellation")
	}
	click(t, tt, a.T("setup.later"))
	if a.setupNeeded() || !a.setup.hidden || a.setupReminder().text == "" {
		t.Fatal("skip or reminder state lost")
	}
}

func TestNoServiceWritesDuringNavigation(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	for _, lang := range []string{"en", "ja", "zh"} {
		a.mu.Lock()
		a.lang = lang
		a.mu.Unlock()
		a.bump()
		for _, dark := range []bool{true, false} {
			tt.SetDark(dark)
			tt.Resize(800, 560)
			for _, page := range []Page{PagePRs, PageAssistant, PageRepos, PageUsage, PageSettings} {
				a.navigate(page)
				syncFrame(a, tt)
				if a.cfg.dirty() {
					t.Fatalf("navigation changed settings on %s", page)
				}
				if !tt.HasText(a.T("nav.repos")) {
					t.Fatalf("missing localized sidebar in %s", lang)
				}
			}
		}
	}
	a.stopAssistantStream()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 0 {
		t.Fatalf("unexpected service actions on render: %q", f.calls)
	}
}

func TestDraftClassificationIsolation(t *testing.T) {
	f := sampleClient()
	d := f.drafts[0]
	d.HeadSHA = "old"
	d.HasPublishIntent = true
	d.PublishIntentID = "intent"
	extra := store.DraftSummary{Owner: "o", Repo: "r", Number: 4, ID: "old-open", Status: store.DraftOpen, HeadSHA: "x"}
	rows := classifyPRs(f.prs, []store.DraftSummary{d, extra})
	at := slices.IndexFunc(rows, func(it PRItem) bool { return it.Key == "example/chat#7" })
	if rows[at].Attention != attnReconcile {
		t.Fatal("lost older receipt")
	}
	if !slices.ContainsFunc(rows, func(it PRItem) bool { return it.Key == "o/r#4" && it.Attention == attnDraft }) {
		t.Fatal("lost orphan draft")
	}
	d.HasPublishIntent = false
	if api.ReviewDraft(f.prs[2], []store.DraftSummary{d}) != nil {
		t.Fatal("old draft available for new head")
	}
}

func TestPreferencesKeepUnrelatedOptions(t *testing.T) {
	name := filepath.Join(t.TempDir(), "tray.json")
	want := Prefs{Theme: "dark", Language: "ja", Setup: SetupProgress{Hidden: true}}
	if err := SavePrefs(name, want); err != nil {
		t.Fatal(err)
	}
	a := NewApp(sampleClient())
	a.BindPrefsFile(name)
	a.SetNotificationsEnabled(true)
	got, err := LoadPrefs(name)
	if err != nil || got.Notifications == nil || !*got.Notifications {
		t.Fatal("notifications not saved", err)
	}
	got.Notifications = nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("preferences changed %+v", got)
	}
}

func TestStableReviewReferences(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	list := []engine.PRView{f.prs[1]}
	list[0].Head = "next"
	if len(failedIDs(classifyPRs(list, nil))) > 0 {
		t.Fatal("old failure included after a push")
	}
	if prID(state.NewPRKey("O", "R", 123)) != "o/r#123" {
		t.Fatal("noncanonical key")
	}
}
