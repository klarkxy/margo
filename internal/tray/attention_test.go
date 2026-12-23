package tray

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestAttentionItemsPrecedenceAndOrdering(t *testing.T) {
	combined := PRItem{Repo: "b/r", Number: 4, Badge: BadgeError, HasDraft: true, PendingDrafts: []store.DraftSummary{{ID: "pending"}}}
	failedHigh := PRItem{Repo: "a/r", Number: 3, Badge: BadgeError}
	failedLow := PRItem{Repo: "a/r", Number: 2, Badge: BadgeError}
	publish := PRItem{Repo: "a/r", Number: 1, Badge: BadgePending, HasDraft: true, PendingDrafts: []store.DraftSummary{{ID: "publish"}}}
	draftItem := PRItem{Repo: "z/r", Number: 9, Badge: BadgePending, HasDraft: true}
	groups := []RepoGroup{{Repo: "z/r", Items: []PRItem{draftItem, combined, publish, failedLow, failedHigh}}}
	access := []gh.RepoAccess{
		{Repo: "quiet/r", ReadPulls: gh.AccessAvailable, WriteReview: gh.AccessAvailable},
		{Repo: "x/r", ReadPulls: gh.AccessNoAccess, WriteReview: gh.AccessAvailable, Blocked: true},
	}

	got := attentionItems(groups, access)
	type gotKey struct {
		kind   AttentionKind
		repo   string
		number int
	}
	want := []gotKey{
		{AttentionPublish, "a/r", 1},
		{AttentionPublish, "b/r", 4},
		{AttentionDraft, "z/r", 9},
		{AttentionFailed, "a/r", 3},
		{AttentionFailed, "a/r", 2},
		{AttentionAccess, "x/r", 0},
	}
	if len(got) != len(want) {
		t.Fatalf("attention items = %#v, want %d entries", got, len(want))
	}
	for i, wantKey := range want {
		if got[i].Kind != wantKey.kind || got[i].Repo != wantKey.repo || got[i].Number != wantKey.number {
			t.Fatalf("attention[%d] = %s %s#%d, want %s %s#%d", i, got[i].Kind, got[i].Repo, got[i].Number, wantKey.kind, wantKey.repo, wantKey.number)
		}
	}
	seen := 0
	for _, attention := range got {
		if attention.Repo == "b/r" && attention.Number == 4 {
			seen++
			if attention.Kind != AttentionPublish || !slices.Equal(attention.Secondary, []AttentionKind{AttentionDraft, AttentionFailed}) {
				t.Fatalf("PR = %s with secondary %v, want publishing then draft and failed", attention.Kind, attention.Secondary)
			}
		}
	}
	if seen != 1 {
		t.Fatalf("error+draft PR appears %d times, want once", seen)
	}
	for _, attention := range got {
		if attention.Repo == "quiet/r" {
			t.Fatalf("non-actionable access entry appeared: %#v", attention)
		}
	}
}

func TestNavWorkbenchBadgeEqualsAttentionCount(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	groups := []RepoGroup{{Repo: "o/r", Items: []PRItem{
		{Repo: "o/r", Number: 7, Badge: BadgeError},
		{Repo: "o/r", Number: 8, Badge: BadgePending, HasDraft: true},
		{Repo: "o/r", Number: 9, Badge: BadgeRunning},
	}}}
	tt := ui.NewTester(func(c *ui.Context) { m.primaryNav(c, groups, nil, 0, 44) }, 800, 90)
	if got := exactTextCount(tt.Texts(), "2"); got != 1 {
		t.Fatalf("attention count 2 appears %d times: %q", got, tt.Texts())
	}

	runningOnly := []RepoGroup{{Repo: "o/r", Items: []PRItem{{Repo: "o/r", Number: 9, Badge: BadgeRunning}}}}
	tt = ui.NewTester(func(c *ui.Context) { m.primaryNav(c, runningOnly, nil, 0, 44) }, 800, 90)
	for _, text := range tt.Texts() {
		if text == "1" || text == "2" {
			t.Fatalf("running work contributes to the attention badge: %q", tt.Texts())
		}
	}
}

