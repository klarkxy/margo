package tray

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestClosedPRSuppressesErrorBadgeRetryAllAndRerunButton(t *testing.T) {
	for _, status := range []string{store.DraftOpen, store.DraftPosted} {
		t.Run(status, func(t *testing.T) { checkClosedPRReceipt(t, status) })
	}
}

func checkClosedPRReceipt(t *testing.T, status string) {
	closedRefused := testAttempt("err-221", "klarkxy/ds-dot", 221, state.OutcomeFailed)
	closedRefused.ErrorClass = policy.ErrClassRefused
	closedRefused.Error = "refused: PR klarkxy/ds-dot#221 is closed; only open PRs can be reviewed"
	closedRefused.FinishedAt = time.Now().Add(-2 * time.Minute)

	closedView := testPRView("klarkxy/ds-dot", 221)
	closedView.State = "closed"
	closedView.Eligible = false
	closedView.Reason = policy.ReasonClosed
	closedView.Last = &closedRefused

	rejectedOnMerged := testAttempt("err-104", "klarkxy/dsh-plugins", 104, state.OutcomeFailed)
	rejectedOnMerged.ErrorClass = policy.ErrClassProviderRejected
	rejectedOnMerged.Error = "HTTP 401 unauthorized"
	rejectedOnMerged.FinishedAt = time.Now().Add(-5 * time.Minute)

	mergedView := testPRView("klarkxy/dsh-plugins", 104)
	mergedView.State = "closed"
	mergedView.Eligible = false
	mergedView.Reason = policy.ReasonClosed
	mergedView.Last = &rejectedOnMerged

	reconcileDraft := store.Draft{
		ID:      "d-101",
		Owner:   "klarkxy",
		Repo:    "dsh-plugins",
		Number:  101,
		HeadSHA: "1fc437f",
		Status:  status,
		Title:   "feat(dsh-tool-graph): show tool call graph",
		PublishIntent: &store.PublishIntent{
			ID: "intent-101",
		},
	}
	if status == store.DraftPosted {
		reconcileDraft.Posted = &store.PostRecord{PublishID: reconcileDraft.PublishIntent.ID, ReviewID: 10101}
	}
	reconcileView := testPRView("klarkxy/dsh-plugins", 101)
	reconcileView.State = "closed"
	reconcileView.Head = "1fc437f"
	reconcileView.Eligible = false
	reconcileView.Reason = policy.ReasonClosed
	attempt := testAttempt("review", reconcileView.Key.FullName(), reconcileView.Key.Number, state.OutcomeSucceeded)
	attempt.DraftID = reconcileDraft.ID
	attempt.Publish = &state.Publication{Status: "failed", Error: "EOF"}
	reconcileView.Last = &attempt

	f := &fakeClient{
		status:   api.Status{Language: "zh"},
		prs:      []engine.PRView{closedView, mergedView, reconcileView},
		attempts: []engine.AttemptView{closedRefused, rejectedOnMerged, attempt},
		drafts:   []store.Draft{reconcileDraft},
	}
	m := NewModel(f)
	ctx := context.Background()
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	if got := m.TrayState(); got != StateIdle {
		t.Fatalf("TrayState() = %v, closed PR receipts should not light the tray", got)
	}
	for _, view := range f.prs {
		if canRetryPR(view) {
			t.Fatalf("canRetryPR(%s) = true for closed PR, want false", view.Key.String())
		}
	}

	groups := m.Groups()
	if len(groups) != 1 || len(groups[0].Items) != 1 || groups[0].Items[0].Number != 101 {
		t.Fatalf("Groups() = %+v, want only klarkxy/dsh-plugins#101 awaiting publish reconciliation", groups)
	}
	item101 := groups[0].Items[0]
	if item101.Badge != BadgePending {
		t.Fatalf("item101.Badge = %q, want %q", item101.Badge, BadgePending)
	}

	attn := attentionItems(groups, nil)
	if len(attn) != 0 || !strings.Contains(m.Tooltip(), fmt.Sprintf(m.Text("tipCounts"), 0, 0, 0)) {
		t.Fatalf("closed PR left in attention: %+v, tooltip %q", attn, m.Tooltip())
	}

	m.setup.escaped = true // existing installation, not first-run onboarding
	inbox := ui.NewTester(m.View, 1180, 760)
	if !inbox.HasText(fmt.Sprintf(m.Text("wbModeInbox"), 0)) || !inbox.HasText(m.Text("inboxEmpty")) || inbox.HasText(reconcileDraft.ID) {
		t.Fatalf("closed receipt leaked into the inbox: %q", inbox.Texts())
	}
	m.SetWBMode(wbModePRs)
	m.filterTab = pendingPRFilter
	all := ui.NewTester(m.View, 1180, 760)
	if !all.HasText(reconcileDraft.ID) || !all.HasText(m.Text("reconciliationPending")) || !all.HasText(m.Text("reason_closed")) {
		t.Fatalf("closed receipt missing from All PRs: %q", all.Texts())
	}
	if _, ok := all.AccessByRole(ui.RoleButton, m.Text("reconcileDraft")); !ok {
		t.Fatalf("All PRs missing the reconciliation action: %q", all.Texts())
	}
	if len(item101.Attempts) != 1 || item101.Attempts[0].ID != attempt.ID {
		t.Fatalf("lost review history: %+v", item101.Attempts)
	}
	if len(item101.PendingDrafts) != 1 || item101.PendingDrafts[0].PublishIntentID != reconcileDraft.PublishIntent.ID {
		t.Fatalf("lost original receipt: %+v", item101.PendingDrafts)
	}

	receipt := item101.PendingDrafts[0]
	if err := m.preparePublish(ctx, receipt.ID, receipt.PublishIntentID); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmPublish(ctx, m.publishState()); err != nil {
		t.Fatal(err)
	}
	if f.postCalls != 0 || len(f.reconciled) != 2 || f.reconciled[0] != receipt.ID || f.reconciled[1] != receipt.PublishIntentID {
		t.Fatalf("expected only the original receipt lookup, got posts=%d reconciliation=%v", f.postCalls, f.reconciled)
	}

	if err := m.RetryAll(ctx); err != nil {
		t.Fatalf("RetryAll() error = %v", err)
	}
	if len(f.reviewRequests) != 0 {
		t.Fatalf("RetryAll() requested reviews for closed PRs: %+v", f.reviewRequests)
	}

	hero := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item101) }, 900, 360)
	if !hero.HasText(m.Text("reason_closed")) {
		t.Fatalf("closed PR hero did not show reason_closed: %q", hero.Texts())
	}
	for _, forbidden := range []string{m.Text("rerun"), m.Text("retry"), m.Text("manualTrigger")} {
		if _, ok := hero.AccessByRole(ui.RoleButton, forbidden); ok {
			t.Fatalf("closed PR hero rendered forbidden button %q: %q", forbidden, hero.Texts())
		}
	}
}

