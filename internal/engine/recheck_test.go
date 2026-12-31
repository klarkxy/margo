package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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

func setupRecheckInbox(t *testing.T, permissionBarrier ...func()) (*harness, *gh.Client, func(func()), func(int32)) {
	h := newHarness(t)
	e := h.engine
	k := state.NewPRKey("o", "r", 7)
	d := store.Draft{ID: "posted", Owner: "o", Repo: "r", Number: 7, HeadSHA: "same", Status: store.DraftPosted, Posted: &store.PostRecord{ReviewID: 3, PublisherID: 9, RootCommentIDs: map[string]int64{}, ReplyIDs: map[int64]int64{15: 1}}}
	doc := state.PRDoc{Key: k, Repo: "o/r", Number: 7, Tracked: true}
	for i := int64(1); i <= 2; i++ {
		f := finding.Finding{ID: fmt.Sprint("f", i), Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
		d.Findings = append(d.Findings, f)
		d.Posted.RootCommentIDs[f.ID] = i
		doc.Findings = append(doc.Findings, state.FindingEntry{PRFinding: store.PRFinding{Repo: "o/r", Number: 7, PostedDraftID: d.ID, Finding: f, CommentID: i, Status: store.PRFindingOpen}})
	}
	doc.Drafts = []store.Draft{d}
	if err := h.store.SavePR(doc); err != nil {
		t.Fatal(err)
	}
	var stage atomic.Int32
	var retry atomic.Bool
	var aliceReads, bobReads atomic.Int32
	now := h.clock.Now()
	const cmd = "/margo recheck"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			var payload struct{ Query string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || !strings.HasPrefix(payload.Query, "query") {
				t.Errorf("unexpected GraphQL operation %q", payload.Query)
			}
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":1}]}},{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":2}]}}]}}}}}`)
			return
		}
		if r.Method != "GET" {
			t.Errorf("write: %s", r.Method)
		}
		n := stage.Load()
		w.Header().Set("Date", now.Add(time.Duration(n)*time.Minute).Format(http.TimeFormat))
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
			return
		case "/repos/o/r/collaborators/bob/permission":
			if n >= 27 {
				permissionBarrier[0]()
				probe := bobReads.Add(1)
				if probe == 2 || ((n == 29 || n == 30) && probe == 3) {
					fmt.Fprint(w, `{`)
					return
				}
				if probe == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{}`)
					return
				}
			}
			if n < 19 {
				fmt.Fprint(w, `{`)
			} else {
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":44,"login":"bob"}}`)
			}
			return
		case "/repos/o/r/collaborators/alice/permission":
			if n >= 23 {
				permissionBarrier[0]()
				first := !retry.Swap(true)
				if n >= 27 {
					probe := aliceReads.Add(1)
					if n == 28 && probe == 2 {
						fmt.Fprint(w, `{`)
						return
					}
					first = probe == 1
				}
				if first {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{}`)
					return
				}
			}
			if n == 5 || n == 8 || (n >= 11 && !retry.Swap(true)) {
				fmt.Fprint(w, `{`)
				return
			}
			if n == 14 || n == 26 {
				fmt.Fprint(w, `{"role_name":"read","user":{"id":43,"login":"alice"}}`)
				return
			}
			if n == 16 {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{}`)
				return
			}
			if n == 6 || n == 7 || n == 9 || n == 10 || n >= 11 {
				if n == 7 {
					permissionBarrier[0]()
				}
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"alice"}}`)
				return
			}
			if len(permissionBarrier) > 0 {
				permissionBarrier[0]()
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{}`)
			return
		case "/repos/o/r/pulls/comments/29":
			http.NotFound(w, r)
			return
		case "/repos/o/r/pulls/7":
			if n == 20 || n == 22 {
				fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"third"}}`)
				return
			}
			if (n == 30 && bobReads.Load() >= 3) || n == 10 || (n >= 13 && n < 23 && n != 17) {
				fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"next"}}`)
				return
			}
			fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"same"}}`)
			return
		case "/repos/o/r/pulls/comments", "/repos/o/r/pulls/7/comments":
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(404)
			return
		}
		rows := []map[string]any{}
		add := func(id, root, user int, body string) {
			rows = append(rows, map[string]any{"id": id, "in_reply_to_id": root, "pull_request_review_id": 3, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7", "user": map[string]any{"id": user, "login": "alice", "type": "User"}, "body": body, "created_at": now, "updated_at": now.Add(time.Duration(n) * time.Minute)})
		}
		add(1, 0, 9, "root")
		add(2, 0, 9, "root")
		if n >= 23 {
			delta := []time.Duration{299, 300, 360, 360}[min(n, 26)-23] * time.Second
			if n == 30 {
				delta = 11 * time.Minute
			}
			w.Header().Set("Date", now.Add(max(7*time.Minute, delta+time.Minute)).Format(http.TimeFormat))
			for _, r := range rows {
				r["updated_at"] = now
			}
			add(25, 2, 42, cmd+"\nB")
			rows[len(rows)-1]["updated_at"] = now
			if n >= 27 {
				add(28, 2, 44, cmd+"\nC")
				rows[len(rows)-1]["user"].(map[string]any)["login"] = "bob"
				rows[len(rows)-1]["updated_at"] = now.Add(5 * time.Minute)
			}
			add(29, 2, 43, cmd+"\nA")
			rows[len(rows)-1]["updated_at"] = now.Add(delta)
			if retry.Load() {
				add(50, 2, 42, cmd+"\nafter closure")
				rows[len(rows)-1]["updated_at"] = now.Add(7 * time.Minute)
			}
			if err := json.NewEncoder(w).Encode(rows); err != nil {
				t.Error(err)
			}
			return
		}
		if n == 21 || n == 22 {
			for _, r := range rows {
				r["updated_at"] = now
			}
			add(61, 2, 42, cmd+"\nindependent B")
			rows[len(rows)-1]["updated_at"] = now.Add(18 * time.Minute)
			if err := json.NewEncoder(w).Encode(rows); err != nil {
				t.Error(err)
			}
			return
		}
		if (n == 6 || n == 9) && r.URL.Path == "/repos/o/r/pulls/comments" {
			w.Header().Set("Date", now.Add(11*time.Minute).Format(http.TimeFormat))
			fmt.Fprint(w, `[]`)
			return
		}
		if n >= 11 {
			w.Header().Set("Date", now.Add(3*time.Minute).Format(http.TimeFormat))
			for _, r := range rows {
				r["updated_at"] = now
			}
			add(25, 2, 42, cmd+"\nB")
			rows[len(rows)-1]["updated_at"] = now.Add(time.Minute)
			add(29, 2, 43, cmd+"\nA")
			rows[len(rows)-1]["updated_at"] = now.Add(time.Minute)
			if n == 11 || n >= 13 {
				rows[len(rows)-1]["updated_at"] = now.Add(2 * time.Minute)
			}
			if n >= 17 {
				add(31, 2, 44, cmd+"\nA2")
				last := rows[len(rows)-1]
				last["updated_at"] = now.Add(3 * time.Minute)
				last["user"] = map[string]any{"id": 44, "login": "bob", "type": "User"}
			}
			if n == 15 {
				rows = rows[:len(rows)-1]
			}
			if retry.Load() {
				add(50, 2, 42, cmd+"\nafter closure")
				rows[len(rows)-1]["updated_at"] = now.Add(3 * time.Minute)
			}
			if err := json.NewEncoder(w).Encode(rows); err != nil {
				t.Error(err)
			}
			return
		}
		if n >= 5 {
			for _, r := range rows {
				r["updated_at"] = now
			}
			add(29, 2, 43, cmd+"\nolder")
			rows[len(rows)-1]["updated_at"] = now.Add(time.Minute)
			if n >= 8 {
				rows[len(rows)-1]["updated_at"] = now.Add(6 * time.Minute)
			}
			add(25, 2, 42, cmd+"\nnewer")
			rows[len(rows)-1]["updated_at"] = now.Add(8 * time.Minute)
			w.Header().Set("Date", now.Add(10*time.Minute).Format(http.TimeFormat))
			if err := json.NewEncoder(w).Encode(rows); err != nil {
				t.Error(err)
			}
			return
		}
		add(11, 1, 42, []string{"ordinary", cmd + "\ncheck lock", cmd + "\nchanged", cmd, cmd}[n])
		add(12, 1, 42, "@margo")
		add(13, 1, 42, "/margo review")
		add(14, 1, 42, "> "+cmd)
		add(15, 1, 42, cmd)
		add(16, 99, 42, cmd)
		add(17, 0, 42, cmd)
		add(18, 1, 42, "/margo unknown")
		if n > 0 {
			add(20, 1, 42, "\\<blockquote>\n\n"+cmd+"\nmore")
			add(21, 2, 42, cmd)
		}
		if n == 3 {
			add(23, 1, 43, cmd)
		}
		if n == 3 {
			add(22, 2, 42, cmd+"\nthird")
		}
		if n == 4 {
			add(24, 2, 42, cmd)
		}
		if n == 4 && r.URL.Path == "/repos/o/r/pulls/7/comments" {
			rows[len(rows)-1]["body"] = "withdrawn"
		}
		for i := 30; i < 40; i++ {
			add(i, 1, 42, "discussion")
		}
		if err := json.NewEncoder(w).Encode(rows); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := c.CurrentUser(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.watcher = localReads{h.watcher, c}
	e.me = "me"
	e.cfg = h.cfg
	e.settings.Who = "all"
	e.settings.Authors = []string{"OWNER"}
	e.discovery.inventory.Repos = []WatchRepo{{Name: "o/r", InScope: true, ReadPulls: string(gh.AccessAvailable)}}
	pr := e.pr(k)
	pr.obs = &policy.Observation{State: "open", HeadSHA: "same", AuthorAssociation: "OWNER"}
	var err error
	e.book, err = state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	go e.loop(h.ctx)
	t.Cleanup(func() { h.cancel(); <-e.loopDone; e.bgWG.Wait(); e.pubCancel() })
	actor := func(fn func()) {
		t.Helper()
		if err := e.call(t.Context(), func() error { fn(); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	scan := func(n int32) {
		t.Helper()
		stage.Store(n)
		done := make(chan struct{})
		actor(func() {
			e.stopReplies()
			e.startReplies()
			e.startReplies()
			if e.replies.cancel == nil {
				close(done)
				return
			}
			e.replies.onPassDone = append(e.replies.onPassDone, func() { close(done) })
		})
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("reply writer did not drain")
			return
		}
		h.barrier()
	}
	return h, c, actor, scan
}

func TestRecheckInbox(t *testing.T) {
	h, c, actor, scan := setupRecheckInbox(t)
	e := h.engine
	k := state.NewPRKey("o", "r", 7)
	pr := e.prs[k]
	now := h.clock.Now()
	scan(0)
	if _, err := e.RecheckByComment(t.Context(), k, 11); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(h.exec.started) != 0 || len(h.publisher.posts) != 0 {
		t.Fatal("ordinary replies triggered execution")
	}
	scan(1)
	check := func(id int64, reason policy.Reason) RecheckStatus {
		t.Helper()
		s, err := e.RecheckByComment(t.Context(), k, id)
		if err != nil || s.Reason != reason {
			t.Fatalf("%d: %+v %v, want %s", id, s, err, reason)
		}
		return s
	}
	q := check(11, policy.ReasonReady).Request
	if q.ID != 11 || q.Head != "same" || len(q.Triggers) != 2 || q.Triggers[0].Reason != "check lock" || q.Triggers[1].Reason != "\\<blockquote>\nmore" || check(20, policy.ReasonReady).Request.ID != 11 || check(21, policy.ReasonReady).Request.ID == 11 {
		t.Fatal(q)
	}
	actor(func() { pr.running = &runningAttempt{} })
	defer actor(func() { pr.running = nil })
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			s, err := e.RecheckByComment(t.Context(), k, 20)
			if err != nil || s.Request.ID != 11 || s.Reason != "busy" {
				t.Errorf("concurrent: %+v %v", s, err)
			}
		})
	}
	scan(2)
	wg.Wait()
	actor(func() { pr.running = nil })
	reopened, err := state.Open(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(reopened, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	actor(func() { e.store = reopened; e.book = book })
	scan(2)
	b, err := followup.LoadInbox(reopened, c.BaseURL, 9, "o/r")
	if err != nil || len(b.Rechecks) != 2 {
		t.Fatalf("restart: %+v %v", b.Rechecks, err)
	}
	if got := check(11, policy.ReasonReady).Request; got.ID != 11 || len(got.Triggers) != 2 || got.Triggers[0].Reason != "check lock" {
		t.Fatal(got)
	}
	scan(3)
	b, err = followup.LoadInbox(reopened, c.BaseURL, 9, "o/r")
	if err != nil || len(b.Pending[23]) != 1 || check(22, policy.ReasonReady).Request.ID != 21 {
		t.Fatalf("permission retry lost or blocked another thread: %v %v", b.Pending, err)
	}
	scan(4)
	if _, err := e.RecheckByComment(t.Context(), k, 24); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale body", err)
	}
	for _, tc := range []struct {
		reason policy.Reason
		change func()
	}{
		{"busy", func() { e.cfg.Concurrency = 1; e.pr(state.NewPRKey("o", "other", 8)).running = &runningAttempt{} }},
		{policy.ReasonVerificationPending, func() { delete(e.prs, state.NewPRKey("o", "other", 8)); pr.verificationPending = true }},
		{policy.ReasonPaused, func() { pr.verificationPending = false; e.paused = true }},
		{policy.ReasonQuotaHour, func() { e.paused = false; e.settings.PerHour = 1; e.watchStarts = []time.Time{now} }},
		{policy.ReasonQuotaDay, func() { e.settings.PerHour = 0; e.settings.PerDay = 1 }},
		{policy.ReasonTokenBudgetGlobal, func() {
			e.watchStarts = nil
			e.settings.TokensPerDay = 1
			e.tokenSpends = []tokenSpend{{at: now, repo: "o/r", tokens: 1}}
		}},
		{policy.ReasonTokenBudgetOwner, func() {
			e.settings.TokensPerDay = 0
			e.cfg.Owners = []store.OwnerConfig{{Name: "O", TokensPerDay: 1}}
			e.tokenSpends = []tokenSpend{{at: now, repo: "o/sibling", tokens: 1}}
		}},
		{policy.ReasonTokenBudgetRepo, func() {
			e.cfg.Owners = nil
			e.tokenSpends = []tokenSpend{{at: now, repo: "o/r", tokens: 1}}
			e.cfg.Repos = []store.RepoConfig{{Name: "o/r", Watch: true, TokensPerDay: 1}}
		}},
		{policy.ReasonNotWatched, func() { e.discovery.inventory.Repos[0].InScope = false }},
	} {
		actor(tc.change)
		if check(11, tc.reason).Request.ID != 11 {
			t.Fatal(tc.reason)
		}
	}
	if len(h.exec.started) != 0 || len(h.publisher.posts) != 0 || e.book.Request(k) != nil {
		t.Fatal("recheck leaked into full review")
	}
}