func attentionInboxFixture() []Attention {
	failedAttempt := testAttempt("err-1", "o/r", 7, state.OutcomeFailed)
	failedAttempt.ErrorClass = policy.ErrClassGitHubTransient
	failedView := testPRView("o/r", 7)
	failedView.Last = &failedAttempt
	return []Attention{
		{Kind: AttentionFailed, Repo: "o/r", Number: 7, Item: PRItem{Repo: "o/r", Number: 7, Title: "Broken PR", Badge: BadgeError, View: failedView}},
		{Kind: AttentionPublish, Repo: "o/r", Number: 8, Item: PRItem{Repo: "o/r", Number: 8, Title: "Published PR", Badge: BadgePending, PendingDrafts: []store.DraftSummary{{ID: "publish"}}}},
		{Kind: AttentionDraft, Repo: "o/r", Number: 9, Item: PRItem{Repo: "o/r", Number: 9, Title: "Draft PR", Badge: BadgePending, HasDraft: true, Summary: store.DraftSummary{ID: "draft", PostableCount: 2}}},
		{Kind: AttentionAccess, Repo: "private/r", Access: gh.RepoAccess{Repo: "private/r", Reviewer: "reviewer", ReadPulls: gh.AccessAvailable, WriteReview: gh.AccessPending, Blocked: true}},
	}
}

