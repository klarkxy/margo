package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestReplyScheduleRequests(t *testing.T) {
	h := newHarness(t)
	e := h.engine
	defer h.cancel()
	defer e.bgCancel()
	defer e.pubCancel()
	started := make(chan struct{})
	var calls, unchanged, identity, large, empty atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("unexpected %s", r.Method)
		}
		if r.URL.Path == "/user" {
			identity.Add(1)
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/pulls/comments") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if calls.Add(1) == 121 {
			close(started)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("in-flight reply read survived pause")
			}
			return
		}
		if r.URL.Path == "/repos/o/r0/pulls/comments" {
			large.Add(1)
		}
		if r.URL.Path == "/repos/o/r10/pulls/comments" {
			empty.Add(1)
		}
		if r.Header.Get("If-None-Match") == `"idle"` {
			unchanged.Add(1)
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"idle"`)
		fmt.Fprint(w, "[]")
	}))
	defer server.Close()
	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := c.CurrentUser(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.watcher = localReads{h.watcher, c}
	e.me = "me"
	for i := range 11 {
		name := fmt.Sprintf("r%d", i)
		repo := "o/" + name
		e.discovery.inventory.Repos = append(e.discovery.inventory.Repos, WatchRepo{Name: repo, InScope: true, ReadPulls: string(gh.AccessAvailable)})
		count := 1
		if i == 0 {
			count = 100
		}
		for n := 1; n <= count; n++ {
			k := state.NewPRKey("o", name, n)
			e.pr(k).obs = &policy.Observation{State: "open"}
			if i == 10 {
				continue
			}
			seedReplyPR(t, h, i, n)
		}
	}
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e.book = book
	drain := func() {
		for {
			e.bgWG.Wait()
			select {
			case f := <-e.events:
				f()
			default:
				return
			}
		}
	}
	e.startReplies()
	drain()
	if large.Load() != 1 || empty.Load() != 0 || calls.Load() != 10 {
		t.Fatal(large.Load(), empty.Load(), calls.Load())
	}
	for i := 1; i < 12; i++ {
		h.clock.Advance(5*time.Minute - time.Second)
		drain()
		if calls.Load() != int32(i*10) {
			t.Fatal("early poll")
		}
		h.clock.Advance(time.Second)
		drain()
	}
	t.Logf("one hour: %d list GETs, %d HTTP 304, %d identity GET, inactive %d", calls.Load(), unchanged.Load(), identity.Load(), empty.Load())
	if calls.Load() != 120 || unchanged.Load() != 110 || identity.Load() != 1 || empty.Load() != 0 || large.Load() != 12 {
		t.Fatal("request budget")
	}
	h.clock.Advance(5 * time.Minute)
	(<-e.events)()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no request")
	}
	inventory := e.discovery.inventory
	paused := make(chan error, 1)
	go func() { paused <- e.SetPaused(t.Context(), true) }()
	(<-e.events)()
	if err := <-paused; err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Hour)
	e.startReplies()
	drain()
	if calls.Load() != 121 {
		t.Fatal("polled while paused")
	}
	// Resume waits for the next successful discovery inventory.
	e.discovery.inventory = inventory
	e.paused = false
	e.startReplies()
	drain()
	if calls.Load() != 131 {
		t.Fatal("resume", calls.Load())
	}
	e.beginShutdown()
	h.clock.Advance(time.Hour)
	drain()
	if calls.Load() != 131 {
		t.Fatal("polled after shutdown")
	}
}

func seedReplyPR(t *testing.T, h *harness, i, n int) {
	name := fmt.Sprintf("r%d", i)
	repo := "o/" + name
	k := state.NewPRKey("o", name, n)
	d := store.Draft{ID: fmt.Sprintf("d-%d-%d", i, n), Owner: "o", Repo: name, Number: n, Status: store.DraftPosted, Posted: &store.PostRecord{ReviewID: int64(n), PublisherID: 9, RootCommentIDs: map[string]int64{}}}
	doc := state.PRDoc{Key: k, Repo: repo, Number: n, Tracked: true}
	for j := range 2 {
		f := finding.Finding{ID: fmt.Sprintf("f%d", j), Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
		root := int64(n*2 + j)
		d.Posted.RootCommentIDs[f.ID] = root
		d.Findings = append(d.Findings, f)
		doc.Findings = append(doc.Findings, state.FindingEntry{PRFinding: store.PRFinding{Repo: repo, Number: n, PostedDraftID: d.ID, Finding: f, CommentID: root, Status: store.PRFindingOpen}})
	}
	doc.Drafts = []store.Draft{d}
	if err := h.store.SavePR(doc); err != nil {
		t.Fatal(err)
	}
}

func TestReplyPending(t *testing.T) {
	for _, mode := range []string{"open", "waiting", "unknown", "absent", "fast", "slow"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			e := h.engine
			defer h.cancel()
			defer e.bgCancel()
			defer e.pubCancel()
			var offset time.Duration
			if mode == "fast" {
				offset = -2 * time.Hour
			} else if mode == "slow" {
				offset = 2 * time.Hour
			}
			serverNow := func() time.Time { return h.clock.Now().Add(offset) }
			start := serverNow()
			var calls, identity, permissions atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Date", serverNow().Format(http.TimeFormat))
				switch r.URL.Path {
				case "/user":
					identity.Add(1)
					fmt.Fprint(w, `{"id":9,"login":"me"}`)
					return
				case "/repos/o/r0/pulls/comments":
					calls.Add(1)
				default:
					permissions.Add(1)
					t.Errorf("unexpected %s", r.URL)
					http.NotFound(w, r)
					return
				}
				since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since"))
				if err != nil {
					t.Error(err)
				}
				at := start.Add(time.Minute)
				if serverNow().Before(at) || !since.Before(at) {
					fmt.Fprint(w, "[]")
					return
				}
				fmt.Fprintf(w, `[{"id":5000,"in_reply_to_id":2,"body":"old","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r0/pulls/1"},{"id":5001,"in_reply_to_id":2,"body":"reply","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r0/pulls/1"}]`, start.Add(-2*time.Minute).Format(time.RFC3339), at.Format(time.RFC3339), r.Host, at.Format(time.RFC3339), at.Format(time.RFC3339), r.Host)
			}))
			defer s.Close()
			c := &gh.Client{BaseURL: s.URL, HTTP: s.Client()}
			if _, err := c.CurrentUser(t.Context()); err != nil {
				t.Fatal(err)
			}
			e.watcher = localReads{h.watcher, c}
			e.me = "me"
			for i, access := range []gh.AccessState{gh.AccessAvailable, gh.AccessNoAccess, gh.AccessUndetermined, gh.AccessAvailable, gh.AccessAvailable, gh.AccessAvailable} {
				name := fmt.Sprintf("r%d", i)
				repo := WatchRepo{Name: "o/" + name, InScope: i != 4, ReadPulls: string(access)}
				if i == 3 {
					repo.Scan = "blocked"
				}
				e.discovery.inventory.Repos = append(e.discovery.inventory.Repos, repo)
				seedReplyPR(t, h, i, 1)
				stateName := "open"
				if i == 5 {
					stateName = "closed"
				}
				e.pr(state.NewPRKey("o", name, 1)).obs = &policy.Observation{State: stateName}
			}
			seedReplyPR(t, h, 0, 2)
			e.pr(state.NewPRKey("o", "r0", 2)).obs = &policy.Observation{State: "open"}
			book, err := state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			e.book = book
			drain := func() {
				for {
					e.bgWG.Wait()
					select {
					case f := <-e.events:
						f()
					default:
						return
					}
				}
			}
			e.startReplies()
			drain()
			k := state.NewPRKey("o", "r0", 1)
			a := e.pr(k)
			switch mode {
			case "waiting":
				a.verificationPending = true
			case "unknown":
				a.obs = nil
			case "absent":
				delete(e.prs, k)
			}
			h.clock.Advance(5 * time.Minute)
			drain()
			a = e.pr(k)
			a.obs = &policy.Observation{State: "open"}
			a.verificationPending = false
			h.clock.Advance(5 * time.Minute)
			drain()
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r0")
			t.Logf("list=%d identity=%d permission probes=%d versions=%d since=%s", calls.Load(), identity.Load(), permissions.Load(), len(b.Pending[5001]), b.Since)
			if err != nil || len(b.Pending[5001]) != 1 || calls.Load() != 3 || identity.Load() != 1 || permissions.Load() != 0 || len(b.Pending) != 1 || !b.Since.Equal(start.Add(4*time.Minute)) {
				t.Fatal("lost or duplicated reply", err)
			}
		})
	}
}

func TestReplyRateStopsRound(t *testing.T) {
	h := newHarness(t)
	e := h.engine
	defer h.cancel()
	defer e.bgCancel()
	defer e.pubCancel()
	var reads atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
			return
		}
		reads.Add(1)
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(429)
	}))
	defer s.Close()
	c := &gh.Client{BaseURL: s.URL, HTTP: s.Client()}
	if _, err := c.CurrentUser(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.watcher = localReads{h.watcher, c}
	e.me = "me"
	for i := range 3 {
		seedReplyPR(t, h, i, 1)
		e.discovery.inventory.Repos = append(e.discovery.inventory.Repos, WatchRepo{Name: fmt.Sprintf("o/r%d", i), InScope: true, ReadPulls: string(gh.AccessAvailable)})
	}
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e.book = book
	logs := 0
	e.logf = func(format string, args ...any) {
		if strings.HasPrefix(format, "reply discovery") {
			logs++
		}
	}
	e.startReplies()
	e.bgWG.Wait()
	for len(e.events) > 0 {
		(<-e.events)()
	}
	if reads.Load() != 1 || logs != 1 {
		t.Fatal(reads.Load(), logs)
	}
}

func TestReplySyncNetworkReadDoesNotBlockReviews(t *testing.T) {
	for _, phase := range []string{"poll", "queue_rechecks"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			e := h.engine
			h.cfg.Concurrency = 4
			h.cfg.Watch.Debounce = "0s"
			h.cfg.Watch.Authors = []string{"OWNER"}
			h.cfg.Watch.Who = "all"
			h.watcher.scopes["o/r0"] = policy.RepoScope{Watched: true, WriteReview: true}
			h.watcher.scopes["o/r1"] = policy.RepoScope{Watched: true, WriteReview: true}

			seedReplyPR(t, h, 0, 1)
			seedReplyPR(t, h, 1, 1)
			book, err := state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			e.book = book

			now := h.clock.Now()
			replyAt := now.Add(time.Minute)
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var stage atomic.Int32

			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stage.Load() == 0 {
					w.Header().Set("Date", now.Format(http.TimeFormat))
				} else {
					w.Header().Set("Date", replyAt.Add(time.Minute).Format(http.TimeFormat))
				}
				reply := fmt.Sprintf(`{"id":5001,"in_reply_to_id":2,"pull_request_review_id":1,"user":{"id":43,"login":"bob","type":"User"},"body":"/margo recheck\nverify","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r0/pulls/1"}`, replyAt.Format(time.RFC3339), replyAt.Format(time.RFC3339), r.Host)
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"id":9,"login":"me"}`)
				case "/repos/o/r0/pulls/comments":
					if stage.Load() == 0 {
						fmt.Fprint(w, "[]")
						return
					}
					if phase == "poll" {
						close(entered)
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					fmt.Fprintf(w, "[%s]", reply)
				case "/repos/o/r1/pulls/comments":
					fmt.Fprint(w, "[]")
				case "/repos/o/r0/pulls/1":
					fmt.Fprint(w, `{"number":1,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r0"}},"head":{"sha":"head0"}}`)
				case "/repos/o/r0/pulls/1/comments":
					fmt.Fprintf(w, `[{"id":2,"pull_request_review_id":1,"user":{"id":9}},%s]`, reply)
				case "/repos/o/r0/collaborators/bob/permission":
					if phase == "queue_rechecks" {
						close(entered)
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"bob"}}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer s.Close()

			c := &gh.Client{BaseURL: s.URL, HTTP: s.Client()}
			if _, err := c.CurrentUser(t.Context()); err != nil {
				t.Fatal(err)
			}
			e.watcher = localReads{h.watcher, c}
			e.me = "me"
			e.cfg = h.cfg
			e.settings.Who = "all"
			e.settings.Authors = []string{"OWNER"}
			e.discovery.inventory.Repos = []WatchRepo{
				{Name: "o/r0", InScope: true, ReadPulls: string(gh.AccessAvailable)},
				{Name: "o/r1", InScope: true, ReadPulls: string(gh.AccessAvailable)},
			}
			kSlow := state.NewPRKey("o", "r0", 1)
			kSlow2 := state.NewPRKey("o", "r0", 2)
			kOther := state.NewPRKey("o", "r1", 1)
			kOther2 := state.NewPRKey("o", "r1", 2)
			e.pr(kSlow).obs = &policy.Observation{State: "open", HeadSHA: "head0", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}
			e.pr(kSlow2).obs = &policy.Observation{State: "open", HeadSHA: "h0-2", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}
			e.pr(kOther).obs = &policy.Observation{State: "open", HeadSHA: "head1", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}
			e.pr(kOther2).obs = &policy.Observation{State: "open", HeadSHA: "h1-2", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}

			go e.loop(h.ctx)
			defer func() {
				unblock()
				h.cancel()
				e.pubCancel()
				select {
				case <-e.loopDone:
				case <-time.After(5 * time.Second):
					t.Errorf("%s: cleanup timed out waiting for actor loop", phase)
					return
				}
				bgDone := make(chan struct{})
				go func() { e.bgWG.Wait(); close(bgDone) }()
				select {
				case <-bgDone:
				case <-time.After(5 * time.Second):
					t.Errorf("%s: cleanup timed out waiting for background reply sync", phase)
				}
			}()

			actor := func(fn func()) {
				t.Helper()
				if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			// Bootstrap inboxes at stage 0.
			pass0 := make(chan struct{})
			actor(func() {
				e.startReplies()
				e.replies.onPassDone = append(e.replies.onPassDone, func() { close(pass0) })
			})
			<-pass0

			// Start running reviews on both o/r0#1 and o/r1#1 before reply sync blocks on network I/O.
			actor(func() {
				e.startAttempt(e.pr(kSlow), h.clock.Now(), nil)
				e.startAttempt(e.pr(kOther), h.clock.Now(), nil)
			})
			aSlow := h.awaitStarted()
			aOther := h.awaitStarted()
			if aSlow.PR == kOther {
				aSlow, aOther = aOther, aSlow
			}

			// Start stage 1 reply sync which blocks inside the target GitHub HTTP request.
			stage.Store(1)
			pass1 := make(chan struct{})
			actor(func() {
				e.stopReplies()
				e.startReplies()
				e.replies.onPassDone = append(e.replies.onPassDone, func() { close(pass1) })
			})
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: never reached blocked GitHub read", phase)
			}

			// Verify neither repo holds the write lock during GitHub network I/O.
			var writing0, writing1 bool
			actor(func() {
				writing0 = e.replies.isWriting("o/r0")
				writing1 = e.replies.isWriting("o/r1")
				// Both unrelated repo o/r1#2 AND same repo o/r0#2 must dispatch immediately!
				e.decideAndDispatch([]state.PRKey{kOther2, kSlow2})
			})
			if writing0 || writing1 {
				t.Fatalf("writing lock held during %s network read: r0=%v r1=%v", phase, writing0, writing1)
			}
			started := map[state.PRKey]Attempt{}
			for range 2 {
				a := h.awaitStarted()
				started[a.PR] = a
			}
			if _, ok := started[kOther2]; !ok {
				t.Fatalf("unrelated repo PR %s did not dispatch during %s network read", kOther2, phase)
			}
			if _, ok := started[kSlow2]; !ok {
				t.Fatalf("same repo PR %s did not dispatch during %s network read", kSlow2, phase)
			}

			// Completing reviews on BOTH unrelated repo and same repo must save drafts immediately
			// without deferring into awaitingHandoff while reply sync is blocked on network I/O.
			vOther := h.finishAndWait(aOther.ID, ExecResult{Draft: draftFor("o", "r1", 1, "head1")})
			if vOther.Outcome != state.OutcomeSucceeded || vOther.DraftID == "" {
				t.Fatalf("unrelated repo finish blocked or failed: %+v", vOther)
			}
			vSlow := h.finishAndWait(aSlow.ID, ExecResult{Draft: draftFor("o", "r0", 1, "head0")})
			if vSlow.Outcome != state.OutcomeSucceeded || vSlow.DraftID == "" {
				t.Fatalf("same repo finish blocked or failed: %+v", vSlow)
			}
			h.finishAndWait(started[kOther2].ID, ExecResult{Draft: draftFor("o", "r1", 2, "h1-2")})
			h.finishAndWait(started[kSlow2].ID, ExecResult{Draft: draftFor("o", "r0", 2, "h0-2")})

			// Unblock network I/O and verify reply sync completes and queues comment 5001.
			unblock()
			select {
			case <-pass1:
			case <-time.After(5 * time.Second):
				t.Fatal("reply sync did not finish after unblocking network read")
			}
			h.barrier()
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r0")
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := b.Request(5001); !ok {
				t.Fatalf("reply 5001 lost after network-phase concurrency: %+v", b.Rechecks)
			}
		})
	}
}

