package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const ReasonManualTakeover = "manual_takeover"

// TakeOverDraft only withdraws this deferred review. Dispatch and withdrawal
// share the engine actor. Once dispatch wins, the UI must refresh instead of
// promising that a local selection can change an in-flight publication.
func (e *Engine) TakeOverDraft(ctx context.Context, id, head, login string) error {
	return e.call(ctx, func() error {
		changed := fmt.Errorf("%w: deferred publication changed; refresh the draft", runner.ErrRefused)
		if id == "" || head == "" || login == "" || e.shutdown || e.recoveryFailed || !strings.EqualFold(e.publishAccount(), login) {
			return changed
		}
		var attemptID string
		var pending deferredPublication
		for key, item := range e.deferred {
			if item.draftID == id {
				if attemptID != "" || key == id {
					return changed
				}
				attemptID, pending = key, item
			}
		}
		pr := e.prs[pending.key]
		if attemptID == "" || pr == nil || pr.publishing || !strings.EqualFold(pending.head, head) ||
			!strings.EqualFold(pending.account, login) || pr.obs != nil && !strings.EqualFold(pr.obs.HeadSHA, head) {
			return changed
		}
		draft, err := e.book.LoadDraft(id)
		if err != nil {
			return err
		}
		if draft.Status != store.DraftOpen || draft.Posting || draft.PublishIntent != nil || draft.Posted != nil || draft.Reply != nil ||
			!strings.EqualFold(draft.HeadSHA, head) || state.NewPRKey(draft.Owner, draft.Repo, draft.Number) != pending.key {
			return changed
		}
		// Replay restores only deferred records. Never acknowledge the transfer
		// before the terminal event is durable, even if the process exits now.
		pub := state.Publication{Status: "skipped", Reason: ReasonManualTakeover}
		if err := e.appendPublication(attemptID, id, pub); err != nil {
			return err
		}
		delete(e.deferred, attemptID)
		e.applyPublication(pr, attemptID, pub)
		e.publishSnapshot("")
		return nil
	})
}
