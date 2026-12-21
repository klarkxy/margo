package watch

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

func TestProbePRsOmitsHeldReads(t *testing.T) {
	client := &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("transport failure")
	})}
	w := New(Options{GitHub: &gh.Client{BaseURL: "https://example.test", HTTP: client}})
	ctx := gh.WithReadAdmission(t.Context(), func(_ context.Context, _, _, repo, _ string) (func(error), error) {
		if repo == "o/held" {
			return nil, fmt.Errorf("deferred: %w", gh.ErrReadHeld)
		}
		return nil, nil
	})
	held := state.NewPRKey("o", "held", 1)
	failed := state.NewPRKey("o", "failed", 2)
	got := w.ProbePRs(ctx, []state.PRKey{held, failed})
	if _, ok := got[held]; ok || got[failed].State != ProbeUnknown {
		t.Fatalf("expected only the failed read, got %+v", got)
	}
}
