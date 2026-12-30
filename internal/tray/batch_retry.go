package tray

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
)

type batchView struct {
	open                 bool
	revision, id, notice string
	excluded             map[string]bool
	preview              engine.BatchPreview
	pending              engine.BatchCommit
	progress             engine.BatchProgress

	// Only IDs are discovered. Load details for one receipt at a time.
	others     []string
	generation uint64
}

func (b batchView) tracking() bool {
	return b.pending.BatchID != "" || b.progress.BatchID != "" || b.id != "" && b.preview.ID == ""
}

func (b batchView) running() bool {
	// Stopping only fences future jobs. A running review or durable
	// cleanup can still be outstanding until the service reports Done.
	return b.tracking() && !b.progress.Done
}

func (b batchView) account() string {
	if b.progress.Account != "" {
		return b.progress.Account
	}
	return b.preview.Account
}

// Config and verified identity refresh at different intervals. A cached
// login must not keep the previous account's receipts visible after a switch.
func (a *App) batchOwner(login string) bool {
	s := a.snap
	if login == "" || !strings.EqualFold(a.identity(), login) {
		return false
	}
	if s.ConfigLoaded && s.Config.ActiveGitHubUser == "" {
		return s.AuthLoaded && (s.Auth.Mode == "" || s.Auth.Mode == "default") &&
			s.Auth.ActiveUser == "" && s.Auth.ConfiguredUser == "" && s.Auth.IdentityError == "" &&
			strings.EqualFold(s.Auth.VerifiedLogin, login)
	}
	return (s.Config.ActiveGitHubUser == "" || strings.EqualFold(s.Config.ActiveGitHubUser, login)) &&
		(s.Auth.ActiveUser == "" || strings.EqualFold(s.Auth.ActiveUser, login))
}

func (a *App) batchOnline() bool {
	s := a.snap
	return s.Online && !s.accountPending && a.currentAccount(s.accountEpoch) &&
		a.schemaCompatible() && (s.Status.Readiness == "" || s.Status.Readiness == api.DaemonReady) &&
		!a.isBusy("github.action") && a.batchOwner(a.identity())
}

func (a *App) canPreviewBatch() bool {
	b := &a.prs.batch
	return !a.isBusy("batch") && !b.running() && len(b.others) == 0 && a.batchOnline() && a.canAct() && a.snap.ConfigErr == nil
}

func (a *App) batchValid(b batchView) bool {
	if !a.batchOnline() || !a.canAct() || a.snap.ConfigErr != nil || b.revision != a.snap.Config.Revision ||
		b.preview.ID == "" || b.id == "" || !strings.EqualFold(b.preview.Account, a.identity()) ||
		(!b.preview.ExpiresAt.IsZero() && !time.Now().Before(b.preview.ExpiresAt)) {
		return false
	}
	if b.pending.BatchID == "" {
		for _, item := range b.preview.Items {
			if batchEligible(item) && !b.excluded[item.AttemptID] && a.snap.isRemovedAttempt(item.Key, item.AttemptID, item.Head) {
				return false
			}
		}
	}
	return true
}

func (a *App) previewRetry(ids []string) {
	if len(ids) == 0 || !a.canPreviewBatch() {
		return
	}
	var preview engine.BatchPreview
	rev, login, gen := a.snap.Config.Revision, a.identity(), a.snap.generation
	session := a.batchSession()
	filter := engine.BatchFilter{AttemptIDs: slices.Clone(ids)}
	a.query("batch", func(ctx context.Context) error {
		var err error
		preview, err = a.client.PreviewBatchRetry(ctx, filter)
		return err
	}, func(err error) {
		if session != a.prs.batchIndex || !a.batchOwner(login) || rev != a.snap.Config.Revision || gen != a.snap.generation || a.prs.batch.running() {
			a.toast(a.T("pr.changed"))
			return
		}
		if err != nil {
			if batchEndpointMissing(err) {
				a.toast(a.T("alert.oldDesktop"))
			} else {
				a.toastErr(err)
			}
			return
		}
		if preview.ID == "" || !strings.EqualFold(preview.Account, login) {
			a.toast(a.T("pr.changed"))
			return
		}
		for _, item := range preview.Items {
			if batchEligible(item) && a.snap.isRemovedAttempt(item.Key, item.AttemptID, item.Head) {
				a.toast(a.T("pr.changed"))
				return
			}
		}
		a.prs.batch = batchView{open: true, preview: preview, id: "tray-" + preview.ID, revision: rev, excluded: map[string]bool{}, others: a.prs.batch.others}
	})
}

