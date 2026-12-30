package runner

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type testProbeEndpoint struct {
	open     bool
	halfOpen bool
	gen      uint64
	probeID  string
	probeGen uint64
}

type testProbeBroker struct {
	mu        sync.Mutex
	endpoints map[string]*testProbeEndpoint
}

func newTestProbeBroker() *testProbeBroker {
	return &testProbeBroker{endpoints: make(map[string]*testProbeEndpoint)}
}

func (b *testProbeBroker) setHalfOpen(ep string, gen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.endpoints[ep] = &testProbeEndpoint{halfOpen: true, gen: gen}
}

func (b *testProbeBroker) claim(ep, attemptID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.endpoints[ep]
	if st == nil || st.open || !st.halfOpen || st.probeID != "" {
		return false
	}
	st.probeID = attemptID
	st.probeGen = st.gen
	return true
}

func (b *testProbeBroker) isAvailableFor(ep, attemptID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.endpoints[ep]
	if st == nil {
		return true
	}
	if st.open {
		return false
	}
	if st.halfOpen && st.probeID != "" && (attemptID == "" || st.probeID != attemptID) {
		return false
	}
	return true
}

func (b *testProbeBroker) probeBlocked(ep string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.endpoints[ep]
	return st != nil && !st.open && st.halfOpen && st.probeID != ""
}

func (b *testProbeBroker) forAttempt(attemptID string) review.EndpointProbeController {
	return testAttemptProbeCtrl{broker: b, attemptID: attemptID}
}

type testAttemptProbeCtrl struct {
	broker    *testProbeBroker
	attemptID string
}

func (a testAttemptProbeCtrl) Admit(endpoint string) review.EndpointAdmission {
	a.broker.mu.Lock()
	defer a.broker.mu.Unlock()
	st := a.broker.endpoints[endpoint]
	if st == nil {
		return review.EndpointAdmission{Allowed: true}
	}
	if st.open {
		return review.EndpointAdmission{Allowed: false, Generation: st.gen}
	}
	if !st.halfOpen {
		return review.EndpointAdmission{Allowed: true, Generation: st.gen}
	}
	if st.probeID == "" {
		st.probeID = a.attemptID
		st.probeGen = st.gen
		return review.EndpointAdmission{Allowed: true, Probing: true, Generation: st.gen}
	}
	if st.probeID == a.attemptID {
		return review.EndpointAdmission{Allowed: true, Probing: true, Generation: st.gen, LeaseGeneration: st.probeGen}
	}
	return review.EndpointAdmission{Allowed: false, Generation: st.gen}
}

func (a testAttemptProbeCtrl) Release(endpoint string, generation uint64) {
	a.broker.mu.Lock()
	defer a.broker.mu.Unlock()
	st := a.broker.endpoints[endpoint]
	if st == nil || st.probeID != a.attemptID || st.probeGen != generation {
		return
	}
	st.probeID = ""
	st.probeGen = 0
}

func (a testAttemptProbeCtrl) RecordValidatedTurn(endpoint string, generation uint64) {
	a.broker.mu.Lock()
	defer a.broker.mu.Unlock()
	st := a.broker.endpoints[endpoint]
	if st != nil && !st.open && st.gen == generation {
		st.halfOpen = false
		st.probeID = ""
		st.probeGen = 0
	}
}

func testPoolConfig(t *testing.T, strategy string, overflow bool, models ...string) store.Config {
	t.Helper()
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)
	llm.ResetPoolCursorsForTest()

	seen := map[string]bool{}
	var providers []store.ProviderConfig
	for _, m := range models {
		pName, _, err := store.ParseModelSelection(m)
		if err != nil {
			t.Fatal(err)
		}
		if seen[pName] {
			continue
		}
		seen[pName] = true
		if err := secret.Set(pName, "sk-test-"+pName); err != nil {
			t.Fatal(err)
		}
		providers = append(providers, store.ProviderConfig{
			Name:     pName,
			Protocol: store.ProtocolOpenAIChat,
			BaseURL:  "https://provider.invalid/v1",
		})
	}
	cfg := store.DefaultConfig()
	cfg.Providers = providers
	cfg.Pools = map[string]store.PoolConfig{
		"pool": {
			Strategy: strategy,
			Overflow: overflow,
			Models:   models,
		},
	}
	return cfg
}

func TestExecuteReviewPassesConcurrentHalfOpenRaceGrantsSingleProbe(t *testing.T) {
	cfg := testPoolConfig(t, store.PoolStrategyFailover, false, "p1/flaky")
	broker := newTestProbeBroker()
	broker.setHalfOpen("p1/flaky", 3)

	const racers = 8
	start := make(chan struct{})
	holdWinner := make(chan struct{})
	winnerEntered := make(chan struct{}, 1)
	var ran atomic.Int32
	var blocked atomic.Int32
	var wg sync.WaitGroup

	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			attID := "att-" + string(rune('a'+idx))
			ctx := review.WithEndpointProbe(t.Context(), broker.forAttempt(attID))
			<-start
			_, err := executeReviewPasses(ctx, cfg, ReviewOptions{
				Model:             "p1/flaky",
				IsEndpointHealthy: func(m string) bool { return broker.isAvailableFor(m, attID) },
			}, &source.ReviewInput{}, func(ctx context.Context, opts review.Options) (review.Result, error) {
				ran.Add(1)
				select {
				case winnerEntered <- struct{}{}:
				default:
				}
				<-holdWinner
				return review.Result{Model: opts.EndpointModel}, nil
			})
			if errors.Is(err, review.ErrEndpointProbeBlocked) {
				blocked.Add(1)
			} else if err != nil {
				t.Errorf("racer %d unexpected error: %v", idx, err)
			}
		}(i)
	}

	close(start)
	<-winnerEntered
	// Wait briefly so every other goroutine hits bindHome while the winner holds the lease.
	time.Sleep(40 * time.Millisecond)
	close(holdWinner)
	wg.Wait()

	if got := ran.Load(); got != 1 {
		t.Fatalf("concurrent half-open attempts that executed = %d, want 1", got)
	}
	if got := blocked.Load(); got != racers-1 {
		t.Fatalf("concurrent half-open attempts blocked = %d, want %d", got, racers-1)
	}
	// Winner's defer ReleaseAll() must release the unvalidated probe lease on exit.
	if broker.probeBlocked("p1/flaky") {
		t.Fatal("probe lease leaked after executeReviewPasses returned")
	}
}

