package runner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestFailedBackupResolutionPreservesPriorTime(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	secret.UseMemoryForTest(t)
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	if err := secret.Set("home", "test"); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	t.Setenv("MARGO_TEST_EMPTY_CREDENTIAL", "")
	cfg.Providers = []store.ProviderConfig{{Name: "home", Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/v1"}, {Name: "backup", Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/v1", APIKeyEnv: "MARGO_TEST_EMPTY_CREDENTIAL"}}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Strategy: store.PoolStrategyFailover, Models: []string{"home/gpt-4.1", "backup/gpt-4.1"}}}
	calls := 0
	res, err := executeReviewPasses(t.Context(), cfg, ReviewOptions{Model: "@daily", Timeout: 8 * time.Minute, shareTimeout: true}, nil, func(context.Context, review.Options) (review.Result, error) {
		calls++
		return review.Result{ActiveTime: 2 * time.Minute, ActiveTimeRemaining: 5 * time.Minute, Usage: llm.Usage{Output: 17}}, &llm.HTTPError{StatusCode: 401}
	})
	if !errors.Is(err, llm.ErrMissingAPIKey) || calls != 1 || res.Model != "backup/gpt-4.1" || res.Usage.Output != 17 || res.ActiveTime != 2*time.Minute || res.ActiveTimeRemaining != 5*time.Minute {
		t.Fatalf("calls=%d model=%s usage=%d active=%s remaining=%s err=%v", calls, res.Model, res.Usage.Output, res.ActiveTime, res.ActiveTimeRemaining, err)
	}
}

func TestActiveTimeoutAcrossOverflowRetryAndHomeFailover(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	secret.UseMemoryForTest(t)
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	cfg := store.DefaultConfig()
	cfg.SurveyTurns = store.TurnLimits{FirstReminder: 4, SecondReminder: 7, Max: 12}
	cfg.ReviewerTurns = store.ReviewerTurns{FirstReminder: 5, Interval: 3}
	const home, peer, backup = "home/gpt-4.1", "peer/gpt-4.1", "backup/gpt-4.1"
	for _, provider := range []string{"home", "peer", "backup"} {
		if err := secret.Set(provider, "test"); err != nil {
			t.Fatal(err)
		}
		cfg.Providers = append(cfg.Providers, store.ProviderConfig{Name: provider, Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/v1"})
	}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Models: []string{home, peer, backup}, Strategy: store.PoolStrategyFailover, Overflow: true}}

	for _, tc := range []struct {
		name    string
		shared  bool
		timeout time.Duration
		want    []time.Duration
	}{
		{"service", true, 8 * time.Minute, []time.Duration{8 * time.Minute, 6 * time.Minute, 2 * time.Minute}},
		{"fresh before first save", true, 8 * time.Minute, []time.Duration{8 * time.Minute, 6 * time.Minute, 2 * time.Minute}},
		{"queue cap", true, 8 * time.Minute, []time.Duration{8 * time.Minute, 5 * time.Minute, time.Minute}},
		{"queue exhausted", true, 8 * time.Minute, []time.Duration{8 * time.Minute, 4 * time.Minute}},
		{"exhausted", true, 6 * time.Minute, []time.Duration{6 * time.Minute, 4 * time.Minute}},
		{"explicit", false, 8 * time.Minute, []time.Duration{8 * time.Minute, 8 * time.Minute, 8 * time.Minute}},
		{"disabled", false, 0, []time.Duration{0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
			defer cancel()
			var limits []time.Duration
			var failures []string
			rejection := &llm.HTTPError{StatusCode: 401}
			opts := ReviewOptions{Model: "@daily", Timeout: tc.timeout, shareTimeout: tc.shared, OnFailover: func(name string, err error) { failures = append(failures, name) }}
			// None of these passes saves a checkpoint. The time and token
			// charges must advance without consuming the fresh request.
			opts.Fresh = tc.name == "fresh before first save"
			run := func(ctx context.Context, pass review.Options) (review.Result, error) {
				if pass.ReviewerTurns != cfg.ReviewerTurns {
					t.Fatalf("reviewer turns lost on pass %d: %+v", len(limits)+1, pass.ReviewerTurns)
				}
				if pass.SurveyTurns != cfg.SurveyTurns {
					t.Fatalf("survey turns lost on pass %d: %+v", len(limits)+1, pass.SurveyTurns)
				}
				if pass.Fresh != opts.Fresh || review.FreshCheckpointPending(ctx) != opts.Fresh {
					t.Fatalf("pass %d: fresh=%v pending=%v", len(limits)+1, pass.Fresh, review.FreshCheckpointPending(ctx))
				}
				if (pass.JobWindow != nil) != tc.shared {
					t.Fatalf("unexpected service deadline guard: shared=%v", tc.shared)
				}
				if pass.JobWindow != nil {
					if left := pass.JobWindow(); left <= 0 || left > 8*time.Minute {
						t.Fatalf("job window=%v", left)
					}
				}
				limits = append(limits, pass.Timeout)
				res := review.Result{Usage: llm.Usage{Output: 1}}
				switch len(limits) {
				case 1:
					if pass.EndpointModel != home || len(pass.Overflow) != 2 {
						t.Fatalf("first pass %s, peers=%d", pass.EndpointModel, len(pass.Overflow))
					}
					res.ActiveTime = 2 * time.Minute
					res.ActiveTimeRemaining = max(0, pass.Timeout-res.ActiveTime)
					switch tc.name {
					case "queue cap":
						res.ActiveTimeRemaining = 5 * time.Minute
					case "queue exhausted":
						res.ActiveTimeRemaining = 4 * time.Minute
					}
					return res, &review.EndpointError{Endpoint: peer, Err: rejection}
				case 2:
					if pass.EndpointModel != home || len(pass.Overflow) != 1 || pass.Overflow[0].Name != backup {
						t.Fatal("failed peer was not removed")
					}
					res.ActiveTime = 4 * time.Minute
					res.ActiveTimeRemaining = max(0, pass.Timeout-res.ActiveTime)
					if tc.name == "queue exhausted" {
						res.Findings = []finding.Finding{{ID: "complete"}}
						res.IncompleteDirections = []string{"rejected", "timeout"}
						res.TimedOut = true
						return res, &review.IncompleteRetryableError{FailedAgents: []string{"d2", "d3"}, Cause: errors.Join(rejection, review.ErrReviewTimeout)}
					}
					return res, rejection
				default:
					if pass.EndpointModel != backup {
						t.Fatalf("did not switch home: %s", pass.EndpointModel)
					}
					return res, nil
				}
			}
			res, err := executeReviewPasses(job, cfg, opts, nil, run)
			if !slices.Equal(limits, tc.want) || res.Usage.Output != len(tc.want) || res.ActiveTime != 6*time.Minute {
				t.Fatalf("pass budgets=%v usage=%v active=%v", limits, res.Usage, res.ActiveTime)
			}
			if tc.name == "queue exhausted" {
				var incomplete *review.IncompleteRetryableError
				if !errors.As(err, &incomplete) || !errors.Is(err, review.ErrReviewTimeout) || !res.TimedOut || len(res.Findings) != 1 || res.Findings[0].ID != "complete" || len(res.IncompleteDirections) != 2 {
					t.Fatalf("lost mixed failure or completed evidence: result=%+v err=%v", res, err)
				}
			}
			if len(tc.want) == 2 {
				if !errors.Is(err, rejection) || res.Model != home || !slices.Equal(failures, []string{peer}) {
					t.Fatalf("lost terminal failure or counted twice: %s %v %v", res.Model, err, failures)
				}
			} else if err != nil || !slices.Equal(failures, []string{peer, home}) {
				t.Fatalf("failovers=%v err=%v", failures, err)
			}
		})
	}
}