func TestReplySyncPerRepoCommitExclusivity(t *testing.T) {
	h := newHarness(t)
	e := h.engine
	h.cfg.Concurrency = 4
	h.cfg.Watch.Debounce = "0s"
	h.cfg.Watch.Authors = []string{"OWNER"}
	h.cfg.Watch.Who = "all"
	h.watcher.scopes["o/r0"] = policy.RepoScope{Watched: true, WriteReview: true}
	h.watcher.scopes["o/r1"] = policy.RepoScope{Watched: true, WriteReview: true}

	seedReplyPR(t, h, 0, 1)
	seedReplyPR(t, h, 1, 1)
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e.book = book

	now := h.clock.Now()
	replyAt := now.Add(time.Minute)
	var stage atomic.Int32
	var blockRepo atomic.Value // string repo name to block in Poll after firstRepo commits
	blockRepo.Store("")
	secondNetEntered, releaseSecondNet := make(chan struct{}), make(chan struct{})
	unblockSecondNet := sync.OnceFunc(func() { close(releaseSecondNet) })
	defer unblockSecondNet()

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stage.Load() == 0 {
			w.Header().Set("Date", now.Format(http.TimeFormat))
		} else {
			w.Header().Set("Date", replyAt.Add(time.Minute).Format(http.TimeFormat))
		}
		for _, idx := range []int{0, 1} {
			name := fmt.Sprintf("r%d", idx)
			repo := "o/" + name
			replyID := 5001 + idx
			reply := fmt.Sprintf(`{"id":%d,"in_reply_to_id":2,"pull_request_review_id":1,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\ncheck","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/%s/pulls/1"}`, replyID, replyAt.Format(time.RFC3339), replyAt.Format(time.RFC3339), r.Host, repo)
			switch r.URL.Path {
			case "/repos/" + repo + "/pulls/comments":
				if stage.Load() == 0 {
					fmt.Fprint(w, "[]")
					return
				}
				if blockRepo.Load().(string) == repo {
					close(secondNetEntered)
					select {
					case <-releaseSecondNet:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprintf(w, "[%s]", reply)
				return
			case "/repos/" + repo + "/pulls/1":
				fmt.Fprintf(w, `{"number":1,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":%q}},"head":{"sha":"head%d"}}`, repo, idx)
				return
			case "/repos/" + repo + "/pulls/1/comments":
				fmt.Fprintf(w, `[{"id":2,"pull_request_review_id":1,"user":{"id":9}},%s]`, reply)
				return
			}
		}
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
			return
		}
		t.Errorf("unexpected path %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer s.Close()

	c := &gh.Client{BaseURL: s.URL, HTTP: s.Client()}
	if _, err := c.CurrentUser(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.watcher = localReads{h.watcher, c}
	e.me = "me"
	e.cfg = h.cfg
	e.settings.Who = "all"
	e.settings.Authors = []string{"OWNER"}
	e.discovery.inventory.Repos = []WatchRepo{
		{Name: "o/r0", InScope: true, ReadPulls: string(gh.AccessAvailable)},
		{Name: "o/r1", InScope: true, ReadPulls: string(gh.AccessAvailable)},
	}
	for _, repo := range []string{"r0", "r1"} {
		for _, num := range []int{1, 2} {
			e.pr(state.NewPRKey("o", repo, num)).obs = &policy.Observation{
				State: "open", HeadSHA: fmt.Sprintf("head-%s-%d", repo, num),
				AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour),
			}
		}
	}

	go e.loop(h.ctx)
	defer func() {
		h.cancel()
		e.pubCancel()
		select {
		case <-e.loopDone:
		case <-time.After(5 * time.Second):
			t.Error("cleanup timed out waiting for actor loop")
			return
		}
		bgDone := make(chan struct{})
		go func() { e.bgWG.Wait(); close(bgDone) }()
		select {
		case <-bgDone:
		case <-time.After(5 * time.Second):
			t.Error("cleanup timed out waiting for background reply sync")
		}
	}()

	actor := func(fn func()) {
		t.Helper()
		if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
			t.Fatal(err)
		}
	}

	// Bootstrap inboxes at stage 0.
	pass0 := make(chan struct{})
	actor(func() {
		e.startReplies()
		e.replies.onPassDone = append(e.replies.onPassDone, func() { close(pass0) })
	})
	<-pass0

	// Start one running review per repo (PR #1).
	k0 := state.NewPRKey("o", "r0", 1)
	k1 := state.NewPRKey("o", "r1", 1)
	actor(func() {
		e.startAttempt(e.pr(k0), h.clock.Now(), nil)
		e.startAttempt(e.pr(k1), h.clock.Now(), nil)
	})
	running := map[string]Attempt{}
	for range 2 {
		a := h.awaitStarted()
		running[a.PR.FullName()] = a
	}

	// Pause the first repo that enters local commit.
	commitEntered := make(chan string, 1)
	releaseCommit := make(chan struct{})
	unblockCommit := sync.OnceFunc(func() { close(releaseCommit) })
	defer unblockCommit()
	var pausedOnce sync.Once

	stage.Store(1)
	pass1 := make(chan struct{})
	actor(func() {
		e.replies.onCommit = func(repo string) {
			pausedOnce.Do(func() {
				commitEntered <- repo
				<-releaseCommit
			})
		}
		e.stopReplies()
		e.startReplies()
		e.replies.onPassDone = append(e.replies.onPassDone, func() { close(pass1) })
	})

	var firstRepo string
	select {
	case firstRepo = <-commitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("no repo entered local commit")
	}
	otherRepo := "o/r1"
	if firstRepo == "o/r1" {
		otherRepo = "o/r0"
	}
	firstOwner, firstName, _ := strings.Cut(firstRepo, "/")
	otherOwner, otherName, _ := strings.Cut(otherRepo, "/")
	kFirstReady := state.NewPRKey(firstOwner, firstName, 2)
	kOtherReady := state.NewPRKey(otherOwner, otherName, 2)
	kFirstRunning := state.NewPRKey(firstOwner, firstName, 1)

	// Block the second repo's network Poll once firstRepo finishes its commit,
	// so we prove firstRepo's afterWrite + dispatch fire immediately without waiting for otherRepo.
	blockRepo.Store(otherRepo)

	var firstWriting, otherWriting, firstRunning, firstReady bool
	actor(func() {
		firstWriting = e.replies.isWriting(firstRepo)
		otherWriting = e.replies.isWriting(otherRepo)
		// Trigger dispatch for both ready PRs: otherRepo must start, firstRepo must wait.
		e.decideAndDispatch([]state.PRKey{kFirstReady, kOtherReady})
		firstRunning = e.pr(kFirstReady).running != nil
		firstReady = e.pr(kFirstReady).ready
	})
	if !firstWriting {
		t.Fatalf("expected %s to hold writing lock during local commit", firstRepo)
	}
	if otherWriting {
		t.Fatalf("unrelated repo %s should not hold writing lock while %s commits", otherRepo, firstRepo)
	}
	if firstRunning || !firstReady {
		t.Fatalf("committing repo %s dispatched while local commit lock was held: running=%v ready=%v", firstRepo, firstRunning, firstReady)
	}
	aOtherReady := h.awaitStarted()
	if aOtherReady.PR != kOtherReady {
		t.Fatalf("started %s, want unrelated repo %s", aOtherReady.PR, kOtherReady)
	}

	// Unrelated repo's finishAttempt must save immediately; committing repo's must defer into awaitingHandoff.
	aOtherRun := running[otherRepo]
	vOther := h.finishAndWait(aOtherRun.ID, ExecResult{Draft: draftFor(otherOwner, otherName, 1, aOtherRun.Head)})
	if vOther.Outcome != state.OutcomeSucceeded || vOther.DraftID == "" {
		t.Fatalf("unrelated repo finish blocked: %+v", vOther)
	}
	h.finishAndWait(aOtherReady.ID, ExecResult{Draft: draftFor(otherOwner, otherName, 2, aOtherReady.Head)})

	aFirstRun := running[firstRepo]
	h.exec.finish(aFirstRun.ID, ExecResult{Draft: draftFor(firstOwner, firstName, 1, aFirstRun.Head)})
	deadline := time.Now().Add(4 * time.Second)
	for {
		waiting := false
		actor(func() { waiting = e.prs[kFirstRunning].running != nil && e.prs[kFirstRunning].running.awaitingHandoff })
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("committing repo %s finishAttempt did not defer into awaitingHandoff", firstRepo)
		}
		time.Sleep(time.Millisecond)
	}

	// Release firstRepo's commit. Its deferred finishAttempt AND ready PR dispatch must
	// complete immediately even while otherRepo is blocked in GitHub network I/O!
	unblockCommit()
	select {
	case <-secondNetEntered:
	case <-time.After(5 * time.Second):
		t.Fatalf("second repo %s did not reach blocked network poll", otherRepo)
	}

	vFirst := h.waitFinish(aFirstRun.ID)
	if vFirst.Outcome != state.OutcomeSucceeded || vFirst.DraftID == "" {
		t.Fatalf("first repo deferred finish did not flush immediately: %+v", vFirst)
	}
	aFirstReady := h.awaitStarted()
	if aFirstReady.PR != kFirstReady {
		t.Fatalf("first repo ready PR did not dispatch immediately: got %s want %s", aFirstReady.PR, kFirstReady)
	}
	h.finishAndWait(aFirstReady.ID, ExecResult{Draft: draftFor(firstOwner, firstName, 2, aFirstReady.Head)})

	unblockSecondNet()
	select {
	case <-pass1:
	case <-time.After(5 * time.Second):
		t.Fatal("reply sync pass did not complete after unblocking second repo")
	}
}

