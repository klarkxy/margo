package review

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/store"
)

const (
	defaultPeerWrapUpRatio        = 2.0
	defaultPeerWrapUpMinElapsed   = 60 * time.Second
	defaultPeerWrapUpPollInterval = 5 * time.Second
	defaultPeerWrapUpMessage      = "Sibling reviewers have already finished. Wrap up your remaining checks and return your final JSON soon; avoid starting broad new searches."

	defaultSoftOutputFraction      = 0.75
	defaultSoftTimeFraction        = 0.75
	defaultSoftBudgetWrapUpMessage = "The review is approaching its output-token budget. Finish your current verification and return your final JSON findings now. Avoid starting broad new searches."
	directionOutputMessage         = "This direction is approaching its output-token budget, including reasoning. Finish your current check and return the verified findings as JSON now."
	defaultSoftTimeWrapUpMessage   = "The review is approaching its time budget. Finish your current verification and return your final JSON findings now; avoid starting broad new searches."
	recheckTimeMessage             = "The review is approaching its time budget. Finish verifying every prior finding and return the required JSON for all IDs with the required evidence. Avoid unrelated searches."
	legacyReviewerTurnMessage      = "You have used most of your turn budget for this direction. Finish your current verification and return your final JSON findings soon; avoid starting broad new searches."

	// Leave room for the survey answer, planner, reviewers and final checks.
	// The survey can still investigate an outstanding material question.
	surveyTimeFraction      = 0.25
	surveyTimeMessage       = "The survey has used a quarter of the review time. Summarize the facts and open questions now, with paths and line numbers. Use another tool only if a key fact is missing. Leave the remaining checks to the reviewers."
	legacySurveyTurnMessage = "The survey has used half its turns. Finish the shared map now. Return Purpose, Facts and Open questions as plain text. Hand off unresolved questions with exact locations instead of starting new searches."
	surveyTurnMessage       = "First survey reminder. Finish the shared map using the evidence already collected. Only batch one last set of reads if a missing fact would change the review plan. Hand off all other checks as Open questions with paths and line numbers."
	surveySecondTurnMessage = "Final survey reminder. Stop calling tools and return Purpose, Facts and Open questions now in plain text. Give reviewers the exact locations of unresolved checks. Use N/A if there are no open questions."
)

type peerWrapUpConfig struct {
	Total        int
	Ratio        float64
	MinElapsed   time.Duration
	PollInterval time.Duration
	Message      string

	SoftOutputTokenBudget int
	DirectionOutputBudget int
	SoftOutputFraction    float64
	OutputTokens          func() int
	BudgetMessage         string

	RemainingTime    func() (remaining time.Duration, total time.Duration, ok bool)
	SoftTimeFraction float64
	TimeMessage      string

	SurveyTurns store.TurnLimits
}

type peerWorkerState struct {
	started  time.Time
	finished bool
	duration time.Duration
	turns    int
	output   int
	sent     map[string]bool
	ch       chan agent.WrapUpHint
}

// The coordinator sends at most one non-blocking reminder per cause:
//  1. the review reaches the soft output-token or soft time budget threshold,
//  2. the survey reaches either of its two turn reminders, or
//  3. a majority of sibling directions have completed and a straggler exceeds
//     max(Ratio*median, MinElapsed).
type peerWrapUpCoordinator struct {
	mu                       sync.Mutex
	workers                  []peerWorkerState
	ratio                    float64
	minElapsed               time.Duration
	pollInterval             time.Duration
	message                  string
	softOutputThreshold      int
	directionOutputThreshold int
	outputTokens             func() int
	budgetMessage            string
	remainingTime            func() (time.Duration, time.Duration, bool)
	softTimeFraction         float64
	timeMessage              string
	surveyTurns              store.TurnLimits
	stopCh                   chan struct{}
	doneCh                   chan struct{}
	closeOnce                sync.Once
}

