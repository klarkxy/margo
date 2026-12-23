package tray

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) PreparePublish(ctx context.Context, draftID string) error {
	return m.preparePublish(ctx, draftID, "")
}

func (m *Model) preparePublish(ctx context.Context, draftID, intentID string) error {
	return m.publishPreviewAction(draftID, intentID)(ctx)
}

func (m *Model) publishPreviewAction(draftID, intentID string) func(context.Context) error {
	m.mu.Lock()
	if m.discardPrompt != nil {
		m.mu.Unlock()
		return func(context.Context) error { return nil }
	}
	m.actionErr = nil
	m.confirmation = nil
	m.previewGeneration++
	generation := m.previewGeneration
	draftGeneration := m.draftGenerations[draftID]
	m.mu.Unlock()
	return func(ctx context.Context) error {
		return m.loadPublishPreview(ctx, draftID, intentID, generation, draftGeneration)
	}
}

func (m *Model) loadPublishPreview(ctx context.Context, draftID, intentID string, generation, draftGeneration uint64) error {
	drop := m.DropList(draftID)
	previewDraft, preview, err := m.client.DraftPreview(ctx, draftID, drop)
	var login string
	if err == nil {
		identityCtx, cancel := context.WithTimeout(ctx, refreshTimeout)
		verified, identityErr := m.client.GitHubIdentity(identityCtx)
		cancel()
		if identityErr == nil {
			login = strings.TrimSpace(verified)
		}
	}
	unavailable := errors.New(m.Text("publishClosed"))
	m.mu.Lock()
	defer m.mu.Unlock()
	if generation != m.previewGeneration || draftGeneration != m.draftGenerations[draftID] {
		return nil
	}
	if err != nil {
		m.actionErr = err
		return err
	}
	m.postFeedback.Warnings = nil
	if previewDraft.Posting || (m.posting != nil && m.posting.draftID == draftID) {
		m.actionErr = store.ErrDraftBusy
		return m.actionErr
	}
	if intentID != "" && (previewDraft.PublishIntent == nil || previewDraft.PublishIntent.ID != intentID) {
		m.actionErr = fmt.Errorf("publish intent changed; refresh the draft before trying again")
		return m.actionErr
	}
	effectiveDrops := drop
	if previewDraft.PublishIntent != nil {
		intentID = previewDraft.PublishIntent.ID
		effectiveDrops = previewDraft.PublishIntent.Dropped
	} else if previewDraft.Status != store.DraftOpen || previewDraft.Posted != nil {
		m.actionErr = unavailable
		return m.actionErr
	} else if effectiveDrops == nil {
		effectiveDrops = previewDraft.RetryDrops
	}
	kept, total := postableCounts(previewDraft.Findings, dropSet(effectiveDrops))
	m.confirmation = &publishConfirmation{
		draftID: draftID, intentID: intentID, repo: strings.ToLower(previewDraft.Owner + "/" + previewDraft.Repo),
		number: previewDraft.Number, headSHA: previewDraft.HeadSHA, kept: kept, total: total,
		preview: preview, login: login, drops: drop, generation: draftGeneration, posted: previewDraft.Posted,
	}
	return nil
}

func (m *Model) publishState() *publishConfirmation {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.confirmation
}

func (m *Model) publishDialogState() (*publishConfirmation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.posting != nil && !m.posting.canceled {
		return m.posting, true
	}
	return m.confirmation, false
}

func (m *Model) isPostingDraft(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.posting != nil && m.posting.draftID == id
}

func (m *Model) ConfirmState() (bool, string, string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.confirmation == nil {
		return false, "", "", append([]string(nil), m.postFeedback.Warnings...)
	}
	return true, m.confirmation.draftID, m.confirmation.preview, append([]string(nil), m.postFeedback.Warnings...)
}

func (m *Model) WarningsForPR(repo string, number int) []string {
	_, result := m.recentPublishFeedback(repo, number)
	return result.Warnings
}

func (m *Model) recentPublishFeedback(repo string, number int) (string, runner.PostResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.postFeedbackRepo != strings.ToLower(repo) || m.postFeedbackNumber != number {
		return "", runner.PostResult{}
	}
	return m.postFeedbackDraft, m.publishFeedbackLocked(m.postFeedbackDraft, nil)
}

func (m *Model) publishFeedbackForDraft(draft store.DraftSummary) runner.PostResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	var posted *store.PostRecord
	if draft.PostedReviewID != 0 || draft.PostedHTMLURL != "" {
		posted = &store.PostRecord{ReviewID: draft.PostedReviewID, HTMLURL: draft.PostedHTMLURL}
	}
	return m.publishFeedbackLocked(draft.ID, posted)
}

func (m *Model) publishFeedbackLocked(draftID string, posted *store.PostRecord) runner.PostResult {
	var result runner.PostResult
	if draftID != "" && draftID == m.postFeedbackDraft {
		result = m.postFeedback
		result.Warnings = append([]string(nil), result.Warnings...)
	}
	if posted != nil && result.ReviewID == 0 {
		result.ReviewID, result.HTMLURL = posted.ReviewID, posted.HTMLURL
	}
	return result
}

