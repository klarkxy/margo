package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

func TestBatchCurrentSnapshot(t *testing.T) {
	for _, tc := range []struct{ source, login string }{{"watch", "me"}, {"manual", "me"}, {"watch", "other"}} {
		t.Run(tc.source+"-"+tc.login, func(t *testing.T) {
			q := newPrepareQueue(t, nil, false)
			q.online.Store(true)
			e := q.engine
			k := state.NewPRKey("o", "bad", 2)
			ev := state.AttemptEvent{Ev: state.EvPreflightFailed, ID: "prior", PR: k.String(), Head: "abc", Login: tc.login, At: q.clock.Now().Add(-time.Hour), Trigger: tc.source, Retry: policy.MaxRetries, Outcome: state.OutcomeFailed, ErrorClass: "github_transient"}
			if err := e.call(q.ctx, func() error {
				if err := q.store.AppendAttempt(ev); err != nil {
					return err
				}
				e.indexPreflightFailure(e.pr(k), ev)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p, err := e.PreviewBatchRetry(q.ctx, BatchFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = e.CommitBatchRetry(q.ctx, BatchCommit{BatchID: "snapshot", Account: p.Account, PreviewID: p.ID, All: true}); err != nil {
				t.Fatal(err)
			}
			a := q.awaitStarted()
			q.barrier()
			v := e.Snapshot().PRs[0]
			s := v.Current
			if v.Running == nil || v.Request == nil || s.State != "running" || s.Attempts != 1 || s.Latest == nil || s.Latest.ID != a.ID || s.LastFailure != nil {
				t.Errorf("running: %+v", s)
			}
			q.finishAndWait(a.ID, ExecResult{Err: &gh.APIError{Status: 503}})
			q.barrier()
			v = e.Snapshot().PRs[0]
			s = v.Current
			if tc.login != "me" {
				if s.State != "unknown" || s.LastFailure != nil && s.LastFailure.ID == ev.ID {
					t.Fatalf("foreign failure: %+v", s)
				}
				return
			}
			want := a.ID
			if tc.source == "watch" {
				want = ev.ID
			}
			if v.Request != nil || v.Reason != policy.ReasonFailed || s.State != "failed" || s.LastFailure == nil || s.LastFailure.ID != want || s.Attempts != 1 {
				t.Fatalf("want %s: %+v", want, s)
			}
			if s.RetryEligible == nil || !*s.RetryEligible || v.Last == nil || v.Last.ID != a.ID {
				t.Fatalf("missing retry evidence: %+v", v)
			}
			if tc.source == "watch" {
				target := ReviewTarget{AttemptID: want, Head: "abc", Account: "me"}
				for _, stale := range []string{"", "different"} {
					target.LastAttemptID = stale
					if _, err = e.RetryFailed(q.ctx, k, state.ReviewParams{}, target); !errors.Is(err, ErrReviewChanged) {
						t.Fatalf("stale batch anchor %q: %v", stale, err)
					}
				}
				target.LastAttemptID = a.ID
				if _, err = e.RetryFailed(q.ctx, k, state.ReviewParams{}, target); err != nil {
					t.Fatal(err)
				}
				retry := q.awaitStarted()
				if retry.Trigger != policy.TriggerManual || retry.ExpectedHead != "abc" {
					t.Fatalf("retry: %+v", retry)
				}
				q.finishAndWait(retry.ID, ExecResult{})
			}
		})
	}
}

func TestBatchStopHeld(t *testing.T) {
	for _, mode := range []string{"normal", "cleanup_failure", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			q := newPrepareQueue(t, nil, false)
			q.online.Store(true)
			c := seedBatch(t, q.harness, 1)
			if _, err := q.engine.CommitBatchRetry(q.ctx, c); err != nil {
				t.Fatal(err)
			}
			a := q.awaitStarted()
			p, err := q.engine.StopBatchRetry(q.ctx, c.BatchID)
			if err != nil || p.Done || !p.Stopped || p.Items[0].Status != "running" {
				t.Fatalf("stop: %+v %v", p, err)
			}
			path := filepath.Join(q.dir, "prs", "o~bad~2.json")
			if mode == "cleanup_failure" {
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "replacement" {
				if err := q.book.SetRequest(a.PR, state.Request{ID: "other", Via: "tray", RequestedAt: q.clock.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			v := q.finishAndWait(a.ID, ExecResult{Err: gh.ErrReadHeld})
			if v.ErrorClass != stoppedHeldClass {
				t.Fatal(v)
			}
			if mode == "cleanup_failure" {
				pending, err := q.engine.BatchRetryProgress(q.ctx, c.BatchID)
				if err != nil || pending.Done || pending.Items[0].Reason != "storage" {
					t.Fatalf("pending %+v %v", pending, err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".saved", path); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "replacement" {
				if r := q.book.Request(a.PR); r == nil || r.ID != "other" {
					t.Fatal(r)
				}
				return
			}
			q.advance(2 * batchStartInterval)
			q.expectNoStart()
			p, err = q.engine.BatchRetryProgress(q.ctx, c.BatchID)
			if err != nil || !p.Done || !p.Stopped || p.Items[0].Status != "stopped" || q.recovered.Load() != 1 {
				t.Fatalf("after hold: %+v %v reads=%d", p, err, q.recovered.Load())
			}
			if q.book.Request(a.PR) != nil {
				t.Fatal("stopped request retained")
			}
			originalID := p.Items[0].AttemptID
			preview := func(h *harness) BatchPreview {
				t.Helper()
				p, err := h.engine.PreviewBatchRetry(h.ctx, BatchFilter{})
				if err != nil || len(p.Items) != 1 || p.Retryable != 1 || p.Items[0].AttemptID != originalID {
					t.Errorf("retry preview: %+v %v", p, err)
				}
				return p
			}
			preview(q.harness)
			q.stop()
			h := newHarness(t)
			h.engine.store = q.store
			h.book, err = state.OpenBook(q.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			h.engine.book = h.book
			h.engine.executor = queueExecutor{h.exec, q.checks.GitHub()}
			h.engine.watcher = localReads{h.watcher, q.checks.GitHub()}
			h.watcher.results = []watch.Result{pullResult("o/bad", "o", "bad", openPull(2, "me", "abc"))}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(6 * time.Minute)
			h.expectNoStart()
			p, err = h.engine.BatchRetryProgress(h.ctx, c.BatchID)
			if err != nil || !p.Done || p.Items[0].Status != "stopped" {
				t.Fatalf("restart: %+v %v", p, err)
			}
			fresh := preview(h)
			next, err := h.engine.CommitBatchRetry(h.ctx, BatchCommit{PreviewID: fresh.ID, BatchID: "explicit-new", Account: fresh.Account, All: true})
			if err != nil || len(next.Items) != 1 || next.Items[0].RequestID == "" || next.Items[0].RequestID == a.RequestID {
				t.Fatalf("new batch: %+v %v", next, err)
			}
			retry := h.awaitStarted()
			if retry.Trigger != policy.TriggerBatchRetry || retry.RequestID != next.Items[0].RequestID || retry.ExpectedHead != a.Head {
				t.Fatal(retry)
			}
			if result := h.finishAndWait(retry.ID, ExecResult{Draft: draftFor("o", "bad", 2, "abc")}); result.Outcome != state.OutcomeSucceeded || result.DraftID == "" {
				t.Fatal(result)
			}
			if after, err := h.engine.PreviewBatchRetry(h.ctx, BatchFilter{}); err != nil || after.Retryable != 0 || after.Skipped["succeeded"] != 1 {
				t.Fatalf("after success: %+v %v", after, err)
			}
			h.advance(2 * batchStartInterval)
			h.expectNoStart()
			if old, err := h.engine.CommitBatchRetry(h.ctx, c); err != nil || !old.Stopped || !old.Done || old.Items[0].Status != "stopped" {
				t.Fatalf("old batch: %+v %v", old, err)
			}
		})
	}
}
