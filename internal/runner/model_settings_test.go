package runner

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestModelSettingsReviewCandidates(t *testing.T) {
	cfg := store.Config{
		Effort: "medium", IdleTimeout: "5m",
		Providers: []store.ProviderConfig{
			{Name: "a", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://a.invalid"},
			{Name: "b", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://b.invalid"},
		},
		Models: map[string]store.ModelSettings{
			"a/m":   {Protocol: store.ProtocolOpenAIResponses, Effort: "high", ContextWindow: 8192},
			"m":     {IdleTimeout: "0s", MaxOutput: 512},
			"a/b/m": {ContextWindow: 4096},
			"b/m":   {Protocol: store.ProtocolAnthropic, Effort: "low", IdleTimeout: "9m", MaxOutput: 128},
		},
		Pools: map[string]store.PoolConfig{
			"daily": {Models: []string{"m", "//b/m"}, Strategy: store.PoolStrategyFailover, Overflow: true},
		},
	}
	for _, selection := range []string{"m", "a/m", "@daily"} {
		cfg.Model = selection
		run, err := store.ResolveRunFor(cfg, store.RunScope{})
		if err != nil {
			t.Fatal(err)
		}
		opts := ReviewOptions{
			Model: run.Model, TargetOnly: true, Effort: run.Effort, EffortSource: run.EffortSource,
			IdleTimeout: run.IdleTimeout, IdleSource: run.IdleSource,
		}
		_, err = executeReviewPasses(t.Context(), cfg, opts, &source.ReviewInput{}, func(_ context.Context, got review.Options) (review.Result, error) {
			client := got.Client.(*llm.Client)
			output := client.EffectiveMaxTokens(got.Model, got.Effort, 0)
			if got.Model != "m" || client.Provider.Name != "a" || client.Provider.Protocol != store.ProtocolOpenAIResponses ||
				got.Effort != "high" || got.IdleTimeout != 2*time.Minute || got.ContextWindow != 8192 ||
				output != 512 {
				t.Errorf("%q: got %s/%s protocol=%s effort=%s idle=%s window=%d output=%d", selection,
					client.Provider.Name, got.Model, client.Provider.Protocol, got.Effort, got.IdleTimeout,
					got.ContextWindow, output)
			}
			if selection == "@daily" {
				if len(got.Overflow) != 1 {
					t.Fatalf("overflow count = %d", len(got.Overflow))
				}
				member := got.Overflow[0]
				c := member.Client.(*llm.Client)
				if member.Name != "//b/m" || member.Model != "b/m" || c.Provider.Name != "a" ||
					c.Provider.Protocol != store.ProtocolOpenAIChat || member.Effort != "medium" ||
					member.IdleTimeout != 5*time.Minute || member.ContextWindow != 4096 || c.EffectiveMaxTokens(member.Model, "", 0) != 0 {
					t.Errorf("escaped overflow member: %+v, protocol=%s", member, c.Provider.Protocol)
				}
			}
			return review.Result{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestModelSettingsMemberPrecedence(t *testing.T) {
	cfg := store.Config{
		Providers: []store.ProviderConfig{{Name: "a"}},
		Models:    map[string]store.ModelSettings{"a/m": {Effort: "high", IdleTimeout: "0s"}},
	}
	for _, tc := range []struct {
		effortSource, idleSource string
		wantEffort               string
		wantIdle                 time.Duration
	}{
		{"flag", "config", "low", 2 * time.Minute},
		{"config", "repos[0] (acme/app)", "high", 5 * time.Minute},
		{`pools["daily"]`, `pools["daily"]`, "low", 5 * time.Minute},
	} {
		effort, idle := resolveMemberDefaults(cfg, "m", ReviewOptions{
			Effort: "low", EffortSource: tc.effortSource, IdleTimeout: 5 * time.Minute, IdleSource: tc.idleSource,
		})
		if effort != tc.wantEffort || idle != tc.wantIdle {
			t.Errorf("sources %s, %s: got %s, %s, want %s, %s", tc.effortSource, tc.idleSource, effort, idle, tc.wantEffort, tc.wantIdle)
		}
	}
}
