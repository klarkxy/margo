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
				check(h2, "skipped", "request_missing", true)
			}
			h2.expectNoStart()
		})
	}
}

func TestBatchMissingClaimReceipt(t *testing.T) {
	h := newHarness(t)
	c := BatchCommit{PreviewID: "missing", BatchID: "original", Account: "me", All: true}
	key := state.NewPRKey("o", "bad", 2)
	item := BatchItem{Key: key, Head: "abc", Status: "queued", RequestID: "lost", AttemptID: "failure"}
	if err := h.store.AppendAttempt(state.AttemptEvent{Ev: state.EvPreflightFailed, ID: item.AttemptID, At: h.clock.Now(), PR: key.String(), Head: item.Head, Trigger: "manual", Outcome: state.OutcomeFailed, ErrorClass: "github_transient"}); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.saveBatch(&retryBatch{Commit: c, Items: []BatchItem{item}}); err != nil {
		t.Fatal(err)
	}
	start := func(h *harness) {
		h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
		h.start()
		t.Cleanup(h.stop)
		h.releasePoll()
	}
	start(h)
	first, err := h.engine.BatchRetryProgress(h.ctx, c.BatchID)
	if err != nil || !first.Done || len(first.Items) != 1 {
		t.Fatalf("first: %+v %v", first, err)
	}
	if first.Items[0].Status != "skipped" || first.Items[0].Reason != "request_missing" {
		t.Fatal(first)
	}
	if _, err = h.engine.Request(h.ctx, key, state.ReviewParams{}, "tray"); err != nil {
		t.Fatal(err)
	}
	replacement := h.book.Request(key)
	if replacement == nil || replacement.ID == item.RequestID {
		t.Fatal(replacement)
	}
	check := func(h *harness) {
		t.Helper()
		got, err := h.engine.BatchRetryProgress(h.ctx, c.BatchID)
		if err != nil || !got.Done || got.Items[0] != first.Items[0] {
			t.Errorf("query: %+v %v", got, err)
		}
		got, err = h.engine.CommitBatchRetry(h.ctx, c)
		if err != nil || !got.Done || got.Items[0] != first.Items[0] {
			t.Errorf("replay: %+v %v", got, err)
		}
		if r := h.book.Request(key); r == nil || r.ID != replacement.ID {
			t.Fatalf("replacement changed: %+v", r)
		}
	}
	check(h)
	h.stop()
	h2 := newHarness(t)
	h2.engine.store = h.store
	h2.book, err = state.OpenBook(h.store, h2.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	h2.engine.book = h2.book
	start(h2)
	h2.advance(2 * batchStartInterval)
	check(h2)
	data, err := os.ReadFile(filepath.Join(h.dir, "retry-missing.json"))
	if err != nil {
		t.Fatal(err)
	}
	var disk retryBatch
	if err = json.Unmarshal(data, &disk); err != nil || disk.Items[0] != first.Items[0] {
		t.Errorf("disk: %+v %v", disk.Items, err)
	}
}

func TestBatchMissingClaimSaveFailure(t *testing.T) {
	h := newHarness(t)
	c := BatchCommit{PreviewID: "blocked", BatchID: "old", Account: "me", All: true}
	b := retryBatch{Commit: c, Items: []BatchItem{{Key: state.NewPRKey("o", "bad", 1), RequestID: "r1", Status: "queued"}, {Key: state.NewPRKey("o", "bad", 2), RequestID: "r2", Status: "queued"}}}
	if err := h.engine.saveBatch(&b); err != nil {
		t.Fatal(err)
	}
	h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad")}
	h.start()
	defer h.stop()
	h.releasePoll()
	path := filepath.Join(h.dir, "retry-blocked.json")
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	checkIndex := func(active bool) {
		t.Helper()
		index, err := h.engine.ActiveBatchRetries(h.ctx)
		if err != nil || index.Account != c.Account || active && (len(index.IDs) != 1 || index.IDs[0] != c.BatchID) || !active && len(index.IDs) != 0 {
			t.Fatalf("active=%t, index=%+v, err=%v", active, index, err)
		}
	}
	checkIndex(true)
	// Discovery must not stage or persist repairs while enumerating IDs.
	var untouched bool
	if err := h.engine.call(h.ctx, func() error {
		got := h.engine.batches[c.BatchID]
		untouched = len(got.pendingReceipts) == 0 && got.Items[0].Status == "queued" && got.Items[1].Status == "queued"
		return nil
	}); err != nil || !untouched {
		t.Fatalf("discovery changed missing claims: %v", err)
	}
	check := func(done bool) {
		t.Helper()
		for _, read := range []func() (BatchProgress, error){func() (BatchProgress, error) { return h.engine.BatchRetryProgress(h.ctx, c.BatchID) }, func() (BatchProgress, error) { return h.engine.CommitBatchRetry(h.ctx, c) }} {
			p, err := read()
			if err != nil || p.Done != done || len(p.Items) != 2 {
				t.Fatalf("progress %+v %v", p, err)
			}
			for n, i := range p.Items {
				if i.RequestID != b.Items[n].RequestID || h.book.Request(i.Key) != nil {
					t.Fatal(i)
				}
				if done {
					if i.Status != "skipped" || i.Reason != "request_missing" {
						t.Fatal(i)
					}
				} else if i.Status != "deferred" || i.Reason != "storage" {
					t.Fatal(i)
				}
			}
		}
	}
	check(false)
	checkIndex(true)
	h.advance(batchStartInterval)
	check(false)
	checkIndex(true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	h.advance(batchStartInterval)
	check(true)
	checkIndex(false)
	h.expectNoStart()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved retryBatch
	if err = json.Unmarshal(data, &saved); err != nil || len(saved.Items) != 2 {
		t.Fatal(err)
	}
	for _, i := range saved.Items {
		if i.Status != "skipped" || i.Reason != "request_missing" {
			t.Fatal(i)
		}
	}
}
