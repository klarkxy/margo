package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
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

// A renamed task or a reordered list of the same checks does not create a
// second risk axis. Keep the first occurrence and its original wording.
func distinctDirections(dirs []Direction, fileCount int) []Direction {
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
		// Listing the entire change is equivalent to an unscoped task.
		if len(key.Files) == fileCount {
			key.Files = nil
		}
		if strings.TrimSpace(d.Name) == "" || (key.Focus == "" && len(key.Questions) == 0) {
			continue
		}
		if slices.ContainsFunc(work, func(other Direction) bool {
			return other.Focus == key.Focus && slices.Equal(other.Questions, key.Questions) && slices.Equal(other.Files, key.Files)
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
	if b.Tier != "xlarge" || b.MaxDirections <= 1 || len(dirs) == 0 {
		return dirs, nil
	}
	dirs = distinctDirections(dirs, len(reviewed))
	if len(dirs) < 2 {
		return nil, errors.New("an xlarge change needs at least two distinct directions covering independent subsystems or failure modes")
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
	if !badSurvey && len(cp.Directions) <= b.MaxDirections {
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
