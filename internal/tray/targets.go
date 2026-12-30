package tray

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

// A new destination or service session retires confirmations from the old one.
// Already dispatched writes still finish and wake the normal refresh loop.
func (a *App) invalidateTargets() {
	a.trial = nil
	a.targetEpoch++
	a.prs.removal = removalDialog{}
	a.repos.invite = false
	if a.prs.manual.retryID != "" {
		a.prs.manual = manualForm{}
	}
	if a.prs.dialog.action == "stop" {
		a.prs.dialog = reviewDialog{}
	}
}

func (a *App) targetButton(b ui.Element, disabled bool) ui.Element {
	return a.targetButtonDyn(b, func() bool { return disabled })
}

func (a *App) targetButtonDyn(b ui.Element, disabled func() bool) ui.Element {
	return b.Disabled(func() bool {
		a.watch()
		if !a.snap.Status.TargetedActions {
			return true
		}
		return disabled != nil && disabled()
	}).Tooltip(func() string {
		a.watch()
		if !a.snap.Status.TargetedActions {
			return a.T("target.upgrade")
		}
		return ""
	})
}

func (a *App) invitationLogin() string {
	s := a.snap
	login := s.Auth.VerifiedLogin
	if !s.Online || !a.schemaCompatible() || !s.Status.TargetedActions || a.isBusy("github.action") ||
		!s.AuthLoaded || s.AuthErr != nil || s.Auth.IdentityError != "" || s.Auth.WebLogin.InProgress() ||
		!s.InventoryLoaded || s.InventoryErr != nil || !strings.EqualFold(s.Inventory.Login, login) ||
		s.Inventory.InventoryVersion != s.Status.InventoryVersion {
		return ""
	}
	return login
}

func (a *App) invitationError(err error) {
	var failure *api.Error
	if errors.As(err, &failure) && failure.Code == "account_changed" {
		a.toast(a.T("target.accountChanged"))
		a.requestReload(func(r *reloadFlags) { r.auth, r.inventory = true, true })
		return
	}
	a.toastErr(err)
}

func (a *App) retryTarget(it PRItem) (engine.ReviewTarget, bool) {
	at := it.failureAttempt()
	v := it.View
	if !a.snap.Status.TargetedActions || !a.canAct() || a.isBusy("github.action") ||
		a.snap.AuthErr != nil || a.snap.Auth.IdentityError != "" || a.identity() == "" ||
		it.Attention != attnFailed || it.Historical || a.snap.isRemoved(it) || v.State != "open" || v.Head == "" ||
		v.Request != nil || v.Running != nil || v.Publishing || at == nil || at.ID == "" ||
		v.Last == nil || v.Last.ID == "" || !strings.EqualFold(at.Head, v.Head) || at.ErrorClass == policy.ErrClassTooLarge {
		return engine.ReviewTarget{}, false
	}
	// Older services only accept a single ID. Never infer ownership from
	// a replay-only failure that has no attempts in this account's run.
	if v.Current == nil || v.Current.State != "failed" {
		return engine.ReviewTarget{}, false
	}
	if eligible := v.Current.RetryEligible; eligible == nil {
		if v.Current.Attempts == 0 || v.Last.ID != at.ID {
			return engine.ReviewTarget{}, false
		}
	} else if !*eligible {
		return engine.ReviewTarget{}, false
	}
	target := engine.ReviewTarget{AttemptID: at.ID, Head: v.Head, Account: a.identity()}
	if v.Last.ID != at.ID {
		target.LastAttemptID = v.Last.ID
	}
	return target, true
}

func (a *App) retryCurrent(m manualForm, repo string, num int) bool {
	it, ok := a.selectedPR()
	if !ok || it.Key != prKey(repo, num) || Page(a.page) != PagePRs {
		return false
	}
	target, ok := a.retryTarget(it)
	return ok && m.retryID == target.AttemptID && m.lastAttemptID == target.LastAttemptID && m.head == target.Head && m.account == target.Account
}

func (a *App) submitReview(m manualForm, repo string, num int) {
	m.params.Timeout = strings.TrimSpace(m.params.Timeout)
	m.params.FollowAutoPost = false
	if !validManualTimeout(m.params.Timeout) {
		a.toast(a.T("pr.timeoutInvalid"))
		return
	}
	if !a.canAct() || m.retryID != "" && !a.retryCurrent(m, repo, num) {
		a.toast(a.T("pr.changed"))
		return
	}
	want := prRef(repo, num)
	epoch, selected, filter, query := a.targetEpoch, a.prs.selected, a.prs.filter, a.prs.query
	var key state.PRKey
	a.do("pr.action", func(ctx context.Context) error {
		var err error
		if m.retryID != "" {
			key, _, err = a.client.RetryReview(ctx, want, m.params, engine.ReviewTarget{AttemptID: m.retryID, LastAttemptID: m.lastAttemptID, Head: m.head, Account: m.account})
		} else {
			key, _, err = a.client.RequestReview(ctx, want, m.params, "tray")
		}
		return err
	}, func(err error) {
		if epoch != a.targetEpoch || m.retryID != "" && a.prs.selected != selected {
			return
		}
		if err != nil {
			if m.retryID != "" {
				a.targetError(err)
			} else {
				a.toastErr(err)
			}
			return
		}
		if Page(a.page) == PagePRs && a.prs.selected == selected && a.prs.filter == filter && a.prs.query == query &&
			!a.prs.manual.open && !a.prs.dialog.open && !a.prs.batch.open && key.String() == prKey(repo, num) {
			a.openPR(key.FullName(), key.Number)
		}
		a.toast(a.T("pr.requested"))
	})
}

func (a *App) targetError(err error) {
	var failure *api.Error
	if errors.As(err, &failure) && failure.Status == http.StatusConflict {
		a.toast(a.T("pr.changed"))
		return
	}
	a.toastErr(err)
}

func init() {
	register(map[string]msg{
		"target.unowned":        {"无法确认这条历史记录所属的账号，不能直接重试。请在时间线查看失败详情。", "The account for this past review could not be verified. Retry is disabled. See the timeline for details.", "過去のレビューのアカウントを確認できないため、再試行できません。詳細はタイムラインで確認してください。"},
		"target.accountChanged": {"GitHub 账号已变化，请重新核对邀请。", "GitHub account changed. Check the invitation again.", "GitHub アカウントが変更されました。招待を再確認してください。"},
		"target.upgrade":        {"请更新后台服务以安全执行此操作。", "Update the service to use this action safely.", "この操作を安全に実行するにはサービスを更新してください。"},
	})
}
