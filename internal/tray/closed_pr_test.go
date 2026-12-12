package tray

import (
	"context"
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
		Status:  store.DraftOpen,
		Title:   "feat(dsh-tool-graph): show tool call graph",
		PublishIntent: &store.PublishIntent{
			ID: "intent-101",
		},
	}
	reconcileView := testPRView("klarkxy/dsh-plugins", 101)
	reconcileView.State = "closed"
	reconcileView.Head = "1fc437f"
	reconcileView.Eligible = false
	reconcileView.Reason = policy.ReasonClosed

	f := &fakeClient{
		status:   api.Status{Language: "zh"},
		prs:      []engine.PRView{closedView, mergedView, reconcileView},
		attempts: []engine.AttemptView{closedRefused, rejectedOnMerged},
		drafts:   []store.Draft{reconcileDraft},
	}
	m := NewModel(f)
	ctx := context.Background()
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	if got := m.TrayState(); got != StatePending {
		t.Fatalf("TrayState() = %v, want StatePending (only reconcile draft #101 actionable, zero error PRs)", got)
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
	if len(attn) != 1 || attn[0].Kind != AttentionPublish || attn[0].Number != 101 {
		t.Fatalf("attentionItems = %+v, want single AttentionPublish for #101", attn)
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
	for _, forbidden := range []string{m.Text("rerun"), m.Text("retry"), m.Text("manualTrigger") + " ->"} {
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
