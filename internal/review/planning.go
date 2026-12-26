package review

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

// Tier is independent of intensity. Intensity still owns the hard cap.
func directionTarget(tier string, maxDirs int) string {
	low, high := 1, 2
	switch tier {
	case "medium":
		low, high = 2, 4
	case "large":
		low, high = 4, 8
	case "xlarge":
		low, high = 6, 10
	}
	return fmt.Sprintf("Aim for %d-%d directions for this %s change.", min(low, maxDirs), min(high, maxDirs), tier)
}

func undersplitPlan(b reviewScaleBudget, count int) bool {
	return b.Tier == "xlarge" && b.MaxDirections > 1 && count == 1
}

// A new plan can reuse the same d:N identifiers for entirely different work.
// Drop both completed and in-flight reviewers before any worker can resume.
func (c *checkpointCoordinator) validatePlanningState(b reviewScaleBudget) {
	if c == nil {
		return
	}
	c.mu.Lock()
	cp := &c.cp
	badSurvey := cp.SurveyDone && incompleteSurvey(cp.SurveyText, false)
	if !badSurvey && !undersplitPlan(b, len(cp.Directions)) && len(cp.Directions) <= b.MaxDirections {
		c.mu.Unlock()
		return
	}
	if badSurvey {
		cp.SurveyDone = false
		cp.SurveyEndpoint, cp.SurveyTask, cp.SurveyText = "", "", ""
		cp.SurveyMessages, cp.SurveyCache, cp.SurveyReport = nil, nil, nil
		delete(cp.InProgressAgents, "survey")
		// Rechecks can inherit the same damaged survey history.
		delete(cp.InProgressAgents, "recheck")
		cp.RecheckDone, cp.Rechecks, cp.RecheckReport = false, nil, nil
	}
	cp.Directions, cp.Assessment, cp.PlannerReport = nil, nil, nil
	cp.PlannerCold = false
	clear(cp.CompletedReviewers)
	delete(cp.InProgressAgents, "planner")
	for name := range cp.InProgressAgents {
		if strings.HasPrefix(name, "reviewer-d") {
			delete(cp.InProgressAgents, name)
		}
	}
	seq := c.markDirtyLocked()
	c.mu.Unlock()
	c.persist(seq)
}

// Only a failure from the planner's JSON validator qualifies for a general
// review. Empty or length-limited streams never reach that validator.
var errInvalidPlan = errors.New("invalid planner output")

func plannerFailure(ctx context.Context, tier string, err error) (fallback bool, failure error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var breaker *llm.StreamBreakerError
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrReviewTimeout) || errors.As(err, &breaker) || endpointBlocksFallback(err) ||
		llm.IsFailoverEligibleError(err) {
		return false, err
	}
	if tier == "small" || tier == "medium" {
		if errors.Is(err, errInvalidPlan) {
			return true, nil
		}
		return false, err
	}
	switch classifyFailure(err) {
	case store.FailureFormat, store.FailureTurnLimit, store.FailureBudget:
		return false, &IncompleteRetryableError{FailedAgents: []string{"planner"}, Cause: err}
	}
	return false, err
}
