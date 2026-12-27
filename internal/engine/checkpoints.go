package engine

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
)

// Resolve the same store as runner.ExecuteReview, including injected stores.
func (x RunnerExecutor) checkpointStore() *review.CheckpointStore {
	if x.Checkpoints != nil {
		return x.Checkpoints
	}
	s, _ := review.NewDefaultCheckpointStore()
	return s
}

type checkpointCleanup struct {
	mu      sync.Mutex
	pending map[string]checkpointEvent
	running bool
}

type checkpointEvent struct {
	observed time.Time
	current  string
	finished map[string]time.Time
}

// Coalesce observations and serialize scans. An empty current head without
// a finish means confirmed closure. A finish applies only to its revision.
func (e *Engine) observeCheckpointHead(key state.PRKey, current string) {
	cutoff := time.Now()
	if ra := e.prs[key].running; ra != nil && ra.obsoleteAt.IsZero() && (current == "" || !strings.EqualFold(current, ra.attempt.Head)) {
		ra.obsoleteAt = cutoff
	}
	_ = e.queueCheckpointCleanup(key, current, "", false, cutoff)
}

// Older attempts can journal the scheduled head even when preparation read
// another revision. The saved draft is authoritative for both live and
// replayed finishes. Never acknowledge a finish without its durable cutoff.
func (e *Engine) finishDraftCheckpoint(key state.PRKey, ev state.AttemptEvent) error {
	draft, err := e.book.LoadDraft(ev.DraftID)
	if err != nil {
		return err
	}
	if draft.Reply != nil || state.NewPRKey(draft.Owner, draft.Repo, draft.Number) != key || strings.TrimSpace(draft.HeadSHA) == "" || ev.At.IsZero() {
		return errors.New("cannot verify checkpoint finish identity or time")
	}
	return e.queueCheckpointCleanup(key, "", draft.HeadSHA, true, ev.At)
}

func (e *Engine) queueCheckpointCleanup(key state.PRKey, current, finished string, durable bool, cutoff time.Time) error {
	provider, ok := e.executor.(interface {
		checkpointStore() *review.CheckpointStore
	})
	if !ok {
		return nil
	}
	s := provider.checkpointStore()
	if s == nil {
		return errors.New("checkpoint store unavailable")
	}
	pr := key.String()
	// Recovery replays the original finish time. A later checkpoint can
	// already belong to a different review of the same revision.
	if durable {
		if err := s.RecordFinish(pr, finished, cutoff); err != nil {
			return err
		}
	}
	gc := &e.checkpointGC
	gc.mu.Lock()
	defer gc.mu.Unlock()
	if gc.pending == nil {
		gc.pending = make(map[string]checkpointEvent)
	}
	event := gc.pending[pr]
	if finished == "" {
		event.current, event.observed = current, cutoff
	} else {
		if event.finished == nil {
			event.finished = make(map[string]time.Time)
		}
		head := strings.ToLower(finished)
		if cutoff.After(event.finished[head]) {
			event.finished[head] = cutoff
		}
	}
	gc.pending[pr] = event
	if gc.running {
		return nil
	}
	gc.running = true
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		for {
			gc.mu.Lock()
			batch := gc.pending
			gc.pending = nil
			if len(batch) == 0 {
				gc.running = false
				gc.mu.Unlock()
				return
			}
			gc.mu.Unlock()
			err := s.Prune(func(pr, head string, modified time.Time) bool {
				event, ok := batch[strings.ToLower(pr)]
				if !ok {
					return false
				}
				if !event.observed.IsZero() && modified.Before(event.observed) && !strings.EqualFold(event.current, head) {
					return true
				}
				when, done := event.finished[strings.ToLower(head)]
				return done && modified.Before(when)
			})
			if err != nil {
				e.logf("prune review checkpoints: %v", err)
			}
		}
	}()
	return nil
}
