package runner

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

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
