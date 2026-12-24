package tray

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func uiInboxMixedModel(t *testing.T) (*Model, *fakeClient, []Attention) {
	t.Helper()
	open := draft("mixed-open")
	open.Owner, open.Repo, open.Number, open.HeadSHA = "klarkxy", "margo", 7, "head"
	open.Title = "fix: mixed inbox state"
	pending := draft("mixed-publish")
	pending.Owner, pending.Repo, pending.Number, pending.HeadSHA = "klarkxy", "margo", 7, "previous-head"
	pending.Title = "fix: mixed inbox state"
	pending.PublishIntent = &store.PublishIntent{ID: "receipt-to-check"}
	closedDraft := draft("closed-attention")
	closedDraft.Owner, closedDraft.Repo, closedDraft.Number, closedDraft.HeadSHA = "closed", "repo", 9, "closed-head"

	mixed := errorPRView("klarkxy/margo", 7, "mixed-fail")
	mixed.Title, mixed.Author = "fix: mixed inbox state", "alice"
	mixed.Last.ErrorClass = policy.ErrClassRefused

	retry := errorPRView("other/repo", 12, "retry-fail")
	retry.Title, retry.Author = "fix: retryable failure", "bob"
	retry.Last.ErrorClass = policy.ErrClassProviderTransient
	retry.Last.Params = &state.ReviewParams{Model: "provider/model", Effort: "high", Intensity: "heavy", Fresh: true}

	closed := testPRView("closed/repo", 9)
	closed.State, closed.Reason, closed.Eligible = "closed", policy.ReasonClosed, false
	closed.Title = "closed: reconciliation only"

	verifying := errorPRView("verify/repo", 11, "verify-old-fail")
	verifying.Title = "verify: waiting for confirmation"
	verifying.VerificationPending = true
	verifying.Reason = policy.ReasonVerificationPending

	f := &fakeClient{
		status: api.Status{
			Language: "en",
			RepoAccess: []gh.RepoAccess{{
				Repo:        "blocked/repo",
				Reviewer:    "margo-bot",
				ReadPulls:   gh.AccessNoAccess,
				WriteReview: gh.AccessAvailable,
				Blocked:     true,
			}},
		},
		prs:      []engine.PRView{mixed, retry, closed, verifying},
		attempts: []engine.AttemptView{*mixed.Last, *retry.Last, *verifying.Last},
		drafts:   []store.Draft{open, pending, closedDraft},
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, attempts, prs, drafts, _, _, _ := m.refreshSnapshot()
	attention := attentionItems(m.groupsFor(attempts, prs, drafts), status.RepoAccess)
	return m, f, attention
}

func uiInboxListModel(t *testing.T) (*Model, *fakeClient, string, string) {
	t.Helper()
	const longRepo = "organization-with-a-very-long-name/margo-review-tray"
	const longTitle = "fix(tray): keep the complete long title readable in the narrow list without clipping the action"
	open := testPRView("team/alpha", 1)
	open.Title, open.Author = "Alpha open PR", "alice"

	pendingView := testPRView("team/alpha", 2)
	pendingView.Title, pendingView.Author = "Alpha pending PR", "carol"
	pendingDraft := draft("alpha-pending")
	pendingDraft.Owner, pendingDraft.Repo, pendingDraft.Number, pendingDraft.HeadSHA = "team", "alpha", 2, "head"
	pendingDraft.Title = pendingView.Title

	failed := errorPRView("other/beta", 3, "beta-fail")
	failed.Title, failed.Author = "Beta failed PR", "bob"
	failed.Last.ErrorClass = policy.ErrClassProviderRejected

	long := testPRView(longRepo, 42)
	long.Title, long.Author = longTitle, "dave"
	longDraft := draft("long-pending")
	owner, repo, _ := strings.Cut(longRepo, "/")
	longDraft.Owner, longDraft.Repo, longDraft.Number, longDraft.HeadSHA = owner, repo, 42, "head"
	longDraft.Title = longTitle

	f := &fakeClient{
		status: api.Status{Language: "en"},
		prs:    []engine.PRView{open, pendingView, failed, long},
		drafts: []store.Draft{pendingDraft, longDraft},
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m, f, longRepo, longTitle
}
