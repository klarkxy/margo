package review

import (
	"fmt"
	"slices"

	"github.com/klarkxy/margo/internal/repopath"
)

type LiveDirection struct {
	// PassID separates plans that share an attempt during model failover.
	PassID     uint64   `json:"pass_id,omitempty"`
	WorkerName string   `json:"worker_name"`
	Label      string   `json:"label"`
	Focus      string   `json:"focus,omitempty"`
	Questions  []string `json:"questions,omitempty"`
	Files      []string `json:"files,omitempty"`
	State      string   `json:"state,omitempty"`
}

func (tracker *LiveTracker) trackDirections(attemptID string, directions []Direction) func() {
	if tracker == nil || attemptID == "" {
		return func() {}
	}
	plan := make([]LiveDirection, len(directions))
	for index, direction := range directions {
		plan[index] = LiveDirection{
			WorkerName: fmt.Sprintf("reviewer-d%d", index+1),
			Label:      fmt.Sprintf("%d. %s", index+1, direction.Name),
			Focus:      direction.Focus,
			Questions:  slices.Clone(direction.Questions),
			Files:      slices.DeleteFunc(slices.Clone(direction.Files), repopath.Denied),
		}
	}
	tracker.mu.Lock()
	tracker.seq++
	for i := range plan {
		plan[i].PassID = tracker.seq
	}
	tracker.plans[attemptID] = plan
	tracker.mu.Unlock()
	return func() {
		tracker.mu.Lock()
		delete(tracker.plans, attemptID)
		tracker.mu.Unlock()
	}
}

func (tracker *LiveTracker) finishDirection(attemptID string, outcome *reviewerOutcome) {
	if tracker == nil || attemptID == "" {
		return
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	plan := tracker.plans[attemptID]
	if outcome.group < 1 || outcome.group > len(plan) {
		return
	}
	direction := &plan[outcome.group-1]
	switch {
	case outcome.reused:
		direction.State = "reused"
	case outcome.complete():
		direction.State = "done"
	default:
		direction.State = "failed"
	}
}

func (tracker *LiveTracker) Directions(attemptID string) []LiveDirection {
	if tracker == nil {
		return nil
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	plan := slices.Clone(tracker.plans[attemptID])
	for index := range plan {
		plan[index].Questions = slices.Clone(plan[index].Questions)
		plan[index].Files = slices.Clone(plan[index].Files)
	}
	return plan
}
