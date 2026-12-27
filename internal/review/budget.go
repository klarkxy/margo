package review

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type reviewStage string

const (
	stageSurvey             reviewStage = "survey"
	stagePlanner            reviewStage = "planner"
	stageAssessment         reviewStage = "assessment"
	stageConservativeFilter reviewStage = "conservative-filter"
	stageReviewer           reviewStage = "reviewer"
	stageRecheck            reviewStage = "recheck"

	defaultSurveyMaxTurns    = 60
	defaultDirectionMaxTurns = 45
)

// defaultStageEffort returns the stage-tiered reasoning effort used when the
// caller/config did not specify an explicit effort override.
func defaultStageEffort(stage reviewStage, intensity string) string {
	switch stage {
	case stageSurvey, stageAssessment, stageConservativeFilter:
		return "low"
	case stagePlanner:
		return "medium"
	case stageReviewer, stageRecheck:
		if strings.EqualFold(strings.TrimSpace(intensity), store.IntensityHeavy) {
			return "high"
		}
		return "medium"
	default:
		return "medium"
	}
}

// resolveStageEffort preserves any explicit effort override (from CLI flag,
// route, repo, person, pool, model, or config) and falls back to the
// stage-tiered default only when explicitEffort is unset/empty.
func resolveStageEffort(explicitEffort string, stage reviewStage, intensity string) string {
	if trimmed := strings.TrimSpace(explicitEffort); trimmed != "" {
		return trimmed
	}
	return defaultStageEffort(stage, intensity)
}

type reviewScaleBudget struct {
	Tier                 string
	MaxDirections        int
	SurveyMaxTurns       int
	DirectionMaxTurns    int
	SoftOutputTokenLimit int
}

// A direction can spend at most 48k output or reasoning tokens before
// the 75% reminder. Shorter tasks retain their lower thresholds.
func (b reviewScaleBudget) DirectionOutputBudget() int {
	return min(64_000, b.SoftOutputTokenLimit)
}

func diffScaleMetrics(input *source.ReviewInput) (reviewedFiles int, changedLines int) {
	if input == nil || input.Diff == nil {
		return 0, 0
	}
	for _, f := range input.Diff.Reviewed() {
		if f == nil {
			continue
		}
		reviewedFiles++
		changedLines += f.Added + f.Deleted
	}
	return reviewedFiles, changedLines
}

// reviewScaleBudgetFor adapts maxDirections, survey/direction turn caps, and
// the soft output-token budget to diff size and review intensity.
func reviewScaleBudgetFor(input *source.ReviewInput, intensity string) reviewScaleBudget {
	files, lines := diffScaleMetrics(input)
	return reviewScaleBudgetForSize(files, lines, intensity)
}

// DirectionLimitRange describes the smallest and largest direction caps
// across diff sizes for the given intensity. Individual plans can use fewer.
func DirectionLimitRange(intensity string) (int, int) {
	return reviewScaleBudgetForSize(0, 0, intensity).MaxDirections, reviewScaleBudgetForSize(math.MaxInt, math.MaxInt, intensity).MaxDirections
}