func TestExecuteReviewPassesFailoverSkipsClaimedHalfOpenBackupAndDoesNotLockOverflow(t *testing.T) {
	t.Run("failover claims unclaimed half-open backup and skips claimed half-open peer", func(t *testing.T) {
		cfg := testPoolConfig(t, store.PoolStrategyFailover, false, "p1/primary", "p2/claimed", "p3/halfopen")
		broker := newTestProbeBroker()
		broker.setHalfOpen("p2/claimed", 2)
		broker.setHalfOpen("p3/halfopen", 2)
		if !broker.claim("p2/claimed", "peer-att") {
			t.Fatal("peer failed to claim p2/claimed")
		}

		ctx := review.WithEndpointProbe(t.Context(), broker.forAttempt("att-1"))
		var seen []string
		res, err := executeReviewPasses(ctx, cfg, ReviewOptions{
			Model:             "@pool",
			IsEndpointHealthy: func(m string) bool { return broker.isAvailableFor(m, "att-1") },
		}, &source.ReviewInput{}, func(ctx context.Context, opts review.Options) (review.Result, error) {
			seen = append(seen, opts.EndpointModel)
			if opts.EndpointModel == "p1/primary" {
				return review.Result{Model: opts.EndpointModel}, &llm.HTTPError{StatusCode: http.StatusServiceUnavailable}
			}
			// Verify p3/halfopen's probe lease is actively owned by att-1 during execution.
			if broker.isAvailableFor("p3/halfopen", "other-att") {
				t.Error("p3/halfopen probe lease was not claimed on failover")
			}
			return review.Result{Model: opts.EndpointModel}, nil
		})
		if err != nil {
			t.Fatalf("executeReviewPasses error: %v", err)
		}
		if len(seen) != 2 || seen[0] != "p1/primary" || seen[1] != "p3/halfopen" || res.Model != "p3/halfopen" {
			t.Fatalf("seen=%v res.Model=%s, want [p1/primary p3/halfopen]", seen, res.Model)
		}
		// Peer's lease on p2/claimed must remain intact.
		if broker.isAvailableFor("p2/claimed", "att-1") {
			t.Fatal("failover disturbed peer-att's lease on p2/claimed")
		}
	})

	t.Run("binding healthy home does not eagerly lock half-open overflow member", func(t *testing.T) {
		cfg := testPoolConfig(t, store.PoolStrategyFailover, true, "p1/good", "p2/overflow-halfopen")
		broker := newTestProbeBroker()
		broker.setHalfOpen("p2/overflow-halfopen", 4)

		ctx := review.WithEndpointProbe(t.Context(), broker.forAttempt("att-home"))
		_, err := executeReviewPasses(ctx, cfg, ReviewOptions{
			Model:             "@pool",
			IsEndpointHealthy: func(m string) bool { return broker.isAvailableFor(m, "att-home") },
		}, &source.ReviewInput{}, func(ctx context.Context, opts review.Options) (review.Result, error) {
			// Home bound to p1/good; overflow member must STILL be unclaimed for other PRs.
			if !broker.isAvailableFor("p2/overflow-halfopen", "other-pr") {
				t.Error("binding home p1/good eagerly locked half-open overflow member p2/overflow-halfopen")
			}
			return review.Result{Model: opts.EndpointModel}, nil
		})
		if err != nil {
			t.Fatalf("executeReviewPasses error: %v", err)
		}
	})

	t.Run("priority manual attempt bypasses claimed half-open probe without stealing lease", func(t *testing.T) {
		cfg := testPoolConfig(t, store.PoolStrategyFailover, false, "p1/flaky")
		broker := newTestProbeBroker()
		broker.setHalfOpen("p1/flaky", 5)
		if !broker.claim("p1/flaky", "bg-att") {
			t.Fatal("bg-att failed to claim lease")
		}

		ctx := review.WithEndpointProbe(t.Context(), broker.forAttempt("manual-att"))
		ran := false
		_, err := executeReviewPasses(ctx, cfg, ReviewOptions{
			Model:             "p1/flaky",
			Priority:          true,
			IsEndpointHealthy: func(m string) bool { return broker.isAvailableFor(m, "manual-att") },
		}, &source.ReviewInput{}, func(ctx context.Context, opts review.Options) (review.Result, error) {
			ran = true
			return review.Result{Model: opts.EndpointModel}, nil
		})
		if err != nil || !ran {
			t.Fatalf("priority manual attempt did not run: ran=%v err=%v", ran, err)
		}
		// Background attempt must still own the probe lease.
		if !broker.isAvailableFor("p1/flaky", "bg-att") || broker.isAvailableFor("p1/flaky", "other-bg") {
			t.Fatal("manual attempt stole or cleared background probe lease")
		}
	})
}
