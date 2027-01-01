package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

type recoveryWatcher struct {
	localReads
	completed chan error
	other     []watch.RepoPulls
}

func (w recoveryWatcher) ProbePRs(ctx context.Context, keys []state.PRKey) map[state.PRKey]watch.ProbedPR {
	return watch.New(watch.Options{GitHub: w.client}).ProbePRs(ctx, keys)
}

func (w recoveryWatcher) Poll(ctx context.Context, cfg store.Config, open map[string]bool) (watch.Result, error) {
	if _, err := w.client.VerifyIdentity(ctx); err != nil {
		w.completed <- err
		return watch.Result{}, err
	}
	pulls, _, err := w.client.ListOpenPulls(ctx, "o", "r", gh.PullsCache{})
	w.completed <- err
	result := pullResult("o/r", "o", "r", pulls...)
	result.Repos = append(result.Repos, w.other...)
	return result, err
}

func TestDiscoveryAfterAllProbeCandidatesCanceled(t *testing.T) {
	testCanceledDiscovery(t, false)
}

func TestCanceledClosureAfterSharedCooldown(t *testing.T) {
	testCanceledDiscovery(t, true)
}

func TestCanceledClosureWithUnrelatedOpenPull(t *testing.T) {
	unrelated := openPull(9, "someone", "unrelated")
	unrelated.Draft = true
	testCanceledDiscovery(t, true, pullResult("o/other", "o", "other", unrelated).Repos...)
}

func TestSharedProbePrefersEligiblePullInOtherRepo(t *testing.T) {
	testCanceledDiscovery(t, true, pullResult("o/other", "o", "other", openPull(9, "me", "new")).Repos...)
}