func newPeerWrapUpCoordinator(ctx context.Context, cfg peerWrapUpConfig) *peerWrapUpCoordinator {
	hasOutputBudget := cfg.SoftOutputTokenBudget > 0 && cfg.OutputTokens != nil
	hasTimeBudget := cfg.RemainingTime != nil
	hasReviewBudget := hasOutputBudget || hasTimeBudget || cfg.DirectionOutputBudget > 0 || cfg.SurveyTurns.Max > 0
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
	directionOutputThreshold := 0
	if cfg.DirectionOutputBudget > 0 {
		directionOutputThreshold = max(1, int(float64(cfg.DirectionOutputBudget)*outFrac))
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
		workers[i].ch = make(chan agent.WrapUpHint, 1)
		workers[i].sent = make(map[string]bool)
	}
	c := &peerWrapUpCoordinator{
		workers:                  workers,
		ratio:                    ratio,
		minElapsed:               minElapsed,
		pollInterval:             pollInterval,
		message:                  msg,
		softOutputThreshold:      softOutputThreshold,
		directionOutputThreshold: directionOutputThreshold,
		outputTokens:             cfg.OutputTokens,
		budgetMessage:            budgetMsg,
		remainingTime:            cfg.RemainingTime,
		softTimeFraction:         timeFrac,
		timeMessage:              timeMsg,
		surveyTurns:              cfg.SurveyTurns,
		stopCh:                   make(chan struct{}),
		doneCh:                   make(chan struct{}),
	}
	// A survey has one worker. Evaluate its deadline together with each
	// completed turn so a timer cannot queue a weaker hint ahead of a turn reminder.
	if cfg.SurveyTurns.Max > 0 {
		close(c.doneCh)
	} else {
		go c.loop(ctx)
	}
	return c
}

func (c *peerWrapUpCoordinator) Signal(idx int) <-chan agent.WrapUpHint {
	if c == nil || idx < 0 || idx >= len(c.workers) {
		return nil
	}
	return c.workers[idx].ch
}

func (c *peerWrapUpCoordinator) MarkStarted(idx int) {
	c.start(idx, nil)
}

// Seed only the worker whose checkpoint was accepted. Do this under the
// evaluation lock before polling, sibling completion or a budget update can
// enqueue a hint. Never replay prior usage into the review-wide tracker.
func (c *peerWrapUpCoordinator) start(idx int, resume *agent.TurnCheckpoint) {
	if c == nil || idx < 0 || idx >= len(c.workers) {
		return
	}
	now := time.Now()
	c.mu.Lock()
	w := &c.workers[idx]
	if w.started.IsZero() {
		clear(w.sent)
		if resume != nil {
			w.turns = resume.CompletedTurns
			w.output = resume.PriorBudgetOutput()
			for _, cause := range resume.WrapUpCauses {
				w.sent[cause] = true
			}
		} else {
			w.turns = 0
			w.output = 0
		}
		w.started = now
	}
	if c.surveyTurns.Max == 0 {
		c.evaluateLocked(now)
	}
	c.mu.Unlock()
}

