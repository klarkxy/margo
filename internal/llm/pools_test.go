package llm

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestPoolValidateAndCandidateOrdering(t *testing.T) {
	ResetPoolCursorsForTest()
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "p1", Protocol: ProtocolOpenAIChat, BaseURL: "https://p1.example/v1"},
		{Name: "p2", Protocol: ProtocolOpenAIChat, BaseURL: "https://p2.example/v1"},
	}
	cfg.Pools = map[string]store.PoolConfig{
		"fail": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"p1/m1", "p2/m2"},
		},
		"rr": {
			Strategy: store.PoolStrategyRoundRobin,
			Models:   []string{"p1/m1", "p2/m2"},
		},
		"bad": {
			Models: []string{"unknown/m1"},
		},
	}

	if err := ValidateModelSelection(cfg, "@fail"); err != nil {
		t.Fatalf("ValidateModelSelection(@fail): %v", err)
	}
	if err := ValidateModelSelection(cfg, "@missing"); err == nil {
		t.Fatal("expected unknown pool error")
	}
	if err := ValidateModelSelection(cfg, "@bad"); err == nil {
		t.Fatal("expected unknown provider inside pool error")
	}

	// Failover keeps primary first when healthy, and deprioritizes unhealthy primary
	got, _, _, err := NextPoolCandidates(cfg, "@fail", func(m string) bool { return true })
	if err != nil || !reflect.DeepEqual(got, []string{"p1/m1", "p2/m2"}) {
		t.Fatalf("healthy failover = %v, %v", got, err)
	}
	got, _, _, err = NextPoolCandidates(cfg, "@fail", func(m string) bool { return m != "p1/m1" })
	if err != nil || !reflect.DeepEqual(got, []string{"p2/m2", "p1/m1"}) {
		t.Fatalf("degraded-primary failover = %v, %v", got, err)
	}

	// Round-robin rotates starting slot across consecutive attempts
	rr1, _, _, _ := NextPoolCandidates(cfg, "@rr", nil)
	rr2, _, _, _ := NextPoolCandidates(cfg, "@rr", nil)
	rr3, _, _, _ := NextPoolCandidates(cfg, "@rr", nil)
	if !reflect.DeepEqual(rr1, []string{"p1/m1", "p2/m2"}) ||
		!reflect.DeepEqual(rr2, []string{"p2/m2", "p1/m1"}) ||
		!reflect.DeepEqual(rr3, []string{"p1/m1", "p2/m2"}) {
		t.Fatalf("round-robin sequence = %v, %v, %v", rr1, rr2, rr3)
	}

	// Error classification
	if !IsFailoverEligibleError(&HTTPError{StatusCode: 503, Body: "unavailable"}) {
		t.Fatal("503 should be failover-eligible")
	}
	if !IsFailoverEligibleError(&HTTPError{StatusCode: 429, Body: "rate limit"}) {
		t.Fatal("429 should be failover-eligible")
	}
	if !IsFailoverEligibleError(&TransportError{Err: errors.New("connection refused")}) {
		t.Fatal("transport error should be failover-eligible")
	}
	if !IsFailoverEligibleError(&StreamError{Prefix: "openai responses stream error", Type: "server_error", Summary: "the reply ended before it was complete"}) {
		t.Fatal("stream error should be failover-eligible")
	}
	if IsFailoverEligibleError(context.Canceled) || IsFailoverEligibleError(context.DeadlineExceeded) {
		t.Fatal("context cancellation/deadline must not fail over")
	}
}