func batchEligible(item engine.BatchItem) bool {
	return item.AttemptID != "" && (item.Status == "ready" || item.Status == "verify")
}

// The preview items drive both the checkboxes and the submitted scope.
// Aggregate counters cannot add a task that wasn't shown as selectable.
func (b batchView) selection() (ids []string, total int) {
	for _, item := range b.preview.Items {
		if !batchEligible(item) {
			continue
		}
		total++
		if !b.excluded[item.AttemptID] {
			ids = append(ids, item.AttemptID)
		}
	}
	return ids, total
}

func batchMissing(err error) bool {
	var e *api.Error
	return errors.Is(err, engine.ErrBatchNotFound) || errors.As(err, &e) && e.Status == http.StatusNotFound
}

// A missing method can indicate an old service. It is never proof that a
// pending submission was not accepted.
func batchEndpointMissing(err error) bool {
	var e *api.Error
	return batchMissing(err) || errors.As(err, &e) && e.Status == http.StatusMethodNotAllowed
}

func batchRejected(err error) bool {
	var e *api.Error
	return errors.Is(err, engine.ErrBatchInvalid) || errors.Is(err, engine.ErrBatchConflict) ||
		errors.As(err, &e) && (e.Status == http.StatusBadRequest || e.Status == http.StatusConflict)
}

func (a *App) retryBatch(action string) {
	b := &a.prs.batch
	id, account := b.id, b.account()
	if a.isBusy("batch") || !a.batchOnline() || id == "" || !strings.EqualFold(account, a.identity()) {
		return
	}
	switch action {
	case "commit":
		if !b.open || !a.batchValid(*b) || b.progress.BatchID != "" {
			a.toast(a.T("pr.changed"))
			return
		}
		if b.pending.BatchID == "" {
			ids, _ := b.selection()
			if len(ids) == 0 {
				return
			}
			// Reserve the exact confirmed selection before starting the POST.
			// Never rebuild an uncertain request from the current checkboxes.
			b.pending = engine.BatchCommit{PreviewID: b.preview.ID, Account: account, BatchID: id, AttemptIDs: ids}
			b.preview.Items = slices.DeleteFunc(slices.Clone(b.preview.Items), func(item engine.BatchItem) bool {
				return !batchEligible(item) || b.excluded[item.AttemptID]
			})
			b.excluded = nil
		} else if b.notice != "batch.missing" || b.pending.BatchID != id ||
			b.pending.PreviewID != b.preview.ID || !sameLogin(b.pending.Account, account) {
			return
		}
		b.notice = "batch.submitting"
	case "stop":
		if !b.running() || b.progress.BatchID != id || b.progress.Stopped {
			return
		}
	case "refresh":
		if !b.running() {
			return
		}
	default:
		return
	}
	gen, session := a.snap.generation, a.batchSession()
	b.generation = gen
	commit := b.pending
	commit.AttemptIDs = slices.Clone(commit.AttemptIDs)
	var result engine.BatchProgress
	a.runAction("batch", func(ctx context.Context) error {
		var err error
		switch action {
		case "commit":
			result, err = a.client.CommitBatchRetry(ctx, commit)
		case "stop":
			result, err = a.client.StopBatchRetry(ctx, id)
		case "refresh":
			result, err = a.client.BatchRetryProgress(ctx, id)
		}
		return err
	}, func(err error) {
		current := &a.prs.batch
		if !a.currentAccount(a.snap.accountEpoch) || !a.snap.Online || a.snap.accountPending {
			return
		}
		if session != a.prs.batchIndex || gen != a.snap.generation {
			// This request occupied the busy slot during reconnect. Only the
			// new session may decide which receipt to read next.
			a.syncBatch()
			return
		}
		if current.id != id || !a.batchOwner(account) || !sameLogin(current.account(), account) {
			return
		}
		if err == nil && result.BatchID == id && strings.EqualFold(result.Account, account) {
			current.progress, current.notice = result, ""
			current.preview, current.pending, current.excluded = engine.BatchPreview{}, engine.BatchCommit{}, nil
			return
		}
		switch {
		case action == "commit" && (batchRejected(err) || batchEndpointMissing(err)):
			current.open = false
			a.nextBatch(false)
			if batchEndpointMissing(err) {
				a.toast(a.T("alert.oldDesktop"))
			} else {
				a.toast(a.T("pr.changed"))
			}
		case action == "commit":
			current.notice = "batch.unknown"
			// A lost response says nothing about admission. Only read here.
			a.retryBatch("refresh")
		case batchMissing(err) && current.pending.BatchID != "":
			current.notice = "batch.missing"
		case batchMissing(err):
			a.nextBatch(false)
			a.toast(a.T("batch.gone"))
		case current.pending.BatchID != "":
			current.notice = "batch.unknown"
		default:
			current.notice = "batch.unavailable"
		}
	}, action != "refresh")
}