func TestServiceActiveTimeoutUsesRemainingJobBudgetOnlyByDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Minute)
		defer cancel()
		defaults := store.ResolvedRun{TimeoutSource: "default"}
		if got := activeReviewTimeout(ctx, defaults, true); got != 72*time.Minute {
			t.Fatalf("initial budget %s", got)
		}
		time.Sleep(10 * time.Minute)
		if got := activeReviewTimeout(ctx, defaults, true); got != 64*time.Minute {
			t.Fatalf("after preparation %s", got)
		}
		if activeReviewTimeout(ctx, defaults, false) != 0 || activeReviewTimeout(context.Background(), defaults, true) != 0 {
			t.Fatal("unexpected derived timeout outside a service job")
		}
		for _, timeout := range []string{"0s", "22m"} {
			cfg, err := store.ResolveRunFor(store.Config{Timeout: timeout}, store.RunScope{Flags: store.RunFlags{Model: "provider/model"}})
			if err != nil {
				t.Fatal(err)
			}
			if got := activeReviewTimeout(ctx, cfg, true); got != cfg.Timeout {
				t.Fatalf("explicit timeout %s overridden by %s", timeout, got)
			}
		}
	})
}

func TestServiceTurnTimeoutDefaultAndOverride(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	secret.UseMemoryForTest(t)
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	if err := secret.Set("home", "test"); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "home", Protocol: store.ProtocolOpenAIChat, BaseURL: server.URL + "/v1"}}

	for _, tc := range []struct {
		name      string
		attemptID string
		turn      time.Duration
		want      time.Duration
	}{
		{"service default", "att-1", 0, review.DefaultServiceTurnTimeout},
		{"standalone default", "", 0, 0},
		{"explicit override", "att-2", 5 * time.Minute, 5 * time.Minute},
		{"explicit disable on service", "att-3", -1, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got time.Duration
			_, err := executeReviewPasses(t.Context(), cfg, ReviewOptions{
				Model:       "home/gpt-4.1",
				AttemptID:   tc.attemptID,
				TurnTimeout: tc.turn,
			}, nil, func(_ context.Context, pass review.Options) (review.Result, error) {
				got = pass.TurnTimeout
				return review.Result{}, nil
			})
			if err != nil {
				t.Fatalf("executeReviewPasses failed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("pass.TurnTimeout = %s, want %s", got, tc.want)
			}
		})
	}
}
