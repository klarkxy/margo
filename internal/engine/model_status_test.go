package engine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestModelStatusesKeepInFlightBreakerAcrossReload(t *testing.T) {
	h := newHarness(t)
	h.cfg.Model = "first/model-a"
	h.cfg.Concurrency = 2
	h.cfg.Models = map[string]store.ModelSettings{h.cfg.Model: {MaxPRConcurrency: 4}}
	h.cfg.Providers = []store.ProviderConfig{{Name: "first", BaseURL: "https://old.example.invalid"}}
	old := breakerKeyFor(h.cfg, h.cfg.Model)
	h.watcher.results = []watch.Result{pullResult("acme/app", "acme", "app", openPull(1, "me", "head"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(6 * time.Minute)
	att := h.awaitStarted()
	if !h.engine.breakers.RecordLimitForPR(old, &llm.HTTPError{StatusCode: 429, RetryAfter: time.Hour}, h.clock.Now(), "") {
		t.Fatal("old endpoint did not enter cooldown")
	}
	if err := h.engine.call(h.ctx, func() error {
		h.cfg.Providers = []store.ProviderConfig{{Name: "first", BaseURL: "https://new.example.invalid"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.engine.ConfigChanged()
	h.barrier()
	rows, _ := h.engine.ModelStatuses()
	if len(rows) != 1 || rows[0].Health != "open" || rows[0].Model != h.cfg.Model {
		t.Fatalf("old target omitted during reload: %+v", rows)
	}
	if got := viewByKey(h.engine.Snapshot(), att.PR).Dispatch.Candidates[0].PRLimit; got != 4 || got != rows[0].PRLimit {
		t.Fatalf("model limit in dispatch=%d status=%d, want 4", got, rows[0].PRLimit)
	}
	data, err := json.Marshal(h.engine.Snapshot().PRs)
	if err != nil || strings.Contains(string(data), "example.invalid") || strings.Contains(string(data), strings.Split(old, "\x00")[1]) {
		t.Fatalf("private target exposed in dispatch snapshot or marshal failed: %v", err)
	}
	h.finishAndWait(att.ID, ExecResult{Model: h.cfg.Model, Draft: draftFor("acme", "app", 1, "head")})
	rows, _ = h.engine.ModelStatuses()
	if len(rows) != 1 || rows[0].Health != "healthy" {
		t.Fatalf("old endpoint still represented after completion: %+v", rows)
	}
}
