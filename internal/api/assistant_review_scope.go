package api

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// The active client can switch before discovery replaces its snapshot.
// Recheck the local identity after the journal and book reads.
func (b *apiAssistantBackend) reviewResult(snap *engine.Snapshot, result any) (any, error) {
	h := b.h
	// Compare the watcher and identity cache against the same client.
	// Account changes replace the client before updating discovery.
	h.githubMu.RLock()
	defer h.githubMu.RUnlock()
	switched := !strings.EqualFold(snap.Me, h.engine.Snapshot().Me)
	if w, ok := h.watcher.(*watch.Watcher); ok {
		switched = switched || h.github == nil && snap.Me != "" || w.GitHub() != h.github ||
			!strings.EqualFold(w.DiscoveryLogin(), snap.Me) || w.DiscoveryIdentityExpired()
	}
	if switched ||
		h.github != nil && h.github.User != "" && !strings.EqualFold(snap.Me, h.github.User) ||
		h.identityCache.matches(h.github) && !strings.EqualFold(snap.Me, h.identityCache.login) {
		return nil, errors.New("review identity changed")
	}
	return result, nil
}

// As in the workbench, explicit attribution covers manual reviews outside
// discovery. For legacy history the assistant needs positive read evidence
// from this login's inventory. Shared open work alone never supplies it.
type assistantReviewScope struct {
	login    string
	readable map[string]bool
}

func assistantReviews(snap *engine.Snapshot) assistantReviewScope {
	s := assistantReviewScope{login: strings.TrimSpace(snap.Me)}
	inv := snap.Watch
	if s.login == "" || inv.InventoryVersion == "" || !strings.EqualFold(s.login, inv.Login) {
		return s
	}
	s.readable = make(map[string]bool, len(inv.Repos))
	for _, r := range inv.Repos {
		if r.Scan == "blocked" || slices.Contains(r.Sources, "blocked") {
			continue
		}
		switch r.ReadPulls {
		case string(gh.AccessAvailable), "ok":
			s.readable[store.RepoKey(r.Name)] = true
		case "", string(gh.AccessUndetermined):
			s.readable[store.RepoKey(r.Name)] = slices.Contains(r.Sources, "owner") &&
				r.WriteReview != string(gh.AccessPending) && r.WriteReview != string(gh.AccessNoAccess)
		}
	}
	return s
}

func (s assistantReviewScope) allows(repo string, accounts ...string) bool {
	owned := false
	for _, account := range accounts {
		if account != "" {
			if !strings.EqualFold(s.login, account) {
				return false
			}
			owned = true
		}
	}
	return s.login != "" && (owned || s.readable[store.RepoKey(repo)])
}

func (s assistantReviewScope) attempt(at engine.AttemptView) bool {
	repo, _, ok := strings.Cut(at.PR, "#")
	var publisher string
	if at.Publish != nil {
		publisher = at.Publish.Account
		// A terminal skip can replace the only account on an older
		// deferred review. Repository visibility cannot recover its owner.
		if publisher == "" && at.ReviewLogin == "" &&
			(at.Publish.Reason == engine.ReasonAccountChanged || at.Publish.Reason == engine.ReasonAccountUnverified) {
			return false
		}
	}
	return ok && at.ID != "" && s.allows(repo, at.ReviewLogin, publisher)
}

// A missing journal entry is not a legacy attempt. Validate the binding
// before loading the body from the shared book.
func (s assistantReviewScope) draft(at engine.DraftAttempt, key state.PRKey, id string) bool {
	return at.DraftID == id && IsReviewDraft(id, at.DraftKind) && strings.EqualFold(at.PR, key.String()) &&
		at.Head != "" && s.attempt(at.AttemptView)
}

func (b *apiAssistantBackend) reviewDrafts(ctx context.Context, s assistantReviewScope, key *state.PRKey) []store.DraftSummary {
	if b.h.engine.Book() == nil || s.login == "" {
		return nil
	}
	pending, _, _ := b.h.engine.Book().ListPendingDraftSummaries(0, 0, "")
	var ids []string
	for _, d := range pending {
		if key == nil || state.NewPRKey(d.Owner, d.Repo, d.Number) == *key {
			ids = append(ids, d.ID)
		}
	}
	byID := b.h.engine.AttemptsByDraftIDs(ctx, ids)
	if ctx.Err() != nil {
		return nil
	}
	return slices.DeleteFunc(pending, func(d store.DraftSummary) bool {
		at, ok := byID[d.ID]
		return !ok || !IsReviewDraft(d.ID, d.Kind) || !strings.EqualFold(at.Head, d.HeadSHA) ||
			!s.draft(at, state.NewPRKey(d.Owner, d.Repo, d.Number), d.ID)
	})
}

// A PR snapshot also embeds journal entries outside the paged timeline.
// Drop mixed decisions on a copy, without changing the engine snapshot.
func (s assistantReviewScope) pull(v engine.PRView, known bool) *engine.PRView {
	foreign := func(at *engine.AttemptView) bool {
		return at != nil && (!strings.EqualFold(at.PR, v.Key.String()) || !s.attempt(*at))
	}
	if foreign(v.Last) {
		v.Last = nil
	}
	if r := v.Request; r != nil && !s.allows(v.Key.FullName(), r.Account, r.BatchAccount, r.RetryAccount) {
		v.Request, v.Current = nil, nil
	}
	if foreign(v.Running) {
		v.Running, v.Current = nil, nil
	}
	if c := v.Current; c != nil && (foreign(c.Latest) || foreign(c.LastFailure)) {
		v.Current = nil
	}
	// The book's posted flag covers all users. Respect the engine's
	// unknown state when it has withheld another user's run decision.
	v.HasPostedDraft = nil
	if v.Current == nil || v.Current.State == "unknown" && v.Current.Reason == "" {
		v.Action, v.Reason, v.At = "", "", time.Time{}
	}
	if !known && !s.readable[store.RepoKey(v.Key.FullName())] && v.Last == nil && v.Running == nil && v.Request == nil &&
		(v.Current == nil || v.Current.Latest == nil && v.Current.LastFailure == nil) {
		return nil
	}
	return &v
}
