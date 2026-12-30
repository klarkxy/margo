package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func TestEngineSkipsNoOpIncrementalAndRecordsCoveredHead(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Interval = "1m"
	h.cfg.Watch.Debounce = "1ms"
	noChecks := false
	h.cfg.Watch.WaitForChecks = &noChecks
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{{
				Repo: "o/r", Owner: "o", RepoName: "r",
				Pulls: []gh.Pull{openPull(1, "me", "h2")},
			}},
		},
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{{
				Repo: "o/r", Owner: "o", RepoName: "r",
				Pulls: []gh.Pull{openPull(1, "me", "h2")},
			}},
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	a := h.awaitStarted()
	if a.Trigger != policy.TriggerWatch || a.Head != "h2" {
		t.Fatalf("attempt = %+v, want watch on h2", a)
	}
	pull := openPull(1, "me", "h2")
	v := h.finishAndWait(a.ID, ExecResult{SkippedNoOp: true, Pull: &pull})
	if v.Outcome != state.OutcomeSucceeded {
		t.Fatalf("outcome = %q, want %q", v.Outcome, state.OutcomeSucceeded)
	}
	if v.DraftID != "" {
		t.Fatalf("DraftID = %q, want empty for no-op skip", v.DraftID)
	}
	if v.Publish == nil || v.Publish.Status != "skipped" {
		t.Fatalf("Publish = %+v, want skipped", v.Publish)
	}

	k := state.NewPRKey("o", "r", 1)
	tracked, _, reviewedHeads := h.book.Facts(k)
	coveredHeads := h.book.CoveredHeads(k)
	if !tracked || !coveredHeads["h2"] || reviewedHeads["h2"] {
		t.Fatalf("Facts/CoveredHeads = (tracked=%v reviewed=%v covered=%v), want h2 in coveredHeads only", tracked, reviewedHeads, coveredHeads)
	}

	// Verify persistence across reopening Book from disk.
	reopened, err := state.OpenBook(h.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	tracked2, _, reviewedHeads2 := reopened.Facts(k)
	coveredHeads2 := reopened.CoveredHeads(k)
	if !tracked2 || !coveredHeads2["h2"] || reviewedHeads2["h2"] {
		t.Fatalf("reopened Facts/CoveredHeads = (tracked=%v reviewed=%v covered=%v), want h2 persisted in coveredHeads only", tracked2, reviewedHeads2, coveredHeads2)
	}

	// Subsequent poll on the same head must NOT start another watch review.
	h.advance(2 * time.Minute)
	h.releasePoll()
	h.advance(5 * time.Millisecond)
	h.expectNoStart()
	snap := h.engine.Snapshot()
	var found *PRView
	for i := range snap.PRs {
		if snap.PRs[i].Key == k {
			found = snap.PRs[i]
			break
		}
	}
	if found == nil || found.Running != nil {
		t.Fatalf("PR view = %+v, want idle", found)
	}
	if found.Reason != policy.ReasonAlreadyReviewed {
		t.Fatalf("Reason = %q, want ReasonAlreadyReviewed", found.Reason)
	}

	// Explicit manual request on the covered head MUST still run and produce a draft.
	if _, err := h.engine.Request(context.Background(), k, state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual {
		t.Fatalf("manual trigger = %q, want manual", manual.Trigger)
	}
	mv := h.finishAndWait(manual.ID, ExecResult{Draft: draftFor("o", "r", 1, "h2")})
	if mv.Outcome != state.OutcomeSucceeded || mv.DraftID == "" {
		t.Fatalf("manual finish = %+v, want succeeded with draft", mv)
	}
}

func TestEnginePreflightSkipsNoOpSyncWithoutCreatingAttempt(t *testing.T) {
	b0 := strings.Repeat("1", 40)
	b1 := strings.Repeat("2", 40)
	h1 := strings.Repeat("a", 40)
	h2 := strings.Repeat("b", 40)
	h3 := strings.Repeat("c", 40)

	prFile := gh.CompareFile{
		SHA:       strings.Repeat("d", 40),
		Filename:  "app.go",
		Status:    "modified",
		Additions: 1,
		Deletions: 0,
		Changes:   1,
		Patch:     "@@ -1,2 +1,3 @@\n package app\n+// feature\n func Run() {}",
	}
	changedPRFile := prFile
	changedPRFile.SHA = strings.Repeat("e", 40)
	changedPRFile.Patch = "@@ -1,2 +1,4 @@\n package app\n+// feature\n+// real edit\n func Run() {}"
	unrelatedFile := gh.CompareFile{
		SHA:       strings.Repeat("f", 40),
		Filename:  "docs/dev.md",
		Status:    "modified",
		Additions: 1,
		Deletions: 0,
		Changes:   1,
		Patch:     "@@ -1 +1,2 @@\n # dev\n+update",
	}

	type compareResp struct {
		Status       string `json:"status"`
		AheadBy      int    `json:"ahead_by"`
		BehindBy     int    `json:"behind_by"`
		TotalCommits int    `json:"total_commits"`
		BaseCommit   struct {
			SHA string `json:"sha"`
		} `json:"base_commit"`
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
		Files []gh.CompareFile `json:"files"`
	}
	makeCmp := func(status, base, mergeBase string, ahead, behind int, files []gh.CompareFile) compareResp {
		r := compareResp{Status: status, AheadBy: ahead, BehindBy: behind, TotalCommits: ahead, Files: files}
		r.BaseCommit.SHA = base
		r.MergeBaseCommit.SHA = mergeBase
		return r
	}

	var currentHead atomic.Value
	currentHead.Store(h2)
	var compareCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		head := currentHead.Load().(string)
		switch r.URL.Path {
		case "/repos/acme/app/pulls/1":
			fmt.Fprintf(w, `{"number":1,"state":"open","title":"Feature","html_url":"https://github.com/acme/app/pull/1","user":{"login":"me"},"author_association":"OWNER","mergeable":true,"mergeable_state":"clean","head":{"sha":%q},"base":{"repo":{"full_name":"acme/app"},"sha":%q,"ref":"dev"}}`, head, b1)
		case "/repos/acme/app/compare/" + b1 + "..." + h2:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCmp("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}))
		case "/repos/acme/app/compare/" + b0 + "..." + h1:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCmp("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}))
		case "/repos/acme/app/compare/" + h1 + "..." + h2:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCmp("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelatedFile}))
		case "/repos/acme/app/compare/" + b0 + "..." + b1:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCmp("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelatedFile}))
		case "/repos/acme/app/compare/" + b1 + "..." + h3:
			compareCalls.Add(1)
			_ = json.NewEncoder(w).Encode(makeCmp("ahead", b1, b1, 3, 0, []gh.CompareFile{changedPRFile}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h := newHarness(t)
	client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	h.engine.executor = queueExecutor{h.exec, client}
	h.engine.watcher = localReads{h.watcher, client}
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Interval = "1m"
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Repos = []store.RepoConfig{{Name: "acme/app"}}
	noChecks := false
	h.cfg.Watch.WaitForChecks = &noChecks

	// Seed a published review on h1.
	k := state.NewPRKey("acme", "app", 1)
	baseline := store.Draft{
		Owner:   "acme",
		Repo:    "app",
		Number:  1,
		BaseSHA: b0,
		HeadSHA: h1,
		Model:   "fake",
	}
	if err := h.book.SaveDraft(&baseline); err != nil {
		t.Fatal(err)
	}
	if err := h.book.MarkDraftPosted(baseline.ID, store.PostRecord{ReviewID: 10, PostedAt: h.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := h.book.SetTracked(k); err != nil {
		t.Fatal(err)
	}

	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{{
				Repo: "acme/app", Owner: "acme", RepoName: "app",
				Pulls: []gh.Pull{openPull(1, "me", h2)},
			}},
		},
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{{
				Repo: "acme/app", Owner: "acme", RepoName: "app",
				Pulls: []gh.Pull{openPull(1, "me", h2)},
			}},
		},
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{{
				Repo: "acme/app", Owner: "acme", RepoName: "app",
				Pulls: []gh.Pull{openPull(1, "me", h3)},
			}},
		},
	}

	h.start()
	defer h.stop()

	waitUntil := func(label string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", label)
	}

	// 1. Poll observes pure merge sync h2 -> preflight fast-skips without starting any attempt!
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	waitUntil("covered head "+h2, func() bool {
		return h.book.CoveredHeads(k)[h2]
	})
	h.expectNoStart()
	if compareCalls.Load() == 0 {
		t.Fatal("expected GitHub Compare API to be called during preflight fast-skip")
	}

	// Verify NO noisy attempt or skipped publication was recorded in the PR timeline!
	if attempts := h.engine.PRAttempts(k, "", 20); len(attempts) != 0 {
		t.Fatalf("PRAttempts = %+v, want 0 attempts for preflight-skipped no-op sync", attempts)
	}
	// Verify watch quota was not consumed.
	if summary := h.engine.StatusSummary(h.clock.Now()); summary.WatchHour != 0 || summary.WatchDay != 0 {
		t.Fatalf("watch quota charged on no-op sync: %+v", summary)
	}
	// Verify PR status is cleanly idle / already_reviewed / done.
	waitUntil("idle done snapshot", func() bool {
		for _, pv := range h.engine.Snapshot().PRs {
			if pv.Key == k {
				return pv.Action == policy.ActionIdle && pv.Reason == policy.ReasonAlreadyReviewed &&
					pv.Current != nil && pv.Current.State == "done"
			}
		}
		return false
	})

	// Verify covered head persists across book reopen.
	reopened, err := state.OpenBook(h.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened.CoveredHeads(k)[h2] {
		t.Fatalf("reopened CoveredHeads = %v, want %s", reopened.CoveredHeads(k), h2)
	}

	// 2. Subsequent poll on h2 stays completely idle.
	h.advance(2 * time.Minute)
	h.releasePoll()
	h.advance(5 * time.Millisecond)
	h.expectNoStart()

	// 3. Explicit manual request on h2 MUST still run!
	if _, err := h.engine.Request(context.Background(), k, state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	manual := h.awaitStarted()
	if manual.Trigger != policy.TriggerManual || manual.Head != h2 {
		t.Fatalf("manual attempt = %+v, want manual on %s", manual, h2)
	}
	mv := h.finishAndWait(manual.ID, ExecResult{Draft: draftFor("acme", "app", 1, h2)})
	if mv.Outcome != state.OutcomeSucceeded || mv.DraftID == "" {
		t.Fatalf("manual finish = %+v, want succeeded with draft", mv)
	}

	// 4. Subsequent push h3 with REAL code changes MUST start a watch review!
	currentHead.Store(h3)
	h.advance(2 * time.Minute)
	h.releasePoll()
	h.advance(5 * time.Millisecond)
	watchAtt := h.awaitStarted()
	if watchAtt.Trigger != policy.TriggerWatch || watchAtt.Head != h3 {
		t.Fatalf("watch attempt on real change = %+v, want watch on %s", watchAtt, h3)
	}
	h.finishAndWait(watchAtt.ID, ExecResult{Draft: draftFor("acme", "app", 1, h3)})
}

func TestEnginePreflightNoOpGuards(t *testing.T) {
	b0 := strings.Repeat("1", 40)
	b1 := strings.Repeat("2", 40)
	h1 := strings.Repeat("a", 40)
	h2 := strings.Repeat("b", 40)
	prFile := gh.CompareFile{
		SHA:       strings.Repeat("d", 40),
		Filename:  "app.go",
		Status:    "modified",
		Additions: 1,
		Changes:   1,
		Patch:     "@@ -1,2 +1,3 @@\n package app\n+// feature\n func Run() {}",
	}
	unrelated := gh.CompareFile{
		SHA:       strings.Repeat("f", 40),
		Filename:  "docs/dev.md",
		Status:    "modified",
		Additions: 1,
		Changes:   1,
		Patch:     "@@ -1 +1,2 @@\n # dev\n+update",
	}
	type compareResp struct {
		Status       string `json:"status"`
		AheadBy      int    `json:"ahead_by"`
		BehindBy     int    `json:"behind_by"`
		TotalCommits int    `json:"total_commits"`
		BaseCommit   struct {
			SHA string `json:"sha"`
		} `json:"base_commit"`
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
		Files []gh.CompareFile `json:"files"`
	}
	makeCmp := func(status, base, mergeBase string, ahead, behind int, files []gh.CompareFile) compareResp {
		r := compareResp{Status: status, AheadBy: ahead, BehindBy: behind, TotalCommits: ahead, Files: files}
		r.BaseCommit.SHA = base
		r.MergeBaseCommit.SHA = mergeBase
		return r
	}

	t.Run("ineligible live PR during preflight does not record covered head", func(t *testing.T) {
		var detailCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/app/pulls/1":
				detailCalls.Add(1)
				// Detail response shows the conversation was locked (without write access).
				fmt.Fprintf(w, `{"number":1,"state":"open","locked":true,"title":"Feature","html_url":"https://github.com/acme/app/pull/1","user":{"login":"alice"},"author_association":"MEMBER","mergeable":true,"mergeable_state":"clean","head":{"sha":%q},"base":{"repo":{"full_name":"acme/app"},"sha":%q,"ref":"dev"}}`, h2, b1)
			case "/repos/acme/app/compare/" + b1 + "..." + h2:
				_ = json.NewEncoder(w).Encode(makeCmp("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}))
			case "/repos/acme/app/compare/" + b0 + "..." + h1:
				_ = json.NewEncoder(w).Encode(makeCmp("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}))
			case "/repos/acme/app/compare/" + h1 + "..." + h2:
				_ = json.NewEncoder(w).Encode(makeCmp("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelated}))
			case "/repos/acme/app/compare/" + b0 + "..." + b1:
				_ = json.NewEncoder(w).Encode(makeCmp("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelated}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		h := newHarness(t)
		client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
		h.engine.executor = queueExecutor{h.exec, client}
		h.engine.watcher = localReads{h.watcher, client}
		h.watcher.scopes["acme/app"] = policy.RepoScope{Watched: true, WriteReview: false}
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Repos = []store.RepoConfig{{Name: "acme/app"}}
		noChecks := false
		h.cfg.Watch.WaitForChecks = &noChecks

		k := state.NewPRKey("acme", "app", 1)
		baseline := store.Draft{Owner: "acme", Repo: "app", Number: 1, BaseSHA: b0, HeadSHA: h1, Model: "fake"}
		if err := h.book.SaveDraft(&baseline); err != nil {
			t.Fatal(err)
		}
		if err := h.book.MarkDraftPosted(baseline.ID, store.PostRecord{ReviewID: 1, PostedAt: h.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := h.book.SetTracked(k); err != nil {
			t.Fatal(err)
		}

		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "acme/app", Owner: "acme", RepoName: "app", Pulls: []gh.Pull{openPull(1, "alice", h2)}}},
		}}

		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		settled := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if detailCalls.Load() > 0 {
				for _, pv := range h.engine.Snapshot().PRs {
					if pv.Key == k && pv.Action == policy.ActionIdle && pv.Reason == policy.ReasonLockedNoAccess {
						settled = true
						break
					}
				}
				if settled {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		if !settled {
			t.Fatalf("timed out waiting for locked PR to settle as ReasonLockedNoAccess; detailCalls=%d", detailCalls.Load())
		}
		h.expectNoStart()
		if h.book.CoveredHeads(k)[h2] {
			t.Fatalf("ineligible locked PR must not record covered head %s", h2)
		}
	})

	t.Run("retry after preflight failure transitions current state to done on fast skip", func(t *testing.T) {
		var failFirst atomic.Bool
		failFirst.Store(true)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/app/pulls/1":
				if failFirst.Swap(false) {
					// Abrupt EOF triggers a retryable transport preflight failure
					// without entering the read gate's probe-only recovery mode.
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
							return
						}
					}
					http.Error(w, "temporary error", http.StatusServiceUnavailable)
					return
				}
				fmt.Fprintf(w, `{"number":1,"state":"open","title":"Feature","html_url":"https://github.com/acme/app/pull/1","user":{"login":"me"},"author_association":"OWNER","mergeable":true,"mergeable_state":"clean","head":{"sha":%q},"base":{"repo":{"full_name":"acme/app"},"sha":%q,"ref":"dev"}}`, h2, b1)
			case "/repos/acme/app/compare/" + b1 + "..." + h2:
				_ = json.NewEncoder(w).Encode(makeCmp("ahead", b1, b1, 2, 0, []gh.CompareFile{prFile}))
			case "/repos/acme/app/compare/" + b0 + "..." + h1:
				_ = json.NewEncoder(w).Encode(makeCmp("ahead", b0, b0, 1, 0, []gh.CompareFile{prFile}))
			case "/repos/acme/app/compare/" + h1 + "..." + h2:
				_ = json.NewEncoder(w).Encode(makeCmp("ahead", h1, h1, 1, 0, []gh.CompareFile{unrelated}))
			case "/repos/acme/app/compare/" + b0 + "..." + b1:
				_ = json.NewEncoder(w).Encode(makeCmp("ahead", b0, b0, 1, 0, []gh.CompareFile{unrelated}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		h := newHarness(t)
		client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
		h.engine.executor = queueExecutor{h.exec, client}
		h.engine.watcher = localReads{h.watcher, client}
		h.engine.reads = policy.NewGitHubReadGate(h.clock.Now, func(time.Duration) time.Duration { return 0 })
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Repos = []store.RepoConfig{{Name: "acme/app"}}
		noChecks := false
		h.cfg.Watch.WaitForChecks = &noChecks

		k := state.NewPRKey("acme", "app", 1)
		baseline := store.Draft{Owner: "acme", Repo: "app", Number: 1, BaseSHA: b0, HeadSHA: h1, Model: "fake"}
		if err := h.book.SaveDraft(&baseline); err != nil {
			t.Fatal(err)
		}
		if err := h.book.MarkDraftPosted(baseline.ID, store.PostRecord{ReviewID: 1, PostedAt: h.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := h.book.SetTracked(k); err != nil {
			t.Fatal(err)
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "acme/app", Owner: "acme", RepoName: "app", Pulls: []gh.Pull{openPull(1, "me", h2)}}},
		}}

		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		// Wait for the initial preflight failure to be recorded.
		failedRecorded := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if attempts := h.engine.PRAttempts(k, "", 10); len(attempts) > 0 && attempts[0].Outcome == state.OutcomeFailed {
				failedRecorded = true
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if !failedRecorded {
			t.Fatalf("timed out waiting for initial preflight failure attempt; attempts=%+v", h.engine.PRAttempts(k, "", 10))
		}
		// Advance past read cooldown and retry backoff so retry preflight runs.
		h.advance(10 * time.Minute)

		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if h.book.CoveredHeads(k)[h2] {
				for _, pv := range h.engine.Snapshot().PRs {
					if pv.Key == k && pv.Action == policy.ActionIdle && pv.Reason == policy.ReasonAlreadyReviewed &&
						pv.Current != nil && pv.Current.State == "done" {
						return
					}
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("retry fast-skip did not settle to done; snapshot=%+v", h.engine.Snapshot().PRs)
	})

	t.Run("fallback compare marks head checked and does not loop or stall dispatch", func(t *testing.T) {
		var compareCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/app/pulls/1":
				fmt.Fprintf(w, `{"number":1,"state":"open","title":"Feature","html_url":"https://github.com/acme/app/pull/1","user":{"login":"me"},"author_association":"OWNER","mergeable":true,"mergeable_state":"clean","head":{"sha":%q},"base":{"repo":{"full_name":"acme/app"},"sha":%q,"ref":"dev"}}`, h2, b1)
			case "/repos/acme/app/compare/" + b1 + "..." + h2:
				compareCalls.Add(1)
				// Return a compare error/mismatch after a short delay to trigger fallback.
				http.Error(w, "slow/error", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		h := newHarness(t)
		client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
		h.engine.executor = queueExecutor{h.exec, client}
		h.engine.watcher = localReads{h.watcher, client}
		h.cfg.Watch.Debounce = "1ms"
		h.cfg.Repos = []store.RepoConfig{{Name: "acme/app"}}
		noChecks := false
		h.cfg.Watch.WaitForChecks = &noChecks

		k := state.NewPRKey("acme", "app", 1)
		baseline := store.Draft{Owner: "acme", Repo: "app", Number: 1, BaseSHA: b0, HeadSHA: h1, Model: "fake"}
		if err := h.book.SaveDraft(&baseline); err != nil {
			t.Fatal(err)
		}
		if err := h.book.MarkDraftPosted(baseline.ID, store.PostRecord{ReviewID: 1, PostedAt: h.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := h.book.SetTracked(k); err != nil {
			t.Fatal(err)
		}
		h.watcher.results = []watch.Result{{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos:   []watch.RepoPulls{{Repo: "acme/app", Owner: "acme", RepoName: "app", Pulls: []gh.Pull{openPull(1, "me", h2)}}},
		}}

		h.start()
		defer h.stop()
		h.releasePoll()
		h.advance(2 * time.Millisecond)

		att := h.awaitStarted()
		if att.Trigger != policy.TriggerWatch || att.Head != h2 {
			t.Fatalf("attempt = %+v, want watch on %s", att, h2)
		}
		if got := compareCalls.Load(); got != 1 {
			t.Fatalf("compareCalls = %d, want 1", got)
		}
		checkedMarker, err := callActor(h.engine, h.ctx, func() (string, error) {
			pr := h.engine.prs[k]
			if pr == nil {
				return "", nil
			}
			return pr.fastNoOpCheckedHead + "|" + pr.fastNoOpCheckedBaseline, nil
		})
		if err != nil {
			t.Fatalf("inspect checked markers: %v", err)
		}
		wantMarker := h2 + "|" + baseline.ID
		if checkedMarker != wantMarker {
			t.Fatalf("checked markers = %q, want %q", checkedMarker, wantMarker)
		}
		// Finish with a transient error so a retry preflight runs on h2;
		// the recorded marker must prevent a second CompareCommits call.
		h.finishAndWait(att.ID, ExecResult{Err: &gh.APIError{Status: http.StatusServiceUnavailable, Message: "transient"}})
		h.advance(10 * time.Minute)
		retryAtt := h.awaitStarted()
		if retryAtt.Trigger != policy.TriggerWatch || retryAtt.Head != h2 || retryAtt.Retry != 1 {
			t.Fatalf("retry attempt = %+v, want retry 1 on %s", retryAtt, h2)
		}
		if got := compareCalls.Load(); got != 1 {
			t.Fatalf("compareCalls after retry preflight = %d, want 1 (marker should skip duplicate compare)", got)
		}
		h.finishAndWait(retryAtt.ID, ExecResult{Draft: draftFor("acme", "app", 1, h2)})
	})
}
