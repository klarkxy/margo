package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const (
	publicationDeferred  = "deferred"
	publicationAbandoned = "abandoned"
)

// deferredPublication is a succeeded watch review whose auto-post was blocked
// by a temporary hold. It stays pending until the hold clears or a terminal
// change makes the draft unpublishable.
type deferredPublication struct {
	key     state.PRKey
	draftID string
	head    string
	trigger policy.Trigger
}

// deferrableAutoPostReason reports whether a blocked auto-post can still
// happen once the block clears. Terminal answers (manual trigger, closed PR,
// unwatched scope, ineligible author, auto-post switched off) never become
// eligible by waiting.
func deferrableAutoPostReason(reason policy.Reason) bool {
	switch reason {
	case policy.ReasonPaused,
		policy.ReasonScanUnverified,
		policy.ReasonPartialDiscovery,
		policy.ReasonPersistenceFailed,
		policy.ReasonHeld,
		policy.ReasonAccessBlocked,
		policy.ReasonVerificationPending,
		policy.ReasonIdentityUnknown,
		policy.ReasonReviewersUnknown:
		return true
	}
	return false
}

func (e *Engine) deferredDrafts() map[string]deferredPublication {
	if e.deferred == nil {
		e.deferred = make(map[string]deferredPublication)
	}
	return e.deferred
}

// recordPublication journals a publication outcome and keeps the in-memory
// attempt view in step with the event stream.
func (e *Engine) recordPublication(pr *prState, attemptID, draftID string, publication state.Publication) {
	pev := state.AttemptEvent{
		Ev: state.EvPublished, ID: attemptID, At: e.clock.Now(),
		DraftID: draftID, Publish: &publication,
	}
	if err := e.store.AppendAttempt(pev); err != nil {
		e.logf("publish event %s: %v", attemptID, err)
	}
	if view, ok := e.attempts[attemptID]; ok {
		pub := publication
		view.Publish = &pub
	}
	if pr != nil {
		pr.dirty = true
	}
}

// deferAutoPost keeps a completed draft queued behind the hold that blocked
// its auto-post, with the reason recorded on the attempt.
func (e *Engine) deferAutoPost(pr *prState, attemptID, draftID, head string, trigger policy.Trigger, reason policy.Reason) {
	e.recordPublication(pr, attemptID, draftID, state.Publication{
		Status:   publicationDeferred,
		Warnings: []string{fmt.Sprintf("auto-post deferred: %s", reason)},
	})
	e.deferredDrafts()[attemptID] = deferredPublication{
		key: pr.key, draftID: draftID, head: head, trigger: trigger,
	}
	e.logf("attempt %s: auto-post deferred (%s)", attemptID, reason)
}

// retryDeferredPublications re-evaluates every deferred auto-post. A cleared
// hold publishes through the normal publisher; a terminal change abandons the
// draft with a recorded reason.
func (e *Engine) retryDeferredPublications(now time.Time) {
	if e.shutdown || e.recoveryFailed || len(e.deferred) == 0 {
		return
	}
	for _, id := range slices.Sorted(maps.Keys(e.deferred)) {
		d := e.deferred[id]
		pr := e.prs[d.key]
		if pr == nil || pr.publishing || pr.running != nil {
			continue
		}
		if pr.obs == nil {
			continue
		}
		if pr.obs.State == "closed" {
			e.abandonDeferred(pr, id, d, "pull request is closed")
			continue
		}
		if d.head != "" && !strings.EqualFold(pr.obs.HeadSHA, d.head) {
			e.abandonDeferred(pr, id, d, "head changed")
			continue
		}
		draft, err := e.book.LoadDraft(d.draftID)
		switch {
		case err != nil:
			e.abandonDeferred(pr, id, d, "draft is no longer available")
			continue
		case draft.PublishIntent != nil:
			e.abandonDeferred(pr, id, d, "draft is already being published")
			continue
		case draft.Status != store.DraftOpen:
			e.abandonDeferred(pr, id, d, "draft is "+draft.Status)
			continue
		}
		if !e.cfg.EffectiveAutoPost(d.key.FullName()) {
			e.abandonDeferred(pr, id, d, "auto-post is disabled for "+d.key.FullName())
			continue
		}
		ok, reason := policy.ShouldAutoPost(e.input(pr, now), d.trigger)
		if !ok {
			if deferrableAutoPostReason(reason) {
				continue
			}
			e.abandonDeferred(pr, id, d, "auto-post is no longer eligible: "+string(reason))
			continue
		}
		delete(e.deferred, id)
		e.startAutoPost(pr, id, d.draftID, d.trigger)
	}
}

func (e *Engine) abandonDeferred(pr *prState, id string, d deferredPublication, reason string) {
	delete(e.deferred, id)
	e.recordPublication(pr, id, d.draftID, state.Publication{
		Status:   publicationAbandoned,
		Warnings: []string{"auto-post abandoned: " + reason},
	})
	e.logf("attempt %s: auto-post abandoned (%s)", id, reason)
}

// restoreDeferredPublications rebuilds the pending set from the attempt event
// stream so a restart resumes deferred auto-posts.
func (e *Engine) restoreDeferredPublications() {
	for _, id := range e.order {
		view := e.attempts[id]
		if view == nil || view.Publish == nil || view.Publish.Status != publicationDeferred ||
			view.DraftID == "" || view.Trigger != policy.TriggerWatch {
			continue
		}
		key, err := state.ParsePRKey(view.PR)
		if err != nil {
			continue
		}
		e.deferredDrafts()[id] = deferredPublication{
			key: key, draftID: view.DraftID, head: view.Head, trigger: view.Trigger,
		}
	}
}
