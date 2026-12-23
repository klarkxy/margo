package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
