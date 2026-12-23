package review

import (
	"context"
	"slices"
	"sync"
	"time"
)

const (
	defaultPeerWrapUpRatio        = 2.0
	defaultPeerWrapUpMinElapsed   = 60 * time.Second
	defaultPeerWrapUpPollInterval = 5 * time.Second
	defaultPeerWrapUpMessage      = "Sibling reviewers have already finished. Wrap up your remaining checks and return your final JSON soon; avoid starting broad new searches."
)

type peerWrapUpConfig struct {
	Total        int
	Ratio        float64
	MinElapsed   time.Duration
	PollInterval time.Duration
	Message      string
}

type peerWorkerState struct {
	started  time.Time
	finished bool
	duration time.Duration
	nudged   bool
	ch       chan string
}

// peerWrapUpCoordinator monitors active sibling direction reviewers and sends
// a single non-blocking soft wrap-up reminder to stragglers once a majority of
// siblings have completed and the straggler exceeds max(Ratio*median, MinElapsed).
type peerWrapUpCoordinator struct {
	mu           sync.Mutex
	workers      []peerWorkerState
	ratio        float64
	minElapsed   time.Duration
	pollInterval time.Duration
	message      string
	stopCh       chan struct{}
	doneCh       chan struct{}
	closeOnce    sync.Once
}

func newPeerWrapUpCoordinator(ctx context.Context, cfg peerWrapUpConfig) *peerWrapUpCoordinator {
	if cfg.Total <= 1 {
		return nil
	}
	ratio := cfg.Ratio
	if ratio <= 0 {
		ratio = defaultPeerWrapUpRatio
	}
	minElapsed := cfg.MinElapsed
	if minElapsed <= 0 {
		minElapsed = defaultPeerWrapUpMinElapsed
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPeerWrapUpPollInterval
	}
	msg := cfg.Message
	if msg == "" {
		msg = defaultPeerWrapUpMessage
	}
	workers := make([]peerWorkerState, cfg.Total)
	for i := range workers {
		workers[i].ch = make(chan string, 1)
	}
	c := &peerWrapUpCoordinator{
		workers:      workers,
		ratio:        ratio,
		minElapsed:   minElapsed,
		pollInterval: pollInterval,
		message:      msg,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	go c.loop(ctx)
	return c
}

func (c *peerWrapUpCoordinator) Signal(idx int) <-chan string {
	if c == nil || idx < 0 || idx >= len(c.workers) {
		return nil
	}
	return c.workers[idx].ch
}

func (c *peerWrapUpCoordinator) MarkStarted(idx int) {
	if c == nil || idx < 0 || idx >= len(c.workers) {
		return
	}
	now := time.Now()
	c.mu.Lock()
	if c.workers[idx].started.IsZero() {
		c.workers[idx].started = now
	}
	c.mu.Unlock()
}

func (c *peerWrapUpCoordinator) MarkFinished(idx int) {
	if c == nil || idx < 0 || idx >= len(c.workers) {
		return
	}
	now := time.Now()
	c.mu.Lock()
	w := &c.workers[idx]
	if !w.finished {
		w.finished = true
		if !w.started.IsZero() {
			w.duration = now.Sub(w.started)
		}
	}
	c.evaluateLocked(now)
	c.mu.Unlock()
}

func (c *peerWrapUpCoordinator) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		close(c.stopCh)
	})
	<-c.doneCh
}

func (c *peerWrapUpCoordinator) loop(ctx context.Context) {
	defer close(c.doneCh)
	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			c.mu.Lock()
			c.evaluateLocked(now)
			c.mu.Unlock()
		}
	}
}

func (c *peerWrapUpCoordinator) evaluateLocked(now time.Time) {
	total := len(c.workers)
	minFinished := max(1, (total+1)/2)
	var doneDurations []time.Duration
	for i := range c.workers {
		if c.workers[i].finished {
			doneDurations = append(doneDurations, c.workers[i].duration)
		}
	}
	if len(doneDurations) < minFinished {
		return
	}
	slices.Sort(doneDurations)
	mid := len(doneDurations) / 2
	median := doneDurations[mid]
	if len(doneDurations)%2 == 0 {
		median = (doneDurations[mid-1] + doneDurations[mid]) / 2
	}
	threshold := max(time.Duration(float64(median)*c.ratio), c.minElapsed)
	for i := range c.workers {
		w := &c.workers[i]
		if w.started.IsZero() || w.finished || w.nudged {
			continue
		}
		if now.Sub(w.started) >= threshold {
			w.nudged = true
			select {
			case w.ch <- c.message:
			default:
			}
		}
	}
}