func reviewScaleBudgetForSize(files, lines int, intensity string) reviewScaleBudget {
	normIntensity := strings.ToLower(strings.TrimSpace(intensity))

	var b reviewScaleBudget
	switch {
	case lines <= 100 && files <= 3:
		b = reviewScaleBudget{
			Tier:                 "small",
			MaxDirections:        3,
			SurveyMaxTurns:       12,
			DirectionMaxTurns:    16,
			SoftOutputTokenLimit: 24_000,
		}
	case lines <= 400 && files <= 10:
		b = reviewScaleBudget{
			Tier:                 "medium",
			MaxDirections:        5,
			SurveyMaxTurns:       20,
			DirectionMaxTurns:    24,
			SoftOutputTokenLimit: 48_000,
		}
	case lines <= 1200 && files <= 25:
		b = reviewScaleBudget{
			Tier:                 "large",
			MaxDirections:        6,
			SurveyMaxTurns:       30,
			DirectionMaxTurns:    35,
			SoftOutputTokenLimit: 80_000,
		}
	default:
		b = reviewScaleBudget{
			Tier:                 "xlarge",
			MaxDirections:        8,
			SurveyMaxTurns:       40,
			DirectionMaxTurns:    45,
			SoftOutputTokenLimit: 120_000,
		}
	}

	switch normIntensity {
	case store.IntensityMedium:
		switch b.Tier {
		case "small":
			b.MaxDirections = 4
			b.SurveyMaxTurns = 16
			b.DirectionMaxTurns = 22
			b.SoftOutputTokenLimit = 36_000
		case "medium":
			b.MaxDirections = 6
			b.SurveyMaxTurns = 26
			b.DirectionMaxTurns = 32
			b.SoftOutputTokenLimit = 64_000
		case "large":
			b.MaxDirections = 9
			b.SurveyMaxTurns = 40
			b.DirectionMaxTurns = 45
			b.SoftOutputTokenLimit = 100_000
		default:
			b.MaxDirections = 12
			b.SurveyMaxTurns = 50
			b.DirectionMaxTurns = 45
			b.SoftOutputTokenLimit = 150_000
		}
	case store.IntensityHeavy:
		switch b.Tier {
		case "small":
			b.MaxDirections = 6
			b.SurveyMaxTurns = 24
			b.DirectionMaxTurns = 30
			b.SoftOutputTokenLimit = 60_000
		case "medium":
			b.MaxDirections = 8
			b.SurveyMaxTurns = 36
			b.DirectionMaxTurns = 40
			b.SoftOutputTokenLimit = 100_000
		case "large":
			b.MaxDirections = 12
			b.SurveyMaxTurns = 50
			b.DirectionMaxTurns = 45
			b.SoftOutputTokenLimit = 160_000
		default:
			b.MaxDirections = 12
			b.SurveyMaxTurns = 60
			b.DirectionMaxTurns = 45
			b.SoftOutputTokenLimit = 220_000
		}
	}
	if b.MaxDirections < minDirections {
		b.MaxDirections = minDirections
	}
	if b.MaxDirections > maxDirections {
		b.MaxDirections = maxDirections
	}
	return b
}

func usageOutputTokens(u llm.Usage) int {
	return u.BudgetOutputTokens()
}

// softBudgetTracker accumulates review-wide output tokens across all live
// stages/turns and notifies registered wrap-up coordinators immediately.
type softBudgetTracker struct {
	outputTokens atomic.Int64
	mu           sync.Mutex
	onUpdate     []func()
}

func newSoftBudgetTracker() *softBudgetTracker {
	return &softBudgetTracker{}
}

func (t *softBudgetTracker) AddUsage(u llm.Usage) {
	if t == nil {
		return
	}
	if out := usageOutputTokens(u); out > 0 {
		t.outputTokens.Add(int64(out))
	}
	t.mu.Lock()
	listeners := append([]func(){}, t.onUpdate...)
	t.mu.Unlock()
	for _, fn := range listeners {
		fn()
	}
}

func (t *softBudgetTracker) OutputTokens() int {
	if t == nil {
		return 0
	}
	return int(t.outputTokens.Load())
}

func (t *softBudgetTracker) OnUpdate(fn func()) {
	if t == nil || fn == nil {
		return
	}
	t.mu.Lock()
	t.onUpdate = append(t.onUpdate, fn)
	t.mu.Unlock()
}

func wrapLiveEventWithBudget(next func(agent.LiveEvent), tracker *softBudgetTracker) func(agent.LiveEvent) {
	if tracker == nil {
		return next
	}
	return func(ev agent.LiveEvent) {
		if next != nil {
			next(ev)
		}
		if (ev.Kind == agent.LiveEventTurnDone || ev.Kind == agent.LiveEventFailedUsage) && ev.Usage != nil {
			tracker.AddUsage(*ev.Usage)
		}
	}
}

var ErrReviewTimeout = errors.New("review timeout")

// reviewTimeoutError names a cancellation caused by the review time budget. It
// wraps ErrReviewTimeout without context.Canceled, so failure records and
// policy.ClassifyError both read it as a timeout instead of a manual stop.
type reviewTimeoutError struct{ timeout time.Duration }

func (e *reviewTimeoutError) Error() string {
	if e.timeout == 0 {
		return "service review timed out before a worker became available"
	}
	return fmt.Sprintf("timed out after %s of active review time", e.timeout)
}

