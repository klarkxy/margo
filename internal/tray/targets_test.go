package tray

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

type delayedRetryClient struct {
	*fakeClient
	started chan engine.ReviewTarget
	release chan struct{}
}

func (f *delayedRetryClient) RetryReview(ctx context.Context, pr string, params state.ReviewParams, target engine.ReviewTarget) (state.PRKey, string, error) {
	f.started <- target
	select {
	case <-ctx.Done():
		return state.PRKey{}, "", ctx.Err()
	case <-f.release:
		return f.fakeClient.RetryReview(ctx, pr, params, target)
	}
}

func TestLateRetryCannotReplaceNewNavigation(t *testing.T) {
	f := &delayedRetryClient{sampleClient(), make(chan engine.ReviewTarget, 1), make(chan struct{})}
	a := newTestApp(f.fakeClient)
	a.drain()
	a.client = f
	a.openPR("fei-craft/ds-bot", 4616)
	it, _ := a.selectedPR()
	a.reviewAgain(it)
	a.prs.manual.open = false
	a.submitReview(a.prs.manual, it.Repo, it.Number)
	select {
	case got := <-f.started:
		if got.AttemptID != "att-fail" || got.Head != "aaa111" || got.Account != "margorita" {
			t.Fatal(got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing retry")
	}
	a.openPR("klarkxy/margo", 414)
	next, _ := a.selectedPR()
	a.askReview(next, "stop")
	close(f.release)
	settle(t, a, func() bool { return !a.isBusy("pr.action") })
	if a.prs.selected != next.Key || !a.prs.dialog.open || a.prs.dialog.attemptID != "att-run" {
		t.Fatalf("late retry took over: %s %+v", a.prs.selected, a.prs.dialog)
	}
}

func TestRetryRequiresCurrentFailureAndNewService(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	a.openPR("fei-craft/ds-bot", 4616)
	it, _ := a.selectedPR()
	a.reviewAgain(it)
	form := a.prs.manual
	if !a.retryCurrent(form, it.Repo, it.Number) {
		t.Fatal("current retry disabled")
	}
	a.snap.Status.TargetedActions = false
	a.submitReview(form, it.Repo, it.Number)
	if a.isBusy("pr.action") || a.invitationLogin() != "" {
		t.Fatal("unconditional fallback on old server")
	}
	a.snap.Status.TargetedActions = true
	it.View.Current.LastFailure.ErrorClass = policy.ErrClassTooLarge
	a.submitReview(form, it.Repo, it.Number)
	if a.isBusy("pr.action") {
		t.Fatal("too_large retried")
	}
	a.navigate(PageRepos)
	if a.prs.manual.open {
		t.Fatal("retained targeted confirmation across navigation")
	}
	if len(f.calls) != 0 {
		t.Fatalf("unexpected operations: %v", f.calls)
	}
}

func TestTargetAndBatchResetOnSameLoginCredentialSwitch(t *testing.T) {
	for _, path := range []string{"snapshot", "account action"} {
		t.Run(path, func(t *testing.T) {
			f := sampleClient()
			a := newTestApp(f)
			a.drain()
			a.openPR("fei-craft/ds-bot", 4616)
			it, _ := a.selectedPR()
			a.reviewAgain(it)
			if !a.prs.manual.open || a.prs.manual.retryID == "" {
				t.Fatal("retry confirmation missing")
			}
			a.prs.batch = sampleBatch(a)
			a.prs.batch.open = false
			a.prs.history.selected = "old"
			login := a.identity()
			f.auth = api.GitHubAuthStatus{Mode: "default", Source: "gh", VerifiedLogin: login}
			if path == "snapshot" {
				// A hidden window can skip the intermediate unverified frame.
				next := *a.snap
				next.Config.ActiveGitHubUser, next.Config.Config.GitHub.User = "", ""
				next.Auth = f.auth
				a.publish(&next)
				a.drain()
			} else {
				a.accountAction("check", "")
				settle(t, a, func() bool { return !a.isBusy("github.action") })
			}
			if a.identity() != login || a.prs.manual.open || a.prs.manual.retryID != "" ||
				a.prs.batch.id != "" || a.prs.history.selected != "" {
				t.Fatal("credential switch kept a previous retry, batch or history selection")
			}
		})
	}
}

func TestRetryUsesBothFailureAndLastAttempt(t *testing.T) {
	f := sampleClient()
	v := &f.prs[1]
	batch := *v.Last
	batch.ID, batch.Trigger = "batch-failure", policy.TriggerBatchRetry
	v.Last = &batch
	eligible := true
	v.Current.RetryEligible = &eligible
	a := newTestApp(f)
	a.drain()
	a.openPR("fei-craft/ds-bot", 4616)
	it, _ := a.selectedPR()
	a.reviewAgain(it)
	m := a.prs.manual
	if m.retryID != "att-fail" || m.lastAttemptID != batch.ID || !a.retryCurrent(m, it.Repo, it.Number) {
		t.Fatalf("retry form %+v", m)
	}
	it.View.Last.ID = "newer-batch"
	if a.retryCurrent(m, it.Repo, it.Number) {
		t.Fatal("new batch reused confirmation")
	}
	it.View.Last.ID = m.retryID
	eligible = false
	if _, ok := a.retryTarget(it); ok {
		t.Fatal("unowned failure enabled")
	}
	it.View.Current.RetryEligible = nil
	it.View.Current.Attempts = 0
	if _, ok := a.retryTarget(it); ok || a.reason(it) != a.T("target.unowned") {
		t.Fatal("legacy replay enabled or shown with retry advice")
	}
}

type conflictActions struct{ *fakeClient }

func (f conflictActions) RetryReview(context.Context, string, state.ReviewParams, engine.ReviewTarget) (state.PRKey, string, error) {
	return state.PRKey{}, "", &api.Error{Status: 409}
}
func (f conflictActions) CancelReviewTarget(context.Context, string, engine.ReviewTarget) error {
	return &api.Error{Status: 409}
}

func TestTargetConflictStaysOnSelectedPR(t *testing.T) {
	for _, action := range []string{"retry", "stop"} {
		for _, changed := range []bool{false, true} {
			f := sampleClient()
			a := newTestApp(f)
			a.drain()
			a.client = conflictActions{f}
			if action == "retry" {
				a.openPR("fei-craft/ds-bot", 4616)
				it, _ := a.selectedPR()
				a.reviewAgain(it)
				a.prs.manual.open = false
				a.submitReview(a.prs.manual, it.Repo, it.Number)
			} else {
				a.openPR("klarkxy/margo", 414)
				it, _ := a.selectedPR()
				a.askReview(it, "stop")
				a.executeReview(a.prs.dialog)
			}
			if !a.isBusy("pr.action") {
				t.Fatalf("%s not sent", action)
			}
			// A row click changes selection without navigation or a new epoch.
			if changed {
				a.prs.selected = prKey("klarkxy/dorothy", 7)
			}
			settle(t, a, func() bool { return !a.isBusy("pr.action") })
			if slices.Contains(a.toasts, a.T("pr.changed")) == changed {
				t.Fatalf("%s changed=%v: %v", action, changed, a.toasts)
			}
		}
	}
}

func TestStopBindsBothIDsAndKeepsDraftSelection(t *testing.T) {
	f := sampleClient()
	f.prs[0].Request = &state.Request{ID: "queued"}
	a := newTestApp(f)
	a.drain()
	a.openPR("klarkxy/margo", 414)
	it, _ := a.selectedPR()
	a.askReview(it, "stop")
	q := a.prs.dialog
	if !a.reviewValid(q) {
		t.Fatal("current cancel invalid")
	}
	a.snap.Status.TargetedActions = false
	if a.reviewValid(q) {
		t.Fatal("old service accepted cancel")
	}
	a.snap.Status.TargetedActions = true
	it.View.Running.ID = "next"
	if a.reviewValid(q) {
		t.Fatal("same request now running a different attempt")
	}
	it.View.Running.ID = q.attemptID
	a.prs.exclusions = map[string]map[string]bool{"draft": {"one": true}}
	a.executeReview(q)
	settle(t, a, func() bool { return !a.isBusy("pr.action") })
	if !f.called("cancel klarkxy/margo#414 queued att-run aaa111") || !a.prs.exclusions["draft"]["one"] {
		t.Fatalf("calls %v", f.calls)
	}
}

func invitedClient() *fakeClient {
	f := sampleClient()
	f.inventory.Repos[0].Sources = []string{"invitation"}
	return f
}

func TestInvitationDialogBindsInventoryAccount(t *testing.T) {
	f := invitedClient()
	a, tt := newWindow(t, f)
	a.navigate(PageRepos)
	a.repos.selected = strings.ToLower(f.inventory.Repos[0].Name)
	syncFrame(a, tt)
	click(t, tt, a.T("repo.accept"))
	if !a.repos.invite || !strings.Contains(strings.Join(tt.Texts(), " "), "@margorita") {
		t.Fatal(tt.Texts())
	}
	a.snap.Auth.VerifiedLogin = "other"
	syncFrame(a, tt)
	if a.repos.invite || a.invitationLogin() != "" {
		t.Fatal("changed identity kept invitation")
	}
	a.snap.Auth.VerifiedLogin = "margorita"
	a.snap.InventoryErr = errors.New("stale")
	if a.invitationLogin() != "" {
		t.Fatal("stale inventory allowed acceptance")
	}
	a.snap.InventoryErr = nil
	syncFrame(a, tt)
	click(t, tt, a.T("repo.accept"))
	click(t, tt, a.T("common.confirm"))
	framesUntil(t, tt, func() bool { return !a.isBusy("invitation") })
	f.mu.Lock()
	calls := slices.Clone(f.calls)
	f.mu.Unlock()
	if !slices.Equal(calls, []string{"accept Fei-Craft/DS-Bot margorita"}) {
		t.Fatalf("wrong invitation calls: %v", calls)
	}
}
