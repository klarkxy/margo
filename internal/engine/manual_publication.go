package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const ReasonManualTakeover = "manual_takeover"

// Journal files are scanned by UTC month. If the clock moved backwards
// across a month boundary, the withdrawal can be read before its old hold.
// A later manual receipt still supersedes the withdrawal.
func replayPublication(prev, next *state.Publication) *state.Publication {
	if prev != nil && prev.Reason == ReasonManualTakeover && next != nil && next.Status == PublicationDeferred {
		return prev
	}
	return next
}

// A draft with more than one owner cannot be withdrawn as a single item.
func (e *Engine) deferredOwners() map[string]string {
	owners := make(map[string]string, len(e.deferred))
	for attemptID, d := range e.deferred {
		if _, exists := owners[d.draftID]; exists || attemptID == d.draftID {
			owners[d.draftID] = ""
		} else {
			owners[d.draftID] = attemptID
		}
	}
	return owners
}

// Actor only. Both the draft list and the action use the current queue,
// account and PR, even when the last journal entry still says deferred.
func (e *Engine) takeoverCandidate(id, attemptID string) (deferredPublication, bool) {
	d, found := e.deferred[attemptID]
	pr := e.prs[d.key]
	return d, found && id != "" && attemptID != "" && attemptID == e.lastByDraft[id] &&
		!e.shutdown && !e.recoveryFailed && pr != nil && !pr.publishing && d.head != "" &&
		d.account != "" && strings.EqualFold(d.account, e.publishAccount()) &&
		(pr.obs == nil || strings.EqualFold(pr.obs.HeadSHA, d.head))
}

// TakeOverDraft only withdraws this deferred review. Dispatch and withdrawal
// share the engine actor. Once dispatch wins, the UI must refresh instead of
// promising that a local selection can change an in-flight publication.
func (e *Engine) TakeOverDraft(ctx context.Context, id, head, login string) error {
	return e.call(ctx, func() error {
		changed := fmt.Errorf("%w: deferred publication changed; refresh the draft", runner.ErrRefused)
		attemptID := e.deferredOwners()[id]
		pending, ok := e.takeoverCandidate(id, attemptID)
		if !ok || !strings.EqualFold(pending.head, head) || !strings.EqualFold(pending.account, login) {
			return changed
		}
		// Legacy attempts may carry their only owner in the deferred event.
		// Keep that verified account when the withdrawal replaces the event.
		pub := state.Publication{Status: "skipped", Reason: ReasonManualTakeover, Account: pending.account}
		ev := state.AttemptEvent{Ev: state.EvPublished, ID: attemptID, At: e.clock.Now(), DraftID: id, Publish: &pub}
		if err := e.book.RecordDraftTakeover(pending.key, head, ev); err != nil {
			if errors.Is(err, store.ErrDraftBusy) {
				return changed
			}
			return err
		}
		delete(e.deferred, attemptID)
		e.applyPublication(e.prs[pending.key], attemptID, pub)
		e.publishSnapshot("")
		return nil
	})
}
