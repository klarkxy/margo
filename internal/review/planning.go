package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

// Keep the original wording of the first copy. Ordinary plans can use
// names to distinguish checks with a shared focus. An xlarge plan must
// demonstrate independent work even when the names differ.
func distinctDirections(dirs []Direction, fileCount int, requireIndependent bool) []Direction {
	normalize := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	questions := func(items []string) []string {
		var sorted []string
		for _, s := range items {
			if s = normalize(s); s != "" {
				sorted = append(sorted, s)
			}
		}
		slices.Sort(sorted)
		return slices.Compact(sorted)
	}
	var work, distinct []Direction
	for _, d := range dirs {
		key := Direction{Focus: normalize(d.Focus), Questions: questions(d.Questions), Files: d.Files}
		if !requireIndependent {
			key.Name = normalize(d.Name)
		}
		// Listing the entire change is equivalent to an unscoped task.
		if len(key.Files) == fileCount {
			key.Files = nil
		}
		if strings.TrimSpace(d.Name) == "" || (key.Focus == "" && len(key.Questions) == 0) {
			continue
		}
		if slices.ContainsFunc(work, func(other Direction) bool {
			return other.Name == key.Name && other.Focus == key.Focus && slices.Equal(other.Questions, key.Questions) && slices.Equal(other.Files, key.Files)
		}) {
			continue
		}
		work = append(work, key)
		distinct = append(distinct, d)
	}
	return distinct
}

// Resolve aliases with the same rules used by checklist selection. A
// cross-cutting task needs no repeated copy of the entire file list.
func scopedDirection(d Direction, reviewed []*diff.File) Direction {
	paths, fallback := directionChecklistPlan(d, reviewed)
	d.Files = nil
	if fallback == nil {
		d.Files = paths
	}
	return d
}

func checkedDirections(b reviewScaleBudget, dirs []Direction, reviewed []*diff.File) ([]Direction, error) {
	dirs = slices.Clone(dirs)
	for i, d := range dirs {
		dirs[i] = scopedDirection(d, reviewed)
	}
	if len(dirs) == 0 {
		return dirs, nil
	}
	dirs = distinctDirections(dirs, len(reviewed), b.Tier == "xlarge")
	if len(dirs) == 0 {
		return nil, errors.New("a review needs at least one named direction with a focus or question")
	}
	if b.Tier == "xlarge" && len(dirs) < 2 {
		return nil, errors.New("an xlarge change needs at least two distinct directions covering independent subsystems or failure modes")
	}
	if b.MaxDirections > 0 && len(dirs) > b.MaxDirections {
		return nil, fmt.Errorf("a %s change allows at most %d distinct directions (got %d); merge related failure paths", b.Tier, b.MaxDirections, len(dirs))
	}
	return dirs, nil
}

// A new plan can reuse the same d:N identifiers for entirely different work.
// Drop both completed and in-flight reviewers before any worker can resume.
func (c *checkpointCoordinator) validatePlanningState(b reviewScaleBudget, reviewed []*diff.File) {
	if c == nil {
		return
	}
	c.mu.Lock()
	cp := &c.cp
	badSurvey := cp.SurveyDone && incompleteSurvey(cp.SurveyText, false)
	// Removing a duplicate would shift d:N keys, so never compact a saved plan in place.
	legacyDecision := cp.Assessment != nil && cp.Assessment.Verdict == finding.AssessmentNeedsDecision && !cp.DecisionChecked
	if !badSurvey && !legacyDecision {
		if distinct, err := checkedDirections(b, cp.Directions, reviewed); err == nil && len(distinct) == len(cp.Directions) {
			cp.Directions = distinct
			c.mu.Unlock()
			return
		}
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
	cp.DecisionChecked = false
	cp.PlannerCold, cp.PlannerPrefixInput, cp.PlannerFullHistory = false, 0, nil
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