func TestRefusedErrorExplanationDoesNotBlameModelSafetyOrSuggestModelSwitch(t *testing.T) {
	ex, ok := errorExplanations[policy.ErrClassRefused]
	if !ok {
		t.Fatal("missing ErrClassRefused explanation")
	}
	if ex.primary != suggestNone || ex.secondary != suggestNone {
		t.Fatalf("ErrClassRefused suggestions = (%q, %q), want (suggestNone, suggestNone)", ex.primary, ex.secondary)
	}
	m := &Model{status: api.Status{Language: "zh"}}
	view := testPRView("o/r", 9)
	failed := testAttempt("err-refused", "o/r", 9, state.OutcomeFailed)
	failed.ErrorClass = policy.ErrClassRefused
	failed.Error = "refused: locked conversation"
	view.Last = &failed
	item := PRItem{Repo: "o/r", Number: 9, View: view, Badge: BadgeError}

	hero := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 900, 360)
	if hero.HasText("模型拒绝审查这段内容，可以换个模型再试。") {
		t.Fatalf("hero still blames model content refusal: %q", hero.Texts())
	}
	if _, ok := hero.AccessByRole(ui.RoleButton, m.Text("suggestModel")); ok {
		t.Fatalf("ErrClassRefused should not offer suggestModel button: %q", hero.Texts())
	}
	if _, ok := hero.AccessByRole(ui.RoleButton, m.Text("retry")); ok {
		t.Fatalf("ErrClassRefused should not offer retry button: %q", hero.Texts())
	}
}

func TestClosedReceiptReturnsToInboxWhenClosureNoLongerApplies(t *testing.T) {
	d := draft("old-receipt")
	d.CreatedAt = time.Now().AddDate(-1, 0, 0)
	d.PublishIntent = &store.PublishIntent{ID: "verify-only"}
	d.Owner, d.Repo = "O", "R"
	view := testPRView("o/r", 7)
	view.State, view.Reason = "closed", policy.ReasonClosed
	f := &fakeClient{drafts: []store.Draft{d}}
	m := NewModel(f)
	check := func(label string, views []engine.PRView, count int, want State) {
		t.Helper()
		f.prs = views
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := attentionItems(m.Groups(), nil); len(got) != count || m.TrayState() != want {
			t.Fatalf("%s: attention=%+v, tray=%v, want %d/%v", label, got, m.TrayState(), count, want)
		}
	}
	check("closed", []engine.PRView{view}, 0, StateIdle)
	check("missing observation", nil, 1, StatePending)
	view.State = ""
	check("reason alone", []engine.PRView{view}, 1, StatePending)
	view.State = "closed"
	view.Request = &state.Request{Via: "tray"}
	check("manual request", []engine.PRView{view}, 1, StatePending)
	view.Request = nil
	running := testRunningAttempt("run", "o/r", 7)
	view.Running = &running
	check("running", []engine.PRView{view}, 1, StatePending)
	view.Running = nil
	view.Publishing = true
	check("publishing", []engine.PRView{view}, 0, StateBusy)
	check("reopened", []engine.PRView{testPRView("o/r", 7)}, 1, StatePending)

	live := draft("new-draft")
	live.Number = 8
	f.drafts = append(f.drafts, live)
	view.Publishing = false
	check("unrelated open draft", []engine.PRView{view}, 1, StatePending)
	if got := attentionItems(m.Groups(), nil)[0]; got.Kind != AttentionDraft || got.Number != live.Number {
		t.Fatalf("expected only the live draft, got %+v", got)
	}
}
