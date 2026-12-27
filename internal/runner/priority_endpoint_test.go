package runner

import (
	"testing"
	"testing/synctest"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

// Unconfigured provider names fail inside ClientForModel, after the runner
// commits to a home but before it can acquire a worker. This lets us observe
// both sides of a real failover without network calls or wall-clock races.
func TestExecuteReviewBindsPriorityEndpointBeforeResolution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		llm.ResetPoolCursorsForTest()
		const a, b = "absent/a", "absent/b"
		cfg := store.DefaultConfig()
		cfg.Providers = []store.ProviderConfig{{Name: "stub", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://unused.invalid/v1"}}
		cfg.Pools = map[string]store.PoolConfig{"pair": {Strategy: store.PoolStrategyRoundRobin, Models: []string{b, a}}}
		p := review.NewWorkerPool(2)
		p.SetPolicy(2, nil, func(string) int { return 1 })
		busy := p.TryAcquire(b)
		defer busy()
		lane := p.TryAdmit(true, a, b)
		if lane == nil {
			t.Fatal("could not admit flexible lane")
		}
		defer p.ReleaseLane(lane)
		check := func(bound, spare string) {
			t.Helper()
			if steal := p.TryAcquire(bound); steal != nil {
				steal()
				t.Errorf("lost reserved endpoint %s during setup", bound)
			}
			release := p.TryAcquire(spare)
			if release == nil {
				t.Fatalf("unused member %s is blocked", spare)
			}
			release()
		}
		var failovers int
		result, err := ExecuteReview(review.WithPoolLane(t.Context(), lane), cfg, ReviewOptions{
			Model: "@pair", Pool: p, Priority: true,
			OnFailover: func(model string, _ error) {
				failovers++
				if model != a {
					t.Fatalf("chose %s while only %s was free", model, a)
				}
				busy()
				check(a, b)
			},
		}, &source.ReviewInput{})
		if err == nil || failovers != 1 || result.Model != b {
			t.Fatalf("model=%s failovers=%d err=%v", result.Model, failovers, err)
		}
		check(b, a)
	})
}
