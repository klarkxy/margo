package engine

import (
	"fmt"
	"testing"

	"github.com/klarkxy/margo/internal/state"
)

func BenchmarkAttemptHistoryQueries(b *testing.B) {
	key := state.NewPRKey("owner", "repo", 1)
	for _, n := range []int{1_000, 100_000} {
		e := &Engine{
			attempts: make(map[string]*AttemptView, n),
			prs:      make(map[state.PRKey]*prState, n),
		}
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("attempt-%d", i)
			pr := e.pr(state.NewPRKey("owner", "repo", i+1))
			attempt := &AttemptView{ID: id, PR: pr.key.String(), Outcome: state.OutcomeSucceeded}
			e.indexStartedAttempt(attempt)
			e.indexFinishedAttempt(pr, attempt)
		}
		b.Run(fmt.Sprintf("latest/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if last := e.lastFinished(key); last == nil || last.ID != "attempt-0" {
					b.Fatal("wrong latest attempt")
				}
			}
		})
		b.Run(fmt.Sprintf("deep-page/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if page := e.attemptsPage("attempt-100", 50); len(page) != 50 || page[0].ID != "attempt-99" {
					b.Fatal("wrong page")
				}
			}
		})
	}
}

func TestAttemptHistoryIndexPreservesStartOrder(t *testing.T) {
	e := &Engine{attempts: map[string]*AttemptView{}, prs: map[state.PRKey]*prState{}}
	key := state.NewPRKey("owner", "repo", 1)
	other := state.NewPRKey("owner", "repo", 2)
	pr := e.pr(key)
	e.pr(other)
	first := &AttemptView{ID: "first", PR: key.String()}
	second := &AttemptView{ID: "second", PR: key.String()}
	third := &AttemptView{ID: "third", PR: other.String()}
	for _, a := range []*AttemptView{first, second, third} {
		e.indexStartedAttempt(a)
	}
	if got := e.lastFinished(key); got != nil {
		t.Fatalf("running attempt considered finished: %+v", got)
	}
	for _, a := range []*AttemptView{second, first} {
		a.Outcome = state.OutcomeSucceeded
		a.DraftID = "shared-draft"
		e.indexFinishedAttempt(pr, a)
	}
	if got := e.lastFinished(key); got == nil || got.ID != "second" {
		t.Fatalf("latest follows completion rather than start order: %+v", got)
	}
	if got := e.lastByDraft["shared-draft"]; got != "second" {
		t.Fatalf("latest by draft = %q", got)
	}
	second.Publish = &state.Publication{Status: "posted", ReviewID: 42}
	if got := e.lastFinished(key); got.Publish == nil || got.Publish.ReviewID != 42 {
		t.Fatalf("latest snapshot didn't see publication: %+v", got)
	}
	if got := e.lastFinished(other); got != nil {
		t.Fatalf("unfinished other PR included: %+v", got)
	}
	if page := e.attemptsPage("third", 1); len(page) != 1 || page[0].ID != "second" {
		t.Fatalf("cursor next page: %+v", page)
	}
	if page := e.attemptsPage("missing", 10); len(page) != 0 {
		t.Fatalf("unknown cursor returned a page: %+v", page)
	}
}
