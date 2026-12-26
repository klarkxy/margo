package engine

import (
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

// The actor only queues work. Coalesce observations received in a poll and
// serialize scans. An empty current head without a finish means confirmed
// closure. A finish applies only to its own revision, even after a force push.
func (e *Engine) pruneCheckpoints(key state.PRKey, current, finished string) {
	provider, ok := e.executor.(interface {
		checkpointStore() *review.CheckpointStore
	})
	if !ok {
		return
	}
	gc := &e.checkpointGC
	gc.mu.Lock()
	defer gc.mu.Unlock()
	if gc.pending == nil {
		gc.pending = make(map[string]checkpointEvent)
	}
	pr := key.String()
	event := gc.pending[pr]
	// File modification times use the filesystem clock, not the policy clock.
	now := time.Now()
	if finished == "" {
		event.current, event.observed = current, now
	} else {
		if event.finished == nil {
			event.finished = make(map[string]time.Time)
		}
		event.finished[strings.ToLower(finished)] = now
	}
	gc.pending[pr] = event
	if gc.running {
		return
	}
	gc.running = true
	s := provider.checkpointStore()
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
				if !event.observed.IsZero() && !modified.After(event.observed) && !strings.EqualFold(event.current, head) {
					return true
				}
				when, done := event.finished[strings.ToLower(head)]
				return done && !modified.After(when)
			})
			if err != nil {
				e.logf("prune review checkpoints: %v", err)
			}
		}
	}()
}