func TestReplySyncShutdownAndPauseDeadlockFree(t *testing.T) {
	for _, mode := range []string{"shutdown_poll", "shutdown_queue", "shutdown_commit_idle", "shutdown_commit", "shutdown_after_begin_during_commit", "pause_commit"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			e := h.engine
			h.cfg.Watch.Debounce = "0s"
			h.cfg.Watch.Authors = []string{"OWNER"}
			h.cfg.Watch.Who = "all"
			h.watcher.scopes["o/r0"] = policy.RepoScope{Watched: true, WriteReview: true}
			seedReplyPR(t, h, 0, 1)
			book, err := state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			e.book = book

			now := h.clock.Now()
			replyAt := now.Add(time.Minute)
			var stage atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()

			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stage.Load() == 0 {
					w.Header().Set("Date", now.Format(http.TimeFormat))
				} else {
					w.Header().Set("Date", replyAt.Add(time.Minute).Format(http.TimeFormat))
				}
				reply := fmt.Sprintf(`{"id":5001,"in_reply_to_id":2,"pull_request_review_id":1,"user":{"id":43,"login":"bob","type":"User"},"body":"/margo recheck\nverify","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r0/pulls/1"}`, replyAt.Format(time.RFC3339), replyAt.Format(time.RFC3339), r.Host)
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"id":9,"login":"me"}`)
				case "/repos/o/r0/pulls/comments":
					if stage.Load() == 0 {
						fmt.Fprint(w, "[]")
						return
					}
					if mode == "shutdown_poll" {
						close(entered)
						<-r.Context().Done()
						return
					}
					fmt.Fprintf(w, "[%s]", reply)
				case "/repos/o/r0/pulls/1":
					fmt.Fprint(w, `{"number":1,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r0"}},"head":{"sha":"head0"}}`)
				case "/repos/o/r0/pulls/1/comments":
					fmt.Fprintf(w, `[{"id":2,"pull_request_review_id":1,"user":{"id":9}},%s]`, reply)
				case "/repos/o/r0/collaborators/bob/permission":
					if mode == "shutdown_queue" {
						close(entered)
						<-r.Context().Done()
						return
					}
					fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"bob"}}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer s.Close()

			c := &gh.Client{BaseURL: s.URL, HTTP: s.Client()}
			if _, err := c.CurrentUser(t.Context()); err != nil {
				t.Fatal(err)
			}
			e.watcher = localReads{h.watcher, c}
			e.me = "me"
			e.cfg = h.cfg
			e.settings.Who = "all"
			e.settings.Authors = []string{"OWNER"}
			e.discovery.inventory.Repos = []WatchRepo{
				{Name: "o/r0", InScope: true, ReadPulls: string(gh.AccessAvailable)},
			}
			k := state.NewPRKey("o", "r0", 1)
			e.pr(k).obs = &policy.Observation{State: "open", HeadSHA: "head0", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}

			var bgDoneOnce sync.Once
			var bgDone chan struct{}
			waitBG := func(timeout time.Duration) bool {
				bgDoneOnce.Do(func() {
					bgDone = make(chan struct{})
					go func() {
						e.bgWG.Wait()
						close(bgDone)
					}()
				})
				select {
				case <-bgDone:
					return true
				case <-time.After(timeout):
					return false
				}
			}
			loopDeadlocked := false
			bgDeadlocked := false
			go e.loop(h.ctx)
			defer func() {
				unblock()
				h.cancel()
				e.pubCancel()
				if loopDeadlocked {
					return
				}
				select {
				case <-e.loopDone:
				case <-time.After(5 * time.Second):
					t.Errorf("%s: cleanup timed out waiting for actor loop", mode)
					return
				}
				if bgDeadlocked {
					return
				}
				if !waitBG(5 * time.Second) {
					t.Errorf("%s: cleanup timed out waiting for background reply sync", mode)
				}
			}()

			actor := func(fn func()) {
				t.Helper()
				if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
					t.Fatal(err)
				}
			}

			// Bootstrap stage 0.
			pass0 := make(chan struct{})
			actor(func() {
				e.startReplies()
				e.replies.onPassDone = append(e.replies.onPassDone, func() { close(pass0) })
			})
			<-pass0

			var runningAttemptID string
			if mode == "shutdown_commit_idle" || mode == "shutdown_commit" || mode == "shutdown_after_begin_during_commit" || mode == "pause_commit" {
				actor(func() {
					e.cfg.Watch.AutoPost = true
					pause := sync.OnceFunc(func() { close(entered); <-release })
					e.replies.onCommit = func(string) { pause() }
					if mode != "shutdown_commit_idle" {
						pr := e.pr(k)
						pr.decision = policy.Decision{Action: policy.ActionRun, Trigger: policy.TriggerWatch, Head: "head0"}
						e.startAttempt(pr, h.clock.Now(), nil)
					}
				})
				if mode != "shutdown_commit_idle" {
					a := h.awaitStarted()
					runningAttemptID = a.ID
				}
			}

			stage.Store(1)
			pass1 := make(chan struct{})
			actor(func() {
				e.stopReplies()
				e.startReplies()
				e.replies.onPassDone = append(e.replies.onPassDone, func() { close(pass1) })
			})
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: never entered barrier", mode)
			}

			waitAwaitingHandoff := func() {
				t.Helper()
				deadline := time.Now().Add(4 * time.Second)
				for {
					waiting := false
					done := make(chan struct{})
					e.send(func() {
						waiting = e.prs[k].running != nil && e.prs[k].running.awaitingHandoff
						close(done)
					})
					select {
					case <-done:
					case <-e.loopDone:
						t.Fatalf("%s: actor loop exited before awaitingHandoff", mode)
					case <-time.After(time.Second):
						t.Fatalf("%s: actor event timed out", mode)
					}
					if waiting {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s: finishAttempt did not defer into awaitingHandoff", mode)
					}
					time.Sleep(time.Millisecond)
				}
			}

			if mode == "shutdown_commit" || mode == "pause_commit" {
				h.exec.finish(runningAttemptID, ExecResult{Draft: draftFor("o", "r0", 1, "head0")})
				waitAwaitingHandoff()
			}

			if mode == "pause_commit" {
				if err := e.SetPaused(t.Context(), true); err != nil {
					t.Fatal(err)
				}
				unblock()
				select {
				case <-pass1:
				case <-time.After(5 * time.Second):
					t.Fatal("pause_commit: reply sync did not drain")
				}
				v := h.waitFinish(runningAttemptID)
				if v.Outcome != state.OutcomeSucceeded || v.DraftID == "" {
					t.Fatalf("pause_commit: deferred draft lost: %+v", v)
				}
				var hasWriters, hasCancel bool
				var recheckCount int
				actor(func() {
					hasWriters = e.replies.hasWriters()
					hasCancel = e.replies.cancel != nil
					recheckCount = len(e.prs[k].rechecks)
				})
				if hasWriters || hasCancel || recheckCount != 0 {
					t.Fatalf("pause_commit leaked state: writers=%v cancel=%v rechecks=%d", hasWriters, hasCancel, recheckCount)
				}
				return
			}

			// Shutdown modes: beginShutdown must not deadlock, must not leak writing, and any
			// completed review arriving before or after beginShutdown must serialize with commit.
			actor(func() { e.beginShutdown() })
			if mode == "shutdown_after_begin_during_commit" {
				h.exec.waitCanceled(t, runningAttemptID)
				h.exec.finish(runningAttemptID, ExecResult{Draft: draftFor("o", "r0", 1, "head0")})
				waitAwaitingHandoff()
			}
			unblock()
			select {
			case <-e.loopDone:
			case <-time.After(5 * time.Second):
				loopDeadlocked = true
				t.Fatalf("%s: actor loop deadlocked on shutdown", mode)
			}
			if !waitBG(5 * time.Second) {
				bgDeadlocked = true
				t.Fatalf("%s: background reply sync deadlocked on shutdown", mode)
			}
			if e.replies.hasWriters() {
				t.Fatalf("%s: reply writer reservation leaked after shutdown", mode)
			}
			if runningAttemptID != "" {
				v, ok := e.Attempt(runningAttemptID)
				if !ok || v.Outcome != state.OutcomeSucceeded || v.DraftID == "" {
					t.Fatalf("%s: deferred draft lost: ok=%v %+v", mode, ok, v)
				}
				if v.Publish == nil || v.Publish.Status != PublicationDeferred || v.Publish.Reason != ReasonShutdown {
					t.Fatalf("%s: expected ReasonShutdown deferral, got %+v", mode, v.Publish)
				}
			}
		})
	}
}

