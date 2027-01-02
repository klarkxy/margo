package engine

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (e *Engine) IsEndpointHealthy(endpoint string) bool {
	return e.healthyKey(e.breakerKey(endpoint))
}

func (e *Engine) recordEndpointAuth(key string, success bool) {
	if e.breakers.RecordAuthForPR(key, success, e.clock.Now(), "") {
		e.send(func() { e.decideAndDispatch(nil) })
	}
}

func (e *Engine) recordEndpointLimit(key string, err error) {
	if e.breakers.RecordLimitForPR(key, err, e.clock.Now(), "") {
		e.send(func() { e.decideAndDispatch(nil) })
	}
}

func (e *Engine) RecordEndpointFailure(endpoint string, err error) {
	e.recordFailureForKey(e.breakerKey(endpoint), err)
}

func (e *Engine) BeginHandoff(ctx context.Context) error {
	return e.BeginHandoffIf(ctx, nil)
}

func (e *Engine) breakerKeysForSelection(selection string) []string {
	selection = strings.TrimSpace(selection)
	if selection == "" {
		return []string{""}
	}
	candidates, _, _, err := store.ExpandModelCandidates(e.cfg, selection)
	if err != nil {
		return nil
	}
	for i, name := range candidates {
		candidates[i] = breakerKeyFor(e.cfg, name)
	}
	return candidates
}

func (e *Engine) breakerOpenUntilForSelection(selection string, now time.Time) time.Time {
	keys := e.breakerKeysForSelection(selection)
	if len(keys) == 0 {
		return time.Time{}
	}
	return e.breakers.OpenUntilForCandidates(keys, now)
}

func (e *Engine) RecheckByComment(ctx context.Context, key state.PRKey, id int64) (RecheckStatus, error) {
	return callActor(e, ctx, func() (RecheckStatus, error) {
		c := e.readClient()
		if c == nil || c.ViewerID(e.me) <= 0 {
			return RecheckStatus{}, os.ErrNotExist
		}
		viewer := c.ViewerID(e.me)
		b, err := followup.LoadInbox(e.store, c.BaseURL, viewer, key.FullName())
		if err != nil {
			return RecheckStatus{}, err
		}
		q, ok := b.Request(id)
		if !ok || q.PR != key {
			return RecheckStatus{}, os.ErrNotExist
		}
		return e.recheckStatus(q, viewer), nil
	})
}
