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

	defaultSoftOutputFraction      = 0.75
	defaultSoftTimeFraction        = 0.75
	defaultSoftBudgetWrapUpMessage = "The review is approaching its output-token budget. Finish your current verification and return your final JSON findings now; avoid starting broad new searches."
	defaultSoftTimeWrapUpMessage   = "The review is approaching its time budget. Finish your current verification and return your final JSON findings now; avoid starting broad new searches."
)

type peerWrapUpConfig struct {
	Total        int
	Ratio        float64
	MinElapsed   time.Duration
	PollInterval time.Duration
	Message      string

	SoftOutputTokenBudget int
	SoftOutputFraction    float64
	OutputTokens          func() int
	BudgetMessage         string

	RemainingTime    func() (remaining time.Duration, total time.Duration, ok bool)
	SoftTimeFraction float64
	TimeMessage      string
}

type peerWorkerState struct {
	started  time.Time
	finished bool
	duration time.Duration
	nudged   bool
	ch       chan string
}

// peerWrapUpCoordinator monitors active direction reviewers and sends a single
// non-blocking soft wrap-up reminder when either:
//  1. the review reaches the soft output-token or soft time budget threshold, or
//  2. a majority of sibling directions have completed and a straggler exceeds
//     max(Ratio*median, MinElapsed).
type peerWrapUpCoordinator struct {
	mu                  sync.Mutex
	workers             []peerWorkerState
	ratio               float64
	minElapsed          time.Duration
	pollInterval        time.Duration
	message             string
	softOutputThreshold int
	outputTokens        func() int
	budgetMessage       string
	remainingTime       func() (time.Duration, time.Duration, bool)
	softTimeFraction    float64
	timeMessage         string
	stopCh              chan struct{}
	doneCh              chan struct{}
	closeOnce           sync.Once
}

func newPeerWrapUpCoordinator(ctx context.Context, cfg peerWrapUpConfig) *peerWrapUpCoordinator {
	hasOutputBudget := cfg.SoftOutputTokenBudget > 0 && cfg.OutputTokens != nil
	hasTimeBudget := cfg.RemainingTime != nil
	hasReviewBudget := hasOutputBudget || hasTimeBudget
	if cfg.Total <= 0 || (cfg.Total <= 1 && !hasReviewBudget) {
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
		if hasTimeBudget {
			if _, total, ok := cfg.RemainingTime(); ok && total > 0 {
				if scaled := total / 20; scaled < pollInterval {
					pollInterval = max(25*time.Millisecond, scaled)
				}
			}
		}
	}
	msg := cfg.Message
	if msg == "" {
		msg = defaultPeerWrapUpMessage
	}
	outFrac := cfg.SoftOutputFraction
	if outFrac <= 0 || outFrac >= 1 {
		outFrac = defaultSoftOutputFraction
	}
	softOutputThreshold := 0
	if hasOutputBudget {
		softOutputThreshold = max(1, int(float64(cfg.SoftOutputTokenBudget)*outFrac))
	}
	budgetMsg := cfg.BudgetMessage
	if budgetMsg == "" {
		budgetMsg = defaultSoftBudgetWrapUpMessage
	}
	timeFrac := cfg.SoftTimeFraction
	if timeFrac <= 0 || timeFrac >= 1 {
		timeFrac = defaultSoftTimeFraction
	}
	timeMsg := cfg.TimeMessage
	if timeMsg == "" {
		timeMsg = defaultSoftTimeWrapUpMessage
	}
	workers := make([]peerWorkerState, cfg.Total)
	for i := range workers {
		workers[i].ch = make(chan string, 1)
	}
	c := &peerWrapUpCoordinator{
		workers:             workers,
		ratio:               ratio,
		minElapsed:          minElapsed,
		pollInterval:        pollInterval,
		message:             msg,
		softOutputThreshold: softOutputThreshold,
		outputTokens:        cfg.OutputTokens,
		budgetMessage:       budgetMsg,
		remainingTime:       cfg.RemainingTime,
		softTimeFraction:    timeFrac,
		timeMessage:         timeMsg,
		stopCh:              make(chan struct{}),
		doneCh:              make(chan struct{}),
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
	c.evaluateLocked(now)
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

// NotifyBudget re-evaluates review-wide soft output-token and time thresholds
// immediately (without waiting for the periodic poll ticker).
func (c *peerWrapUpCoordinator) NotifyBudget() {
	if c == nil {
		return
	}
	now := time.Now()
	c.mu.Lock()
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

func (c *peerWrapUpCoordinator) nudgeAllActiveLocked(msg string) {
	for i := range c.workers {
		w := &c.workers[i]
		if w.started.IsZero() || w.finished || w.nudged {
			continue
		}
		w.nudged = true
		select {
		case w.ch <- msg:
		default:
		}
	}
}

func (c *peerWrapUpCoordinator) evaluateLocked(now time.Time) {
	if c.softOutputThreshold > 0 && c.outputTokens != nil && c.outputTokens() >= c.softOutputThreshold {
		c.nudgeAllActiveLocked(c.budgetMessage)
		return
	}
	if c.remainingTime != nil {
		if rem, total, ok := c.remainingTime(); ok && total > 0 {
			remainingCutoff := time.Duration(float64(total) * (1.0 - c.softTimeFraction))
			if rem <= remainingCutoff {
				c.nudgeAllActiveLocked(c.timeMessage)
				return
			}
		}
	}
	total := len(c.workers)
	if total <= 1 {
		return
	}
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