func (m *Model) publishDialogReceipt(confirm *publishConfirmation) (int64, string) {
	id, url, _ := m.publishDialogFeedback(confirm)
	return id, url
}

// publishDialogFeedback returns the receipt and warnings bound to one dialog
// generation, so a partial failure keeps all three visible with its retry
// action instead of leaking another draft's feedback into the panel.
func (m *Model) publishDialogFeedback(confirm *publishConfirmation) (int64, string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if confirm == nil || (confirm != m.confirmation && confirm != m.posting) {
		return 0, "", nil
	}
	result := m.publishFeedbackLocked(confirm.draftID, confirm.posted)
	return result.ReviewID, result.HTMLURL, append([]string(nil), result.Warnings...)
}

func (m *Model) CancelPublish() {
	confirm, _ := m.publishDialogState()
	m.cancelPublish(confirm)
}

func (m *Model) cancelPublish(confirm *publishConfirmation) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if confirm != nil && m.confirmation == confirm && (m.posting != confirm || confirm.intentID != "") {
		confirm.canceled = true
		m.confirmation = nil
		m.previewGeneration++
	}
}

func (m *Model) ConfirmPublish(ctx context.Context, confirm *publishConfirmation) error {
	m.beginAction()
	if confirm == nil || confirm.draftID == "" {
		return fmt.Errorf("publish was not confirmed")
	}
	m.mu.Lock()
	if confirm.canceled || confirm.used || m.discardPrompt != nil {
		m.mu.Unlock()
		return fmt.Errorf("publish confirmation is no longer available")
	}
	confirm.used = true
	m.mu.Unlock()

	m.draftOpMu.Lock()
	defer m.draftOpMu.Unlock()
	m.mu.Lock()
	if confirm.canceled {
		m.mu.Unlock()
		return fmt.Errorf("publish confirmation was canceled")
	}
	if m.draftGenerations[confirm.draftID] != confirm.generation {
		m.mu.Unlock()
		return fmt.Errorf("draft %s is no longer open", confirm.draftID)
	}
	m.posting = confirm
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
		defer m.Redraw()
	}

	var result runner.PostResult
	var err error
	if confirm.intentID != "" {
		result, err = m.client.ReconcileDraft(ctx, confirm.draftID, confirm.intentID)
	} else {
		result, err = m.client.PostDraft(ctx, confirm.draftID, confirm.drops)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.posting = nil
	if err == nil || result.ReviewID != 0 {
		result.Warnings = append([]string(nil), result.Warnings...)
		m.postFeedback = result
		m.postFeedbackDraft = confirm.draftID
		m.postFeedbackRepo = confirm.repo
		m.postFeedbackNumber = confirm.number
	}
	if err != nil {
		confirm.used = false
		m.actionErr = err
		return err
	}
	m.finishDraftLocked(confirm.draftID)
	return nil
}

func (m *Model) isReconcilingAll() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reconcilingAll
}

func (m *Model) ReconcileAll(ctx context.Context) error {
	m.mu.Lock()
	if m.reconcilingAll {
		m.mu.Unlock()
		return nil
	}
	m.reconcilingAll = true
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
	defer func() {
		m.mu.Lock()
		m.reconcilingAll = false
		m.mu.Unlock()
		if m.Redraw != nil {
			m.Redraw()
		}
	}()

	m.beginAction()
	prs, err := m.client.PRs(ctx)
	if err != nil {
		return m.record(err)
	}
	drafts, err := m.client.Drafts(ctx)
	if err != nil {
		return m.record(err)
	}
	closed := make(map[string]bool, len(prs))
	for _, view := range prs {
		if closedForInbox(view) {
			closed[prKeyForParts(view.Key.FullName(), view.Key.Number)] = true
		}
	}
	publishing := m.publishingDraftIDs(prs, drafts)
	var errs []error
	for _, draft := range drafts {
		if !actionableDraft(draft, publishing) || !draft.HasPublishIntent || draft.PublishIntentID == "" {
			continue
		}
		if closed[prKeyForParts(draft.Owner+"/"+draft.Repo, draft.Number)] {
			continue
		}
		m.draftOpMu.Lock()
		result, rerr := m.client.ReconcileDraft(ctx, draft.ID, draft.PublishIntentID)
		m.mu.Lock()
		if rerr == nil || result.ReviewID != 0 {
			result.Warnings = append([]string(nil), result.Warnings...)
			m.postFeedback = result
			m.postFeedbackDraft = draft.ID
			m.postFeedbackRepo = strings.ToLower(draft.Owner + "/" + draft.Repo)
			m.postFeedbackNumber = draft.Number
		}
		if rerr == nil {
			m.finishDraftLocked(draft.ID)
		}
		m.mu.Unlock()
		m.draftOpMu.Unlock()
		if rerr != nil && result.ReviewID == 0 {
			errs = append(errs, fmt.Errorf("%s: %w", draft.ID, rerr))
		}
	}
	return m.record(errors.Join(errs...))
}