// pauseForRetry stops periodic wrap-up nudges and drops any unread hint while
// a failed worker releases its slot and waits to restart. The next start() call
// re-seeds progress from either the accepted checkpoint or a clean slate.
func (c *peerWrapUpCoordinator) pauseForRetry(idx int) {
	if c == nil || idx < 0 || idx >= len(c.workers) {
		return
	}
	c.mu.Lock()
	w := &c.workers[idx]
	if !w.finished {
		w.started = time.Time{}
		select {
		case <-w.ch:
		default:
		}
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

// RecordTurn updates the completed turn count for worker idx and nudges it
// immediately if it has reached the soft per-direction turn threshold.
func (c *peerWrapUpCoordinator) RecordTurn(idx, turn int) {
	c.recordProgress(idx, turn, 0)
}

func (c *peerWrapUpCoordinator) observe(idx int, next func(agent.LiveEvent)) func(agent.LiveEvent) {
	if c == nil {
		return next
	}
	return func(ev agent.LiveEvent) {
		if next != nil {
			next(ev)
		}
		if ev.Kind != agent.LiveEventTurnDone && ev.Kind != agent.LiveEventFailedUsage {
			return
		}
		turn, output := 0, 0
		if ev.Kind == agent.LiveEventTurnDone {
			turn = ev.Turn
		}
		if ev.Usage != nil {
			output = usageOutputTokens(*ev.Usage)
		}
		c.recordProgress(idx, turn, output)
	}
}

// Failed streams can carry billed output without completing a turn.
func (c *peerWrapUpCoordinator) recordProgress(idx, turn, output int) {
	if c == nil || idx < 0 || idx >= len(c.workers) || (turn <= 0 && output <= 0) {
		return
	}
	now := time.Now()
	c.mu.Lock()
	if turn > c.workers[idx].turns {
		c.workers[idx].turns = turn
	}
	c.workers[idx].output += max(0, output)
	if turn > 0 || c.surveyTurns.Max == 0 {
		c.evaluateLocked(now)
	}
	c.mu.Unlock()
}

// The agent checks its hard deadline after tools, before reading hints.
// Allow one more verification round and a final answer at this worker's
// observed pace. A soft hint never disables tools or changes the deadline.
func (c *peerWrapUpCoordinator) afterTools(idx int, slowest time.Duration) {
	if c == nil || c.remainingTime == nil || idx < 0 || idx >= len(c.workers) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if rem, total, ok := c.remainingTime(); ok && total > 0 {
		hard := max(total/5, 2*slowest)
		soft := time.Duration(float64(total) * (1 - c.softTimeFraction))
		if rem <= max(soft, hard+2*slowest) {
			c.workers[idx].nudge("soft_time", c.timeMessage)
		}
	}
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

func (w *peerWorkerState) nudge(cause, msg string) {
	if w.started.IsZero() || w.finished || w.sent[cause] {
		return
	}
	select {
	case w.ch <- agent.WrapUpHint{Cause: cause, Text: msg}:
		w.sent[cause] = true
	default:
		// Retry this cause when the previous hint has been consumed.
	}
}

func (c *peerWrapUpCoordinator) evaluateLocked(now time.Time) {
	globalOutput := c.softOutputThreshold > 0 && c.outputTokens != nil && c.outputTokens() >= c.softOutputThreshold
	timeNear := false
	if c.remainingTime != nil {
		if rem, total, ok := c.remainingTime(); ok && total > 0 {
			remainingCutoff := time.Duration(float64(total) * (1.0 - c.softTimeFraction))
			timeNear = rem <= remainingCutoff
		}
	}
	for i := range c.workers {
		w := &c.workers[i]
		switch {
		case c.surveyTurns.Max > 0 && w.turns >= c.surveyTurns.SecondReminder:
			w.nudge("soft_turn_final", surveySecondTurnMessage)
		case c.surveyTurns.Max > 0 && w.turns >= c.surveyTurns.FirstReminder && !w.sent["soft_turn"]:
			w.nudge("soft_turn", surveyTurnMessage)
		case timeNear:
			w.nudge("soft_time", c.timeMessage)
		}
		if c.directionOutputThreshold > 0 && w.output >= c.directionOutputThreshold {
			w.nudge("soft_output", directionOutputMessage)
		} else if globalOutput {
			w.nudge("soft_output", c.budgetMessage)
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
		if now.Sub(w.started) >= threshold {
			w.nudge("peer_sibling", c.message)
		}
	}
}

const reviewerTurnMessage = "Review your progress on the assigned questions. Return the required JSON now if the evidence is sufficient, including an empty findings array when appropriate. Otherwise continue only with concrete checks that could change a finding. Batch missing reads and avoid repeating the survey."

func reviewerReminder(r store.ReviewerTurns) func(int) string {
	r = r.Resolved()
	return func(turn int) string {
		if turn >= r.FirstReminder && (turn-r.FirstReminder)%r.Interval == 0 {
			return reviewerTurnMessage
		}
		return ""
	}
}
