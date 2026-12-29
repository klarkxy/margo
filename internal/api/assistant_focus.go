package api

import (
	"context"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
)

// Only include the selected attempt and finding when their identities
// still match. A different head or draft may arrive while chat is open.
func focusAttempt(at engine.AttemptView, f assistant.Focus, login string) (engine.AttemptView, bool) {
	if at.ID == "" || at.ID != f.Attempt || !strings.EqualFold(at.PR, f.PR) || f.Head != "" && !strings.EqualFold(at.Head, f.Head) {
		return engine.AttemptView{}, false
	}
	owner := at.ReviewLogin
	if owner == "" && at.Publish != nil {
		owner = at.Publish.Account
	}
	if owner != "" && !strings.EqualFold(login, owner) {
		return engine.AttemptView{}, false
	}
	at.LogDir = ""
	at.Error = llm.SanitizeErrorText(at.Error)
	at.Publish = nil
	return at, true
}

func (b *apiAssistantBackend) focusedReview(ctx context.Context, f assistant.Focus, pv *engine.PRView, snap *engine.Snapshot, key state.PRKey, attempts []engine.AttemptView) any {
	out := map[string]any{"pr": key.String(), "requested_head": f.Head}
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
		if selected, allowed := focusAttempt(at, f, snap.Me); ok && allowed {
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
		if clean, ok := focusAttempt(at, other, snap.Me); ok {
			previous = append(previous, clean)
			if len(previous) == 3 {
				break
			}
		}
	}
	out["recent_attempts"] = previous
	if f.DraftID != "" {
		out["draft_unavailable"] = true
		if book := b.h.engine.Book(); book != nil {
			owner := b.h.engine.AttemptsByDraftIDs(ctx, []string{f.DraftID})[f.DraftID].ReviewLogin
			if ctx.Err() != nil || owner != "" && !strings.EqualFold(owner, snap.Me) {
				return out
			}
			d, err := book.LoadDraft(f.DraftID)
			if err == nil && d.ID == f.DraftID && d.Reply == nil && state.NewPRKey(d.Owner, d.Repo, d.Number) == key &&
				(f.Head == "" || strings.EqualFold(f.Head, d.HeadSHA)) {
				delete(out, "draft_unavailable")
				out["draft_id"], out["draft_status"] = d.ID, d.Status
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
			}
		}
	}
	return out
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
