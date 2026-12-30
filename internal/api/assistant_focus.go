package api

import (
	"context"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Only include the selected attempt and finding when their identities
// still match. A different head or draft may arrive while chat is open.
func (s assistantReviewScope) focusAttempt(at engine.AttemptView, f assistant.Focus) (engine.AttemptView, bool) {
	if at.ID != f.Attempt || !strings.EqualFold(at.PR, f.PR) || !s.attempt(at) ||
		f.Head != "" && !strings.EqualFold(at.Head, f.Head) || f.Finding != "" && at.DraftID != f.DraftID {
		return engine.AttemptView{}, false
	}
	at.LogDir = ""
	at.Error = llm.SanitizeErrorText(at.Error)
	at.Publish = nil
	return at, true
}

func (b *apiAssistantBackend) focusedReview(ctx context.Context, f assistant.Focus, pv *engine.PRView, snap *engine.Snapshot, key state.PRKey, attempts []engine.AttemptView) any {
	out := map[string]any{"pr": key.String(), "requested_head": f.Head}
	scope := assistantReviews(snap)
	if f.DraftID != "" {
		if d, ok := b.focusedDraft(ctx, scope, key, pv, f); ok {
			f.Head = d.HeadSHA
			out["draft_id"], out["draft_status"], out["draft_head"] = d.ID, d.Status, d.HeadSHA
			if f.Finding != "" {
				out["finding_unavailable"] = true
				for _, item := range d.Findings {
					if item.ID == f.Finding {
						delete(out, "finding_unavailable")
						out["finding"] = item
						break
					}
				}
			} else {
				out["assessment"] = d.Assessment
				out["findings"] = d.Findings
				out["warnings"] = d.Warnings
			}
		} else {
			out["draft_unavailable"] = true
		}
	}
	if pv != nil {
		pv = scope.pull(*pv, out["draft_id"] != nil)
	}
	if pv != nil {
		out["head"] = pv.Head
		out["author"] = pv.Author
		out["state"] = pv.State
		out["reason"] = pv.Reason
		out["rule"] = pv.MatchedRuleName
		if pv.Current != nil {
			out["next_check"] = pv.Current.NextAt
			out["review_state"] = pv.Current.State
		}
		if f.Head != "" && !strings.EqualFold(pv.Head, f.Head) {
			out["head_changed"] = true
		}
	}
	if f.Attempt != "" {
		at, ok := b.h.engine.Attempt(f.Attempt)
		if selected, allowed := scope.focusAttempt(at, f); ok && allowed {
			out["attempt"] = selected
			if b.h.live != nil && pv != nil && pv.Running != nil && selected.ID == pv.Running.ID {
				out["directions"] = b.h.live.Directions(selected.ID)
				out["workers"] = focusedWorkers(b.h.live.Snapshot(), selected)
			}
		} else {
			out["attempt_unavailable"] = true
		}
	}
	// Group by current account and avoid exposing local log paths. Keep
	// room for the selected finding even on PRs with long timelines.
	var previous []engine.AttemptView
	for _, at := range attempts {
		if at.ID == f.Attempt {
			continue
		}
		other := assistant.Focus{PR: f.PR, Attempt: at.ID}
		if f.Finding != "" {
			other = f
			other.Attempt = at.ID
		}
		if clean, ok := scope.focusAttempt(at, other); ok {
			previous = append(previous, clean)
			if len(previous) == 3 {
				break
			}
		}
	}
	out["recent_attempts"] = previous
	return out
}

// Resolve the journal owner and revision before reading the shared draft.
func (b *apiAssistantBackend) focusedDraft(ctx context.Context, s assistantReviewScope, key state.PRKey, pv *engine.PRView, f assistant.Focus) (store.Draft, bool) {
	eng := b.h.engine
	at, ok := eng.AttemptsByDraftIDs(ctx, []string{f.DraftID})[f.DraftID]
	if !ok || ctx.Err() != nil || eng.Book() == nil || !s.draft(at, key, f.DraftID) {
		return store.Draft{}, false
	}
	d, err := eng.Book().LoadDraft(f.DraftID)
	if err != nil || d.ID != f.DraftID || d.Reply != nil || state.NewPRKey(d.Owner, d.Repo, d.Number) != key || !strings.EqualFold(at.Head, d.HeadSHA) {
		return store.Draft{}, false
	}
	if strings.EqualFold(f.Head, d.HeadSHA) {
		return d, true
	}
	// The workbench can show an older pending receipt under the current
	// PR head. Only a specific, owned finding can pin that older revision.
	if f.Area != "review" || f.Finding == "" || f.Head == "" || pv == nil || pv.Key != key || !strings.EqualFold(f.Head, pv.Head) ||
		d.PublishIntent == nil || d.PublishIntent.ID == "" || at.ReviewLogin == "" ||
		!slices.ContainsFunc(d.Findings, func(item finding.Finding) bool { return item.ID == f.Finding }) {
		return store.Draft{}, false
	}
	return d, true
}

func focusedWorkers(rows []review.LiveWorker, at engine.AttemptView) []review.LiveWorker {
	workers := make([]review.LiveWorker, 0, min(len(rows), 12))
	for _, w := range rows {
		if w.AttemptID != at.ID || !strings.EqualFold(w.PR, at.PR) || w.State.Terminal() {
			continue
		}
		w.Error = llm.SanitizeErrorText(w.Error)
		w.LastActivity = ""
		w.ActiveTools = slices.Clone(w.ActiveTools)
		workers = append(workers, w)
		if len(workers) == 12 {
			break
		}
	}
	return workers
}