func TestReplyPollRejectsPostClosureRecheck(t *testing.T) {
	h := newHarness(t)
	e := h.engine
	h.cfg.Watch.Debounce = "0s"
	h.cfg.Watch.Authors = []string{"OWNER"}
	h.cfg.Watch.Who = "all"
	h.watcher.scopes["o/r0"] = policy.RepoScope{Watched: true, WriteReview: true}

	seedReplyPR(t, h, 0, 1)
	book, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := book.RecordCoveredHead(state.NewPRKey("o", "r0", 1), "head0"); err != nil {
		t.Fatal(err)
	}
	e.book = book

	now := h.clock.Now()
	reply1At := now.Add(time.Minute)
	reply2At := now.Add(2 * time.Minute)
	var stage atomic.Int32
	pollEntered, releasePoll := make(chan struct{}), make(chan struct{})
	unblockPoll := sync.OnceFunc(func() { close(releasePoll) })
	defer unblockPoll()

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := stage.Load()
		switch st {
		case 0:
			w.Header().Set("Date", now.Format(http.TimeFormat))
		case 1:
			w.Header().Set("Date", reply1At.Add(time.Minute).Format(http.TimeFormat))
		default:
			w.Header().Set("Date", reply2At.Add(time.Minute).Format(http.TimeFormat))
		}
		reply1 := fmt.Sprintf(`{"id":5001,"in_reply_to_id":2,"pull_request_review_id":1,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\nclose finding","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r0/pulls/1"}`, reply1At.Format(time.RFC3339), reply1At.Format(time.RFC3339), r.Host)
		reply2 := fmt.Sprintf(`{"id":5002,"in_reply_to_id":2,"pull_request_review_id":1,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\npost closure","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r0/pulls/1"}`, reply2At.Format(time.RFC3339), reply2At.Format(time.RFC3339), r.Host)
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
		case "/repos/o/r0/pulls/comments":
			switch st {
			case 0:
				fmt.Fprint(w, "[]")
			case 1:
				fmt.Fprintf(w, "[%s]", reply1)
			default:
				close(pollEntered)
				select {
				case <-releasePoll:
				case <-r.Context().Done():
					return
				}
				fmt.Fprintf(w, "[%s,%s]", reply1, reply2)
			}
		case "/repos/o/r0/pulls/1":
			fmt.Fprint(w, `{"number":1,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r0"}},"head":{"sha":"head0"}}`)
		case "/repos/o/r0/pulls/1/comments":
			if st <= 1 {
				fmt.Fprintf(w, `[{"id":2,"pull_request_review_id":1,"user":{"id":9}},%s]`, reply1)
			} else {
				fmt.Fprintf(w, `[{"id":2,"pull_request_review_id":1,"user":{"id":9}},%s,%s]`, reply1, reply2)
			}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()

	c := &gh.Client{BaseURL: s.URL, HTTP: s.Client()}
	if _, err := c.CurrentUser(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.watcher = localReads{h.watcher, c}
	e.executor = targetExecutor{h.exec}
	e.me = "me"
	e.cfg = h.cfg
	e.settings.Who = "all"
	e.settings.Authors = []string{"OWNER"}
	e.discovery.inventory.Repos = []WatchRepo{
		{Name: "o/r0", InScope: true, ReadPulls: string(gh.AccessAvailable)},
	}
	k := state.NewPRKey("o", "r0", 1)
	e.pr(k).obs = &policy.Observation{State: "open", HeadSHA: "head0", AuthorAssociation: "OWNER", HeadSeenAt: now.Add(-time.Hour)}

	go e.loop(h.ctx)
	defer func() {
		unblockPoll()
		h.cancel()
		e.pubCancel()
		select {
		case <-e.loopDone:
		case <-time.After(5 * time.Second):
			t.Error("cleanup timed out waiting for actor loop")
			return
		}
		bgDone := make(chan struct{})
		go func() { e.bgWG.Wait(); close(bgDone) }()
		select {
		case <-bgDone:
		case <-time.After(5 * time.Second):
			t.Error("cleanup timed out waiting for background reply sync")
		}
	}()

	actor := func(fn func()) {
		t.Helper()
		if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	runPass := func(st int32) chan struct{} {
		stage.Store(st)
		done := make(chan struct{})
		actor(func() {
			e.stopReplies()
			e.startReplies()
			e.replies.onPassDone = append(e.replies.onPassDone, func() { close(done) })
		})
		return done
	}

	// Bootstrap stage 0, then discover and start target recheck 5001 for f0 (root 2).
	<-runPass(0)
	<-runPass(1)
	first := h.awaitStarted()
	if first.Trigger != triggerRecheck || first.RequestID != "f0" {
		t.Fatalf("unexpected target attempt: %+v", first)
	}

	// Start stage 2 reply sync and pause while Poll is fetching /pulls/comments
	// with an index built while f0 was still open.
	pass2 := runPass(2)
	select {
	case <-pollEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("stage 2 poll never reached HTTP barrier")
	}

	// While Poll is in flight, the target recheck finishes and closes f0 as rebutted.
	v := h.finishAndWait(first.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f0", Status: finding.RecheckRebutted, Note: "guarded"}}})
	if v.Outcome != state.OutcomeSucceeded {
		t.Fatalf("target recheck failed: %+v", v)
	}
	doc := e.book.PublishedPR(k)
	if doc.Findings[0].Status != store.PRFindingRebutted || !doc.Findings[0].ClosedByRecheck() {
		t.Fatalf("f0 not closed by recheck: %+v", doc.Findings[0])
	}

	// Release Poll, which returns post-closure comment 5002 on f0.
	unblockPoll()
	select {
	case <-pass2:
	case <-time.After(5 * time.Second):
		t.Fatal("stage 2 reply sync did not finish")
	}
	h.barrier()

	b, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r0")
	if err != nil {
		t.Fatal(err)
	}
	if _, found := b.Request(5002); found || len(b.Pending[5002]) != 0 {
		t.Fatalf("post-closure comment 5002 was accepted: pending=%d rechecks=%+v", len(b.Pending[5002]), b.Rechecks)
	}
	h.expectNoStart()
}
