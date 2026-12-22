package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestBatchErrorReceipt(t *testing.T) {
	for _, mode := range []string{"recover", "crash", "stop"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
			h.start()
			defer h.stop()
			h.releasePoll()
			e := h.engine
			c := seedBatch(t, h, 1)
			if err := e.call(h.ctx, func() error { e.nextBatch = h.clock.Now().Add(batchStartInterval); return nil }); err != nil {
				t.Fatal(err)
			}
			p, err := e.CommitBatchRetry(h.ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			item := p.Items[0]
			doc := filepath.Join(h.dir, "prs", "o~bad~2.json")
			file := filepath.Join(h.dir, "retry-"+c.PreviewID+".json")
			if err = os.MkdirAll(doc, 0700); err != nil {
				t.Fatal(err)
			}
			var original string
			if err = e.call(h.ctx, func() error {
				e.nextBatch = h.clock.Now()
				e.pumpBatchRequests(func(k state.PRKey, r state.Request) error {
					failure := h.book.SetRequest(k, r)
					if failure == nil {
						return nil
					}
					original = failure.Error()
					if err := os.Rename(file, file+".saved"); err != nil {
						t.Error(err)
					}
					if err := os.Mkdir(file, 0700); err != nil {
						t.Error(err)
					}
					return failure
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if original == "" {
				t.Fatal("expected SetRequest failure")
			}
			if err = os.Remove(doc); err != nil {
				t.Fatal(err)
			}
			check := func(h *harness, status, reason string, done bool) {
				t.Helper()
				for _, read := range []func() (BatchProgress, error){func() (BatchProgress, error) { return h.engine.BatchRetryProgress(h.ctx, c.BatchID) }, func() (BatchProgress, error) { return h.engine.CommitBatchRetry(h.ctx, c) }} {
					got, err := read()
					if err != nil || got.Done != done || len(got.Items) != 1 || got.Items[0].RequestID != item.RequestID || got.Items[0].Status != status || got.Items[0].Reason != reason {
						t.Fatalf("want %s done=%t, got %+v %v", status, done, got, err)
					}
				}
				if h.book.Request(item.Key) != nil {
					t.Fatal("request reissued")
				}
			}
			check(h, "deferred", "storage", false)
			h.advance(batchStartInterval)
			check(h, "deferred", "storage", false)
			if err = os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err = os.Rename(file+".saved", file); err != nil {
				t.Fatal(err)
			}
			var disk retryBatch
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(data, &disk); err != nil || disk.Items[0].Status != "queued" {
				t.Fatalf("durable claim: %+v %v", disk, err)
			}
			if mode != "crash" {
				if mode == "stop" {
					if _, err = e.StopBatchRetry(h.ctx, c.BatchID); err != nil {
						t.Fatal(err)
					}
				}
				h.advance(batchStartInterval)
				check(h, "error", original, true)
			}
			h.stop()
			h2 := newHarness(t)
			h2.engine.store = h.store
			h2.book, err = state.OpenBook(h.store, h2.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			h2.engine.book = h2.book
			h2.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
			h2.start()
			defer h2.stop()
			h2.releasePoll()
			h2.advance(2 * batchStartInterval)
			if mode != "crash" {
				check(h2, "error", original, true)
			} else {
				// The queued claim survives a crash before the error is durable; its cause does not.
				check(h2, "skipped", "superseded", true)
			}
			h2.expectNoStart()
		})
	}
}