func (e *reviewTimeoutError) Unwrap() error { return ErrReviewTimeout }

// timeoutError rewrites err when the review time budget stopped the agent that
// returned it. A cancellation that came from the caller keeps its original
// error, even when the budget timer fired at the same moment.
func timeoutError(ctx context.Context, err error, timeout time.Duration) error {
	if err == nil || !errors.Is(err, context.Canceled) || !errors.Is(context.Cause(ctx), ErrReviewTimeout) {
		return err
	}
	budget, _ := ctx.Value(budgetKey{}).(*timeBudget)
	if budget != nil && budget.parent.Err() != nil {
		return err
	}
	return &reviewTimeoutError{timeout: budget.limit(timeout)}
}

type budgetKey struct{}

type timeBudget struct {
	mu        sync.Mutex
	parent    context.Context
	timeout   time.Duration
	jobWindow func() time.Duration
	active    int
	elapsed   time.Duration
	since     time.Time
	timer     *time.Timer
	deadline  time.Time
	expired   bool
	closed    bool
	cancel    context.CancelCauseFunc
}

func newTimeBudget(parent context.Context, timeout time.Duration, cancel context.CancelCauseFunc) *timeBudget {
	return &timeBudget{parent: parent, timeout: timeout, cancel: cancel}
}

// Use one timer for the entire review. When the last active slot is
// released, only the service deadline can expire. A newly occupied slot
// recalculates the cap against the remaining job time.
func (b *timeBudget) reserveJobTime(window func() time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.jobWindow = window
	b.armLocked(window())
}

func (b *timeBudget) armLocked(delay time.Duration) {
	if b.timer != nil {
		b.timer.Stop()
	}
	b.deadline = time.Now().Add(delay)
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		// Stop may race a callback already waiting for this lock.
		if b.timer == t {
			b.expireLocked()
		}
	})
	b.timer = t
}

func (b *timeBudget) limit(fallback time.Duration) time.Duration {
	if b == nil || b.jobWindow == nil {
		return fallback
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.timeout
}

// A due callback can be waiting for this mutex. Settle the old interval
// before changing its occupancy or replacing its timer.
func (b *timeBudget) checkDeadlineLocked() {
	if b.timer != nil && !time.Now().Before(b.deadline) {
		b.expireLocked()
	}
}

func (b *timeBudget) start() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checkDeadlineLocked()
	if b.expired || b.closed {
		return false
	}
	b.active++
	if b.active == 1 {
		b.since = time.Now()
		remaining := b.timeout - b.elapsed
		if b.jobWindow != nil {
			// A wait costs no active time, but the job deadline kept moving
			// closer. Never return time spent by earlier workers or passes.
			remaining = min(remaining, b.jobWindow())
			b.timeout = b.elapsed + remaining
		}
		if remaining <= 0 {
			b.expireLocked()
			b.active--
			return false
		}
		b.armLocked(remaining)
	}
	return true
}

func (b *timeBudget) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active <= 0 {
		return
	}
	b.checkDeadlineLocked()
	b.active--
	if b.active == 0 {
		b.elapsed += time.Since(b.since)
		if b.jobWindow != nil && !b.expired && !b.closed {
			b.armLocked(b.jobWindow())
		} else if b.timer != nil {
			b.timer.Stop()
			b.timer = nil
		}
	}
}

func (b *timeBudget) fire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expireLocked()
}

func (b *timeBudget) expireLocked() {
	if b.expired || b.closed {
		return
	}
	if b.active == 0 && b.jobWindow != nil {
		// We ran out of wall time waiting for a slot. Only charge work
		// that actually ran, even if this was the first acquisition.
		b.timeout = b.elapsed
	}
	b.expired = true
	b.cancel(ErrReviewTimeout)
}

func (b *timeBudget) fired() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.expired
}

func (b *timeBudget) remaining() (time.Duration, time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timeout <= 0 {
		return 0, 0, false
	}
	if b.expired {
		return 0, b.timeout, true
	}
	elapsed := b.elapsed
	if b.active > 0 {
		elapsed += time.Since(b.since)
	}
	rem := b.timeout - elapsed
	if rem < 0 {
		rem = 0
	}
	return rem, b.timeout, true
}

func (b *timeBudget) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}