func TestIncompleteScanYieldsClosureProbe(t *testing.T) {
	for _, source := range []string{"mixed", "duplicate-page"} {
		t.Run(source, func(t *testing.T) {
			var pulls []gh.Pull
			for i := 9; i < 29; i++ {
				pulls = append(pulls, openPull(i, "me", "new"))
			}
			list := pullResult("o/other", "o", "other", pulls...).Repos[0]
			invalid := gh.Pull{Number: 9, State: "open"}
			if source == "mixed" {
				list.Pulls = append(list.Pulls, invalid)
			} else {
				list.UpdatedCache.Pages = []gh.PullsPage{{Pulls: pulls}, {Pulls: []gh.Pull{invalid}}}
			}
			testCanceledDiscovery(t, true, list)
		})
	}
}
func testCanceledDiscovery(t *testing.T, empty bool, other ...watch.RepoPulls) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	var lists, details, old atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/repos/o/r/pulls":
			lists.Add(1)
			if empty {
				fmt.Fprint(w, "[]")
				return
			}
			fmt.Fprint(w, `[{"number":2,"state":"open","user":{"login":"me"},"head":{"sha":"new"},"author_association":"MEMBER"}]`)
		case "/repos/o/other/pulls/9":
			details.Add(1)
			fmt.Fprint(w, `{"number":9,"state":"open","user":{"login":"me"},"head":{"sha":"new"},"base":{"repo":{"full_name":"o/other"}},"author_association":"MEMBER"}`)
		case "/repos/o/r/pulls/2":
			details.Add(1)
			fmt.Fprint(w, `{"number":2,"state":"open","user":{"login":"me"},"head":{"sha":"new"},"base":{"repo":{"full_name":"o/r"}},"author_association":"MEMBER"}`)
		default:
			if old.Add(1) > 3 {
				if empty && r.URL.Path == "/repos/o/r/pulls/1" && r.Method == http.MethodGet {
					fmt.Fprint(w, `{"number":1,"state":"closed","base":{"repo":{"full_name":"o/r"}}}`)
					return
				}
				w.Header().Set("Retry-After", "3600")
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	e := h.engine
	done := make(chan error, 5)
	for _, list := range other {
		if !list.ValidRows() {
			h.watcher.scopes[list.Repo] = policy.RepoScope{Watched: true, WriteReview: true, AutoHoldReason: string(policy.ReasonScanUnverified)}
		}
	}
	e.watcher = recoveryWatcher{localReads{h.watcher, c}, done, other}
	e.reads = policy.NewGitHubReadGate(h.clock.Now, func(time.Duration) time.Duration { return 0 })
	ctx := gh.WithReadLimits(e.readContext(h.ctx), time.Minute, h.clock.Now)
	for _, repo := range []string{"r", "s", "t"} {
		if _, err := c.GetPR(ctx, "o", repo, 1); err == nil {
			t.Fatal("expected 503")
		}
	}
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "old"}
	if empty {
		if err := h.book.SaveDraft(&draft); err != nil {
			t.Fatal(err)
		}
	}
	h.start()
	defer h.stop()
	wait := func() error {
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("no poll")
			return nil
		}
	}
	if wait() == nil {
		t.Fatal("early discovery")
	}
	h.barrier()
	for _, repo := range []string{"r", "s", "t"} {
		key := state.NewPRKey("o", repo, 1)
		if err := h.injectOpenPull(key, openPull(1, "me", "old")); err != nil {
			t.Fatal(err)
		}
		if err := e.Cancel(h.ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	h.advance(time.Minute - time.Nanosecond)
	assertNoClaim(t, h)
	if lists.Load() != 0 || old.Load() != 3 {
		t.Fatal("early recovery read")
	}
	h.advance(time.Nanosecond)
	if err := wait(); err != nil {
		t.Fatalf("discovery still blocked: %v", err)
	}
	select {
	case <-h.watcher.recorded:
	case <-time.After(3 * time.Second):
		t.Fatal("list not applied")
	}
	h.barrier()
	if empty {
		if len(other) > 0 {
			h.advance(time.Millisecond)
			v, ok := findPRView(e.Snapshot(), state.NewPRKey("o", "other", 9))
			if !other[0].ValidRows() {
				for _, pull := range other[0].Pulls {
					if !pull.ValidOpen() {
						continue
					}
					observed, found := findPRView(e.Snapshot(), state.NewPRKey("o", "other", pull.Number))
					if !found || observed.Head != pull.HeadSHA || observed.Reason != policy.ReasonScanUnverified {
						t.Fatalf("partial observation: %+v", observed)
					}
				}
			} else if !other[0].Pulls[0].Draft {
				a := h.awaitStarted()
				if a.PR != state.NewPRKey("o", "other", 9) || old.Load() != 3 || details.Load() != 2 {
					t.Fatalf("attempt=%+v old=%d new=%d", a, old.Load(), details.Load())
				}
				h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "other", 9, a.Head)})
				return
			}
			if other[0].ValidRows() && (!ok || v.Eligible || v.State != "open") {
				t.Fatalf("unrelated PR: %+v", v)
			}
		}
		key := state.NewPRKey("o", "r", 1)
		v, ok := findPRView(e.Snapshot(), key)
		if !ok || v.State != "closed" || v.VerificationPending || lists.Load() != 1 || old.Load() != 4 || details.Load() != 0 {
			t.Fatalf("closure=%+v lists=%d recovery reads=%d", v, lists.Load(), old.Load()-3)
		}
		saved, err := h.book.LoadDraft(draft.ID)
		if err != nil || saved.Status != store.DraftStale || h.book.HasOpenDraft(key) {
			t.Fatalf("draft=%+v err=%v", saved, err)
		}
		open, err := callActor(e, h.ctx, func() (bool, error) { return e.openRepos(h.clock.Now())[key.FullName()], nil })
		if err != nil || open {
			t.Fatalf("open=%v err=%v", open, err)
		}
		if s := e.readStatus(key.FullName(), "get_pr"); !s.Probe || !s.Allowed {
			t.Fatalf("first successful probe must still require confirmation: %+v", s)
		}
		assertNoClaim(t, h)
		return
	}
	if old.Load() != 3 {
		t.Fatalf("canceled probes=%d", old.Load()-3)
	}
	for _, v := range e.Snapshot().PRs {
		if v.Key.Number == 1 && (v.VerificationPending || v.Reason != policy.ReasonCanceled) {
			t.Fatalf("canceled PR changed: %+v", v)
		}
	}
	h.advance(time.Millisecond)
	a := h.awaitStarted()
	if a.PR.Number != 2 || a.Head != "new" || lists.Load() != 1 || details.Load() != 2 || len(e.Attempts("", 10)) != 1 {
		t.Fatalf("attempt=%+v lists=%d probes=%d", a, lists.Load(), details.Load())
	}
	h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 2, a.Head)})
}
