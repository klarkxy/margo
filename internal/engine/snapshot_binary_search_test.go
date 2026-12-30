package engine

import (
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/state"
)

func TestRemoveFromPRBinarySearchBoundaries(t *testing.T) {
	pr := "acme/app#7"
	e := &Engine{
		attemptsByPR: map[string][]int{
			pr: {2, 5, 9},
		},
	}

	// Absent positions (before first, between elements, after last) must be no-ops.
	for _, absent := range []int{0, 1, 3, 6, 10} {
		e.removeFromPR(pr, absent)
		if !slices.Equal(e.attemptsByPR[pr], []int{2, 5, 9}) {
			t.Fatalf("removing absent %d mutated slice to %v", absent, e.attemptsByPR[pr])
		}
	}

	// Remove middle, first, and last; map entry should be deleted when empty.
	e.removeFromPR(pr, 5)
	if !slices.Equal(e.attemptsByPR[pr], []int{2, 9}) {
		t.Fatalf("after removing 5: got %v, want [2 9]", e.attemptsByPR[pr])
	}
	e.removeFromPR(pr, 2)
	if !slices.Equal(e.attemptsByPR[pr], []int{9}) {
		t.Fatalf("after removing 2: got %v, want [9]", e.attemptsByPR[pr])
	}
	e.removeFromPR(pr, 9)
	if _, ok := e.attemptsByPR[pr]; ok {
		t.Fatalf("expected empty PR index entry to be deleted, still present: %v", e.attemptsByPR[pr])
	}
}

func TestPRAttemptsPageBeforePosBoundaries(t *testing.T) {
	key := state.NewPRKey("acme", "app", 7)
	order := []string{"a0", "a1", "a2", "a3", "a4", "a5"}
	attempts := make(map[string]*AttemptView, len(order))
	positions := make(map[string]int, len(order))
	for i, id := range order {
		attempts[id] = &AttemptView{ID: id}
		positions[id] = i
	}
	e := &Engine{
		order:            order,
		attempts:         attempts,
		attemptPositions: positions,
		attemptsByPR: map[string][]int{
			key.String(): {1, 3, 5},
		},
	}

	ids := func(views []AttemptView) []string {
		out := make([]string, len(views))
		for i, v := range views {
			out[i] = v.ID
		}
		return out
	}

	// beforeID before first PR attempt (pos 0 < 1) -> empty.
	if got := ids(e.prAttemptsPage(key, "a0", 10)); len(got) != 0 {
		t.Fatalf("before a0: got %v, want empty", got)
	}
	// beforeID at exact PR attempt (pos 3) -> strictly earlier PR attempts [a1].
	if got := ids(e.prAttemptsPage(key, "a3", 10)); !slices.Equal(got, []string{"a1"}) {
		t.Fatalf("before a3: got %v, want [a1]", got)
	}
	// beforeID between PR attempts (pos 4, not in PR slice) -> [a3, a1].
	if got := ids(e.prAttemptsPage(key, "a4", 10)); !slices.Equal(got, []string{"a3", "a1"}) {
		t.Fatalf("before a4: got %v, want [a3 a1]", got)
	}
	// No beforeID -> all PR attempts newest first [a5, a3, a1].
	if got := ids(e.prAttemptsPage(key, "", 10)); !slices.Equal(got, []string{"a5", "a3", "a1"}) {
		t.Fatalf("all: got %v, want [a5 a3 a1]", got)
	}
}