// Discovery is additive. A service without this endpoint can still return
// progress, replay an identical commit or stop a known batch.
type batchDiscovery interface {
	ActiveBatchRetries(context.Context) (engine.BatchIndex, error)
}

// syncBatch runs on the UI thread once per visible snapshot, never per
// frame. Reads do not wake another refresh or depend on PR and draft data.
func (a *App) syncBatch() {
	if !a.snap.Online || a.snap.accountPending || !a.currentAccount(a.snap.accountEpoch) {
		return
	}
	if saved := a.resumeBatches; len(saved.IDs) > 0 {
		if a.batchOwner(saved.Account) {
			a.prs.batch = batchView{id: saved.IDs[0], preview: engine.BatchPreview{Account: saved.Account}, others: saved.IDs[1:]}
		}
		a.resumeBatches = engine.BatchIndex{}
	}
	if owner := a.dismissedBatches.account; owner != "" && !a.batchOwner(owner) {
		a.dismissedBatches = batchDismissals{}
	}
	if session := a.prs.batchIndex; session != nil && !a.batchOwner(session.account) {
		a.prs.batchIndex = nil
	}
	if owner := a.prs.batch.account(); owner != "" && !a.batchOwner(owner) {
		a.prs.batch = batchView{}
	}
	if !a.WindowVisible() || a.page != string(PagePRs) || !a.batchOnline() {
		return
	}
	a.discoverBatches()
	if a.isBusy("batch") {
		return
	}
	b := &a.prs.batch
	gen := a.snap.generation
	if b.running() {
		if b.notice != "batch.missing" || b.generation != gen {
			b.generation = gen
			a.retryBatch("refresh")
		}
		return
	}
	if !b.open && len(b.others) > 0 {
		a.nextBatch(false)
	}
}

// Rotate among unfinished batches. Never reuse a preview or a selection for
// another ID. A missing or completed receipt falls out of the rotation.
func (a *App) nextBatch(keep bool) {
	b := a.prs.batch
	if keep && (!a.batchOnline() || a.isBusy("batch") || !a.batchOwner(b.account()) || b.pending.BatchID != "" || len(b.others) == 0) {
		return
	}
	if len(b.others) == 0 {
		a.prs.batch = batchView{}
		return
	}
	if keep && b.running() {
		b.others = append(b.others, b.id)
	}
	a.prs.batch = batchView{id: b.others[0], open: b.open, others: b.others[1:],
		preview: engine.BatchPreview{Account: a.identity()}, generation: a.snap.generation}
	a.retryBatch("refresh")
}
