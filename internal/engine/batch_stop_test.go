package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestBatchStopCleanupFailure(t *testing.T) {
	for _, mode := range []string{"recover", "restart", "replace"} {
		t.Run(mode, func(t *testing.T) {
			q := newPrepareQueue(t, nil, false)
			q.online.Store(true)
			h := q.harness
			c := seedBatch(t, h, 1)
			if err := h.engine.call(h.ctx, func() error { h.engine.markBatchStart(h.clock.Now()); return nil }); err != nil {
				t.Fatal(err)
			}
			p, err := h.engine.CommitBatchRetry(h.ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			key := p.Items[0].Key
			if r := h.book.Request(key); r == nil || r.ID != p.Items[0].RequestID {
				t.Fatal("missing queued request")
			}
			path := filepath.Join(h.dir, "prs", "o~bad~2.json")
			block := func() {
				t.Helper()
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			unblock := func() {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".saved", path); err != nil {
					t.Fatal(err)
				}
			}
			block()
			if _, err = h.engine.StopBatchRetry(h.ctx, c.BatchID); err == nil {
				t.Fatal("expected PR cleanup error")
			}
			pending := func() {
				t.Helper()
				got, err := h.engine.BatchRetryProgress(h.ctx, c.BatchID)
				if err != nil || !got.Stopped || got.Done || got.Items[0].Status != "deferred" || got.Items[0].Reason != "storage" {
					t.Errorf("cleanup pending: %+v %v", got, err)
				}
			}
			pending()
			if mode == "restart" {
				h.stop()
				unblock()
				old := h
				h = newHarness(t)
				h.engine.store = old.store
				h.book, err = state.OpenBook(old.store, h.clock.Now)
				if err != nil {
					t.Fatal(err)
				}
				h.engine.book = h.book
				h.engine.executor = queueExecutor{h.exec, q.checks.GitHub()}
				h.engine.watcher = localReads{h.watcher, q.checks.GitHub()}
				h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
				block()
				h.start()
				defer h.stop()
				h.barrier()
				if h.engine.Snapshot().Readiness == "recovery_failed" {
					t.Fatal("cleanup blocked engine recovery")
				}
				h.releasePoll()
				pending()
			}
			h.advance(batchStartInterval)
			h.expectNoStart()
			if q.recovered.Load() != 0 {
				t.Fatalf("stopped request sent %d GETs", q.recovered.Load())
			}
			unblock()
			if mode == "replace" {
				if err = h.book.SetRequest(key, state.Request{ID: "replacement", Via: "tray", RequestedAt: h.clock.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			h.advance(batchStartInterval)
			got, err := h.engine.BatchRetryProgress(h.ctx, c.BatchID)
			if err != nil || !got.Done || !got.Stopped || got.Items[0].Status != "stopped" {
				t.Fatalf("after retry: %+v %v", got, err)
			}
			r := h.book.Request(key)
			if mode == "replace" {
				if r == nil || r.ID != "replacement" {
					t.Fatalf("replacement lost: %+v", r)
				}
			} else if r != nil {
				t.Fatalf("left queued: %+v", r)
			}
			h.expectNoStart()
		})
	}
}