func TestWorkbenchSidebarDefaultsToAttentionInbox(t *testing.T) {
	d := draft("draft-1")
	d.Number = 8
	f := &fakeClient{
		status: api.Status{Language: "en"},
		prs:    []engine.PRView{errorPRView("o/r", 7, "err-1")},
		drafts: []store.Draft{d},
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.WBMode() != wbModeInbox {
		t.Fatalf("default workbench mode = %d, want inbox", m.WBMode())
	}
	tt := ui.NewTester(m.View, 1180, 760)
	for _, text := range []string{fmt.Sprintf(m.Text("wbModeInbox"), 2), m.Text("wbModePRs"), m.Text("navRuns"), m.Text("attnFailed"), m.Text("attnDraft")} {
		if !tt.HasText(text) {
			t.Fatalf("default inbox missing %q: %q", text, tt.Texts())
		}
	}
}

func TestTooltipUsesSingleAttentionCount(t *testing.T) {
	errorView := errorPRView("o/r", 7, "err-1")
	queuedView := testPRView("o/r", 10)
	queuedView.Action = policy.ActionRun
	d := draft("draft-1")
	d.Number = 8
	access := gh.RepoAccess{Repo: "private/r", ReadPulls: gh.AccessNoAccess, WriteReview: gh.AccessAvailable, Blocked: true}
	f := &fakeClient{
		status:   api.Status{Language: "en", RepoAccess: []gh.RepoAccess{access}},
		prs:      []engine.PRView{errorView, queuedView},
		attempts: []engine.AttemptView{testRunningAttempt("run", "o/r", 9)},
		drafts:   []store.Draft{d},
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "Margo: 1 running, 1 queued, 3 need attention"
	if !strings.Contains(m.Tooltip(), want) {
		t.Fatalf("tooltip %q missing %q", m.Tooltip(), want)
	}

	accessOnly := NewModel(&fakeClient{status: api.Status{Language: "en", RepoAccess: []gh.RepoAccess{access}}})
	if _, err := accessOnly.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := accessOnly.TrayState(); got != StatePending {
		t.Fatalf("actionable repo access TrayState = %v, want StatePending", got)
	}
	quietOnly := NewModel(&fakeClient{status: api.Status{Language: "en", RepoAccess: []gh.RepoAccess{{Repo: "ok/r", ReadPulls: gh.AccessAvailable, WriteReview: gh.AccessUndetermined}}}})
	if _, err := quietOnly.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := quietOnly.TrayState(); got != StateIdle {
		t.Fatalf("non-actionable repo access TrayState = %v, want StateIdle", got)
	}
}

func TestSidebarInboxRendersGroupsLinesAndEmptyState(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	tt := ui.NewTester(func(c *ui.Context) { m.sidebarInbox(c, attentionInboxFixture(), nil, nil) }, 420, 700)
	for _, key := range []string{"attnFailed", "attnPublish", "attnDraft", "attnAccess", "attnPublishLine"} {
		if !tt.HasText(m.Text(key)) {
			t.Fatalf("inbox missing %s (%q): %q", key, m.Text(key), tt.Texts())
		}
	}
	if !tt.HasText(fmt.Sprintf(m.Text("attnDraftLine"), 2)) || !tt.HasText(repoAccessHeading(attentionInboxFixture()[3].Access)) {
		t.Fatalf("inbox missing kind-specific lines: %q", tt.Texts())
	}
	zeroFindings := attentionInboxFixture()[2]
	zeroFindings.Item.Summary.PostableCount = 0
	if got := m.attentionLine(zeroFindings); got != m.Text("attnDraftNone") {
		t.Fatalf("zero-finding draft line = %q, want %q", got, m.Text("attnDraftNone"))
	}
	manualDraft := attentionInboxFixture()[2]
	manualDraft.Item.DraftOrigin = draftOriginManual
	wantManual := m.Text("draftOriginManual") + " · " + fmt.Sprintf(m.Text("attnDraftLine"), 2)
	if got := m.attentionLine(manualDraft); got != wantManual {
		t.Fatalf("manual draft line = %q, want %q", got, wantManual)
	}

	empty := ui.NewTester(func(c *ui.Context) { m.sidebarInbox(c, nil, nil, nil) }, 420, 240)
	if !empty.HasText(m.Text("inboxEmpty")) {
		t.Fatalf("empty inbox missing message: %q", empty.Texts())
	}
}

func TestInboxOmitsActiveStrip(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	queued := testPRView("o/r", 8)
	queued.Action = policy.ActionRun
	tt := ui.NewTester(func(c *ui.Context) { m.sidebarInbox(c, nil, []engine.PRView{queued}, nil) }, 420, 240)
	if tt.HasText(fmt.Sprintf(m.Text("inboxActive"), 0, 1)) {
		t.Fatalf("inbox still renders the removed active strip: %q", tt.Texts())
	}
}

func TestAttentionCardsSelectPRsAndOpenRepoSettings(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	prAttention := attentionInboxFixture()[2]
	tt := ui.NewTester(func(c *ui.Context) { m.attentionCard(c, prAttention, false) }, 420, 130)
	rect, ok := tt.Find("o/r#9")
	if !ok {
		t.Fatalf("PR attention card missing ref: %q", tt.Texts())
	}
	tt.ClickAt(rect.X+rect.W/2, rect.Y+rect.H/2)
	if repo, number := m.Selection(); repo != "o/r" || number != 9 {
		t.Fatalf("PR attention click selected %s#%d", repo, number)
	}

	accessAttention := attentionInboxFixture()[3]
	tt = ui.NewTester(func(c *ui.Context) { m.attentionCard(c, accessAttention, false) }, 420, 130)
	rect, ok = tt.Find(repoAccessHeading(accessAttention.Access))
	if !ok {
		t.Fatalf("access attention card missing heading: %q", tt.Texts())
	}
	tt.ClickAt(rect.X+rect.W/2, rect.Y+rect.H/2)
	if m.ActivePage() != PageRepos {
		t.Fatalf("access attention opened page %d, want repos", m.ActivePage())
	}
}

func TestRetryAllMovedFromTopBarToFailedGroupHeader(t *testing.T) {
	view := errorPRView("o/r", 7, "err-1")
	f := &fakeClient{status: api.Status{Language: "en"}, prs: []engine.PRView{view}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	header := ui.NewTester(func(c *ui.Context) { m.attentionGroupHeader(c, AttentionFailed, canRetryPR(view), 1) }, 420, 60)
	if _, ok := header.AccessByRole(ui.RoleButton, m.Text("retryAll")); !ok {
		t.Fatalf("failed group header does not offer retryAll: %q", header.Texts())
	}
	top := ui.NewTester(func(c *ui.Context) { m.topBar(c, api.Status{Language: "en"}, true, "", nil, 0) }, 900, 80)
	if top.HasText(m.Text("retryAll")) {
		t.Fatalf("top bar still offers retryAll: %q", top.Texts())
	}
}

func TestAttentionOrdersSameActionByRecency(t *testing.T) {
	now := time.Now()
	items := attentionItems([]RepoGroup{{Items: []PRItem{
		{Repo: "a/r", Number: 99, HasDraft: true, Summary: store.DraftSummary{CreatedAt: now.Add(-time.Hour)}},
		{Repo: "z/r", Number: 1, HasDraft: true, Summary: store.DraftSummary{CreatedAt: now}},
	}}}, nil)
	if len(items) != 2 || items[0].Repo != "z/r" {
		t.Fatalf("latest draft review did not come first: %+v", items)
	}
}

func TestWorkbenchAggregatesAttentionKindsWithoutInlineActions(t *testing.T) {
	pending, open := draft("pending-draft"), draft("open-draft")
	pending.HeadSHA, open.HeadSHA = "previous-head", "head"
	pending.PublishIntent = &store.PublishIntent{ID: "receipt-to-check"}
	view := errorPRView("o/r", 7, "recent-failure")
	view.Last.ErrorClass = policy.ErrClassProviderRejected
	f := &fakeClient{
		status: api.Status{Language: "en"},
		prs:    []engine.PRView{view},
		drafts: []store.Draft{pending, open},
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, attempts, prs, drafts, _, _, _ := m.refreshSnapshot()
	got := attentionItems(m.groupsFor(attempts, prs, drafts), status.RepoAccess)
	if len(got) != 1 || got[0].Kind != AttentionPublish ||
		!slices.Equal(got[0].Secondary, []AttentionKind{AttentionDraft, AttentionFailed}) {
		t.Fatalf("expected one PR with three attention kinds: %+v", got)
	}

	tt := ui.NewTester(func(c *ui.Context) { m.attentionCard(c, got[0], false) }, 520, 150)
	for _, key := range []string{"attnDoPublish", "attnDoDraft", "attnDoFailure"} {
		if tt.HasText(m.Text(key)) {
			t.Fatalf("attention row still renders removed inline action %s: %q", key, tt.Texts())
		}
	}
	for _, key := range []string{"attnDraft", "attnFailed"} {
		if !tt.HasText(m.Text(key)) {
			t.Fatalf("attention row missing kind badge %s (%q): %q", key, m.Text(key), tt.Texts())
		}
	}
	rect, ok := tt.Find("o/r#7")
	if !ok {
		t.Fatalf("attention row missing PR ref: %q", tt.Texts())
	}
	tt.ClickAt(rect.X+rect.W/2, rect.Y+rect.H/2)
	if repo, number := m.Selection(); repo != "o/r" || number != 7 {
		t.Fatalf("attention click selected %s#%d", repo, number)
	}
	if opened, id, _, _ := m.ConfirmState(); opened || id != "" {
		t.Fatalf("attention click opened publish confirmation %q", id)
	}
	f.mu.Lock()
	postCalls, reconciling := f.postCalls, len(f.reconciled)
	f.mu.Unlock()
	if postCalls != 0 || reconciling != 0 {
		t.Fatalf("attention click wrote a review: post=%d reconcile=%d", postCalls, reconciling)
	}
}

func TestWorkbenchRetryAllOnlyPreviewsRetryableReviewFailures(t *testing.T) {
	for _, retryable := range []bool{false, true} {
		t.Run(fmt.Sprintf("retryable=%t", retryable), func(t *testing.T) {
			ctx := context.Background()
			uncertain := draft("uncertain-publish")
			uncertain.HeadSHA = "head"
			uncertain.PublishIntent = &store.PublishIntent{ID: "uncertain-intent"}
			unsent := draft("unsent-publish")
			unsent.Number, unsent.HeadSHA = 8, "head"
			forReview := draft("new-review")
			forReview.Number, forReview.HeadSHA = 9, "head"
			failedPublish := func(d store.Draft) engine.PRView {
				pr := testPRView("o/r", d.Number)
				a := testAttempt(d.ID, "o/r", d.Number, state.OutcomeSucceeded)
				a.DraftID = d.ID
				a.Publish = &state.Publication{Status: "failed"}
				pr.Last = &a
				return pr
			}
			refused := errorPRView("o/r", 9, "refused")
			refused.Last.ErrorClass = policy.ErrClassRefused
			f := &fakeClient{
				status: api.Status{Language: "en", RepoAccess: []gh.RepoAccess{
					{Repo: "access/r", ReadPulls: gh.AccessNoAccess, Blocked: true},
				}},
				prs:    []engine.PRView{failedPublish(uncertain), failedPublish(unsent), refused},
				drafts: []store.Draft{uncertain, unsent, forReview},
			}
			params := state.ReviewParams{Model: "provider/original", Effort: "high", Intensity: "heavy", Fresh: true}
			if retryable {
				d := draft("draft-with-retryable-error")
				d.Number, d.HeadSHA = 10, "head"
				transient := errorPRView("o/r", 10, "transient")
				transient.Last.ErrorClass = policy.ErrClassProviderTransient
				transient.Last.Params = &params
				f.prs = append(f.prs, transient)
				f.drafts = append(f.drafts, d)
			}
			m := NewModel(f)
			if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			tt := ui.NewTester(m.View, 1180, 1500)
			texts := tt.Texts()
			if !tt.HasText(m.Text("attnAccess")) {
				t.Fatalf("missing access attention: %q", texts)
			}
			for _, pr := range f.prs[:3] {
				if canRetryAttempt(*pr.Last, pr) {
					t.Fatalf("single-attempt retry offered for %s", pr.Key.String())
				}
				if err := m.Retry(ctx, pr.Key.FullName(), pr.Key.Number, pr.Last.ID); err == nil {
					t.Fatalf("single-attempt retry accepted for %s", pr.Key.String())
				}
			}
			if len(f.reviewRequests) != 0 {
				t.Fatalf("single-attempt retry reran non-retryable failures: %+v", f.reviewRequests)
			}
			retry, hasRetry := tt.Find(m.Text("retryAll"))
			if hasRetry != retryable {
				t.Fatalf("Retry All visible=%v, want %v: %q", hasRetry, retryable, texts)
			}
			if !retryable {
				if err := m.RetryAll(ctx); err != nil {
					t.Fatal(err)
				}
				if len(f.reviewRequests) != 0 {
					t.Fatalf("Retry All reran reviews for non-retryable failures: %+v", f.reviewRequests)
				}
				return
			}
			retryAt := slices.Index(texts, m.Text("retryAll"))
			accessAt := slices.Index(texts, "access/r")
			if retryAt < 0 || accessAt <= retryAt {
				t.Fatalf("expected Retry All before Repository access issues: %q", texts)
			}
			tt.ClickAt(retry.X+retry.W/2, retry.Y+retry.H/2)
			waitPhaseB(t, func() bool { return m.batchSnapshot().Preview.ID != "" })
			assertRetryAllPreview(t, m, f, "transient")
			if !params.Fresh {
				t.Fatal("Retry All mutated the prior attempt")
			}
		})
	}
}

func TestInboxFilterAndReconcileAll(t *testing.T) {
	ctx := context.Background()
	pending := draft("pending-open")
	pending.Number, pending.HeadSHA = 7, "head"
	pending.PublishIntent = &store.PublishIntent{ID: "intent-open"}

	closedPending := draft("pending-closed")
	closedPending.Number, closedPending.HeadSHA = 8, "head"
	closedPending.PublishIntent = &store.PublishIntent{ID: "intent-closed"}

	openDraft := draft("draft-open")
	openDraft.Number, openDraft.HeadSHA = 9, "head"

	openPR := testPRView("o/r", 7)
	closedPR := testPRView("o/r", 8)
	closedPR.State = "closed"
	closedPR.Action, closedPR.Reason = policy.ActionIdle, policy.ReasonClosed
	draftPR := testPRView("o/r", 9)
	failedPR := errorPRView("o/r", 10, "legacy-fail")
	failedPR.Last.ErrorClass = policy.ErrClassProviderRejected
	failedPR.Current = &engine.RunStatus{State: "failed", Latest: failedPR.Last, LastFailure: failedPR.Last}

	f := &fakeClient{
		status: api.Status{Language: "en"},
		prs:    []engine.PRView{openPR, closedPR, draftPR, failedPR},
		drafts: []store.Draft{pending, closedPending, openDraft},
		postResult: &runner.PostResult{
			ReviewID: 909,
			HTMLURL:  "https://github.com/o/r/pull/7#pullrequestreview-909",
			Warnings: []string{"reconciled warning"},
		},
		postErr: errors.New("publish conflict"),
	}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if !canRetryPR(failedPR) || queueLatest(failedPR) == nil {
		t.Fatal("legacy failed PR with Current.State=failed should be retryable in inbox and run queue")
	}

	tt := ui.NewTester(m.View, 1180, 900)
	failedChip := fmt.Sprintf(m.Text("inboxFilterFailed"), 1)
	if !tt.HasText(failedChip) || !tt.HasText(m.Text("reconcileAll")) {
		t.Fatalf("missing inbox filter chip or reconcileAll: %q", tt.Texts())
	}
	if err := tt.Click(failedChip); err != nil {
		t.Fatalf("click failed filter chip: %v", err)
	}
	tt.Frame()
	if m.inboxKindFilter != AttentionFailed {
		t.Fatalf("inboxKindFilter = %q, want %q", m.inboxKindFilter, AttentionFailed)
	}
	if !tt.HasText(m.Text("batchRetry")) || tt.HasText(m.Text("reconcileAll")) {
		t.Fatalf("failed filter did not isolate batchRetry: %q", tt.Texts())
	}

	if err := tt.Click(m.Text("inboxFilterAll")); err != nil {
		t.Fatalf("click all filter chip: %v", err)
	}
	tt.Frame()
	if err := tt.Click(m.Text("reconcileAll")); err != nil {
		t.Fatalf("click reconcileAll: %v", err)
	}
	waitPhaseB(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.reconciled) >= 2
	})
	f.mu.Lock()
	reconciled := slices.Clone(f.reconciled)
	posts := f.postCalls
	f.mu.Unlock()
	if posts != 0 || !slices.Equal(reconciled, []string{"pending-open", "intent-open"}) {
		t.Fatalf("ReconcileAll reconciled=%v posts=%d, want [pending-open intent-open] and 0 posts", reconciled, posts)
	}
	if warnings := m.WarningsForPR("o/r", 7); !slices.Equal(warnings, []string{"reconciled warning"}) {
		t.Fatalf("ReconcileAll lost warnings: %v", warnings)
	}
	if id, fb := m.recentPublishFeedback("o/r", 7); id != "pending-open" || fb.ReviewID != 909 {
		t.Fatalf("ReconcileAll lost receipt: draft=%q fb=%+v", id, fb)
	}
	m.mu.Lock()
	actionErr := m.actionErr
	m.mu.Unlock()
	if actionErr != nil {
		t.Fatalf("ReconcileAll with receipt reported error: %v", actionErr)
	}
}
