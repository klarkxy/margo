package followup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func saveTestPRDoc(tb testing.TB, st *state.Store, owner, repo string, prNum int, rootID int64, head string) {
	tb.Helper()
	full := owner + "/" + repo
	f := finding.Finding{
		ID: fmt.Sprintf("f-%s-%d", repo, prNum), Title: "bug", Inline: true, Path: "a.go",
		StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug,
	}
	d := store.Draft{
		ID: fmt.Sprintf("d-%s-%d", repo, prNum), Owner: owner, Repo: repo, Number: prNum, HeadSHA: head,
		Status: store.DraftPosted, Findings: []finding.Finding{f},
		Posted: &store.PostRecord{ReviewID: int64(prNum * 10), PublisherID: 9, RootCommentIDs: map[string]int64{f.ID: rootID}},
	}
	row := store.PRFinding{
		Repo: full, Number: prNum, PostedDraftID: d.ID, Finding: f,
		CommentID: rootID, Status: store.PRFindingOpen, LastCheckedHead: head,
	}
	doc := state.PRDoc{
		Key: state.NewPRKey(owner, repo, prNum), Repo: full, Number: prNum, Tracked: true,
		Drafts: []store.Draft{d}, Findings: []state.FindingEntry{{PRFinding: row}},
	}
	if err := st.SavePR(doc); err != nil {
		tb.Fatal(err)
	}
}

func seedPendingInbox(tb testing.TB, st *state.Store, baseURL string, viewer int64, repo string, enabled time.Time, replies []gh.ReplyComment) {
	tb.Helper()
	pending := make(map[int64][]gh.ReplyComment, len(replies))
	for _, r := range replies {
		pending[r.ID] = []gh.ReplyComment{r}
	}
	b := Inbox{
		Enabled: enabled,
		Since:   enabled.Add(time.Minute),
		Pending: pending,
	}
	data, err := json.Marshal(b)
	if err != nil {
		tb.Fatal(err)
	}
	if err := st.WriteFileAtomic(inboxName(baseURL, viewer, repo), data); err != nil {
		tb.Fatal(err)
	}
}

func TestQueueRechecksMemoizesCanRecheckAcrossPRsAndPasses(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	enabled := now.Add(-time.Hour)

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const numPRs = 5
	const repliesPerPR = 4
	for pr := 1; pr <= numPRs; pr++ {
		saveTestPRDoc(t, st, "o", "r", pr, int64(pr*1000), fmt.Sprintf("head-%d", pr))
	}
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	var permCalls atomic.Int32
	var roleMu sync.Mutex
	role := "maintain"

	makeReplies := func(baseID int64) ([]gh.ReplyComment, map[int][]gh.PullComment) {
		var all []gh.ReplyComment
		byPR := make(map[int][]gh.PullComment, numPRs)
		id := baseID
		for pr := 1; pr <= numPRs; pr++ {
			rootID := int64(pr * 1000)
			byPR[pr] = append(byPR[pr], gh.PullComment{ID: rootID, ReviewID: int64(pr * 10), AuthorID: 9})
			for j := 0; j < repliesPerPR; j++ {
				id++
				at := enabled.Add(time.Duration(id) * time.Second)
				login := "maint"
				if j%2 == 1 {
					login = "Maint"
				}
				pc := gh.PullComment{
					ID: id, InReplyToID: rootID, Author: login, AuthorID: 43, AuthorType: "User",
					Body: "/margo recheck\ncheck", CreatedAt: at, LastUpdatedAt: at,
				}
				byPR[pr] = append(byPR[pr], pc)
				all = append(all, gh.ReplyComment{PullComment: pc, Number: pr, UpdatedAt: at})
			}
		}
		return all, byPR
	}

	pass1Replies, pass1Comments := makeReplies(100)
	var commentsMu sync.RWMutex
	activeComments := pass1Comments

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", now.Format(http.TimeFormat))
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.HasSuffix(r.URL.Path, "/comments"):
			numStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/"), "/comments")
			prNum, _ := strconv.Atoi(numStr)
			commentsMu.RLock()
			list := activeComments[prNum]
			commentsMu.RUnlock()
			var payload []map[string]any
			for _, c := range list {
				if c.InReplyToID == 0 {
					payload = append(payload, map[string]any{
						"id": c.ID, "pull_request_review_id": c.ReviewID, "user": map[string]any{"id": c.AuthorID},
					})
				} else {
					payload = append(payload, map[string]any{
						"id": c.ID, "in_reply_to_id": c.InReplyToID,
						"user":       map[string]any{"id": c.AuthorID, "login": c.Author, "type": c.AuthorType},
						"body":       c.Body,
						"created_at": c.CreatedAt.Format(time.RFC3339),
						"updated_at": c.LastUpdatedAt.Format(time.RFC3339),
					})
				}
			}
			_ = json.NewEncoder(w).Encode(payload)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/"):
			numStr := strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/")
			prNum, _ := strconv.Atoi(numStr)
			fmt.Fprintf(w, `{"number":%d,"state":"open","user":{"id":42,"login":"author"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"head-%d"}}`, prNum, prNum)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/collaborators/") && strings.HasSuffix(r.URL.Path, "/permission"):
			permCalls.Add(1)
			// Brief delay so concurrent workers exercise in-flight deduplication.
			time.Sleep(15 * time.Millisecond)
			roleMu.Lock()
			curRole := role
			roleMu.Unlock()
			fmt.Fprintf(w, `{"role_name":%q,"user":{"id":43,"login":"maint","type":"User"}}`, curRole)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := c.CurrentUser(ctx); err != nil {
		t.Fatal(err)
	}
	idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]

	// Pass 1: 5 PRs x 4 replies = 20 replies from same maintainer -> exactly 1 permission lookup!
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, pass1Replies)
	if err := QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{}); err != nil {
		t.Fatalf("pass 1 failed: %v", err)
	}
	if got := permCalls.Load(); got != 1 {
		t.Fatalf("pass 1 collaborator permission calls = %d, want 1 (0 redundant calls)", got)
	}
	b, err := LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Pending) != 0 {
		t.Fatalf("pass 1 left %d pending replies, want 0", len(b.Pending))
	}
	if len(b.Rechecks) != numPRs {
		t.Fatalf("pass 1 queued %d recheck groups, want %d", len(b.Rechecks), numPRs)
	}
	for _, q := range b.Rechecks {
		if len(q.Triggers) != repliesPerPR {
			t.Fatalf("PR %v triggers = %d, want %d", q.PR, len(q.Triggers), repliesPerPR)
		}
	}

	// Pass 2: revoke permission and seed new replies -> must re-check (no cross-pass cache).
	roleMu.Lock()
	role = "read"
	roleMu.Unlock()
	pass2Replies, pass2Comments := makeReplies(500)
	commentsMu.Lock()
	activeComments = pass2Comments
	commentsMu.Unlock()
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, pass2Replies)
	if err := QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{}); err != nil {
		t.Fatalf("pass 2 failed: %v", err)
	}
	if got := permCalls.Load(); got != 2 {
		t.Fatalf("pass 2 total collaborator permission calls = %d, want 2", got)
	}
	b, err = LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Rechecks) != 0 {
		t.Fatalf("pass 2 after revocation queued %d rechecks, want 0", len(b.Rechecks))
	}
}

func TestQueueRechecksTransientPermErrorNotCachedAndPreservesPendingAndHead(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	enabled := now.Add(-time.Hour)

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Save PR #7 with h2 in CoveredHeads so rejectedFindings advancement would
	// trigger if transient auth errors were mistakenly treated as rejected commands.
	k := state.NewPRKey("o", "r", 7)
	f := finding.Finding{
		ID: "f-7", Title: "bug", Inline: true, Path: "a.go",
		StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug,
	}
	d := store.Draft{
		ID: "d-7", Owner: "o", Repo: "r", Number: 7, HeadSHA: "h1",
		Status: store.DraftPosted, Findings: []finding.Finding{f},
		Posted: &store.PostRecord{ReviewID: 70, PublisherID: 9, RootCommentIDs: map[string]int64{f.ID: 100}},
	}
	row := store.PRFinding{
		Repo: "o/r", Number: 7, PostedDraftID: d.ID, Finding: f,
		CommentID: 100, Status: store.PRFindingOpen, LastCheckedHead: "h1",
	}
	if err := st.SavePR(state.PRDoc{
		Key: k, Repo: "o/r", Number: 7, Tracked: true, CoveredHeads: []string{"h2"},
		Drafts: []store.Draft{d}, Findings: []state.FindingEntry{{PRFinding: row}},
	}); err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	var permCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", now.Format(http.TimeFormat))
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
		case "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"author"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h1"}}`)
		case "/repos/o/r/pulls/7/comments":
			at1 := enabled.Add(time.Minute).Format(time.RFC3339)
			at2 := enabled.Add(2 * time.Minute).Format(time.RFC3339)
			fmt.Fprintf(w, `[
				{"id":100,"pull_request_review_id":70,"user":{"id":9}},
				{"id":101,"in_reply_to_id":100,"user":{"id":43,"login":"maint","type":"User"},"body":"/margo recheck\nfirst","created_at":%q,"updated_at":%q},
				{"id":102,"in_reply_to_id":100,"user":{"id":43,"login":"maint","type":"User"},"body":"/margo recheck\nsecond","created_at":%q,"updated_at":%q}
			]`, at1, at1, at2, at2)
		case "/repos/o/r/collaborators/maint/permission":
			// First call fails with 503 (transient), second call succeeds!
			if permCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"message":"service unavailable"}`)
				return
			}
			fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"maint","type":"User"}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := c.CurrentUser(ctx); err != nil {
		t.Fatal(err)
	}
	idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]

	at1 := enabled.Add(time.Minute)
	at2 := enabled.Add(2 * time.Minute)
	bInit := Inbox{
		Enabled: enabled,
		Since:   at2,
		// Pre-existing open-finding recheck on h1: must NOT be advanced to h2 by a transient error.
		Rechecks: []Recheck{{
			ID: 90, RootID: 100, PR: k, FindingID: "f-7", DraftID: "d-7", Head: "h1",
			Triggers: []Trigger{{CommentID: 90, AuthorID: 42, UpdatedAt: enabled.Add(10 * time.Second), Body: "/margo recheck"}},
		}},
		Pending: map[int64][]gh.ReplyComment{
			101: {{PullComment: gh.PullComment{ID: 101, InReplyToID: 100, Author: "maint", AuthorID: 43, AuthorType: "User", Body: "/margo recheck\nfirst", CreatedAt: at1, LastUpdatedAt: at1}, Number: 7, UpdatedAt: at1}},
			102: {{PullComment: gh.PullComment{ID: 102, InReplyToID: 100, Author: "maint", AuthorID: 43, AuthorType: "User", Body: "/margo recheck\nsecond", CreatedAt: at2, LastUpdatedAt: at2}, Number: 7, UpdatedAt: at2}},
		},
	}
	data, err := json.Marshal(bInit)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteFileAtomic(inboxName(server.URL, 9, "o/r"), data); err != nil {
		t.Fatal(err)
	}

	var seq atomic.Uint64
	seq.Store(1)
	err = QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{
		HeadSeq: func() uint64 { return seq.Load() },
		ResolveHead: func(pk state.PRKey, fetchedHead string, beforeSeq uint64) string {
			if beforeSeq == 1 && fetchedHead == "h1" {
				return "h2"
			}
			return fetchedHead
		},
	})
	if err == nil || !gh.IsTransient(err) {
		t.Fatalf("expected transient error from reply 101, got %v", err)
	}
	// Because transient 503 on reply 101 was NOT cached, reply 102 retried and succeeded!
	if got := permCalls.Load(); got != 2 {
		t.Fatalf("permission calls = %d, want 2 (transient error must not be cached)", got)
	}
	b, err := LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	// Reply 101 must remain in b.Pending for retry.
	if len(b.Pending[101]) != 1 {
		t.Fatalf("reply 101 should remain in b.Pending on transient error, got %+v", b.Pending)
	}
	// Reply 102 succeeded and should be queued on resolved head h2.
	q102, ok := b.Request(102)
	if !ok || q102.Head != "h2" {
		t.Fatalf("reply 102 should be queued on resolved head h2, got ok=%v q=%+v", ok, q102)
	}
	// Pre-existing recheck 90 on h1 must NOT have been spuriously advanced by rejectedFindings.
	q90, ok := b.Request(90)
	if !ok || q90.Head != "h1" {
		t.Fatalf("existing recheck 90 head = %q, want h1 (transient error must not trigger rejectedFindings)", q90.Head)
	}
}

func TestRecheckAuthCacheKeyIsolation(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/repos/o/r/collaborators/alice/permission":
			fmt.Fprint(w, `{"role_name":"read","user":{"id":42,"login":"alice","type":"User"}}`)
		case "/repos/o/r/collaborators/maint/permission":
			fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"maint","type":"User"}}`)
		case "/repos/o/r/collaborators/bob/permission":
			fmt.Fprint(w, `{"role_name":"read","user":{"id":44,"login":"bob","type":"User"}}`)
		case "/repos/o/other/collaborators/maint/permission":
			fmt.Fprint(w, `{"role_name":"read","user":{"id":43,"login":"maint","type":"User"}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	var cache recheckAuthCache

	// 1. PR author short-circuit on PR #1 must NOT cache alice as a repo maintainer for PR #2.
	pr1 := gh.PR{BaseRepo: "o/r", Author: "alice", AuthorID: 42}
	pr2 := gh.PR{BaseRepo: "o/r", Author: "someone-else", AuthorID: 99}
	aliceReply := gh.PullComment{Author: "alice", AuthorID: 42, AuthorType: "User"}

	allowed, err := cache.canRecheck(ctx, c, pr1, aliceReply)
	if err != nil || !allowed {
		t.Fatalf("PR author on pr1 = (%v, %v), want (true, nil)", allowed, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("PR author fast path issued %d HTTP calls, want 0", calls.Load())
	}
	allowed, err = cache.canRecheck(ctx, c, pr2, aliceReply)
	if err != nil || allowed {
		t.Fatalf("non-maintainer alice on pr2 = (%v, %v), want (false, nil)", allowed, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("alice on pr2 calls = %d, want 1", calls.Load())
	}

	// 2. Non-User (Bot) must fail local validation without polluting cache for real User.
	botReply := gh.PullComment{Author: "maint", AuthorID: 43, AuthorType: "Bot"}
	allowed, err = cache.canRecheck(ctx, c, pr2, botReply)
	if err != nil || allowed {
		t.Fatalf("Bot reply = (%v, %v), want (false, nil)", allowed, err)
	}
	maintReply := gh.PullComment{Author: "maint", AuthorID: 43, AuthorType: "User"}
	allowed, err = cache.canRecheck(ctx, c, pr2, maintReply)
	if err != nil || !allowed {
		t.Fatalf("maint User reply = (%v, %v), want (true, nil)", allowed, err)
	}
	// Repeat with different repo/login casing -> cache hit!
	pr2Upper := gh.PR{BaseRepo: "O/R", Author: "someone-else", AuthorID: 99}
	maintUpper := gh.PullComment{Author: "MAINT", AuthorID: 43, AuthorType: "User"}
	allowed, err = cache.canRecheck(ctx, c, pr2Upper, maintUpper)
	if err != nil || !allowed {
		t.Fatalf("maint upper-case reply = (%v, %v), want (true, nil)", allowed, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("maint cache hit check calls = %d, want 2", calls.Load())
	}

	// 3. Mismatched AuthorID with same login must NOT hit maint's cache entry.
	spoofReply := gh.PullComment{Author: "maint", AuthorID: 999, AuthorType: "User"}
	allowed, err = cache.canRecheck(ctx, c, pr2, spoofReply)
	if err != nil || allowed {
		t.Fatalf("mismatched AuthorID = (%v, %v), want (false, nil)", allowed, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("mismatched AuthorID should miss cache: calls = %d, want 3", calls.Load())
	}

	// 4. Distinct user in same repo must NOT hit cache.
	bobReply := gh.PullComment{Author: "bob", AuthorID: 44, AuthorType: "User"}
	allowed, err = cache.canRecheck(ctx, c, pr2, bobReply)
	if err != nil || allowed {
		t.Fatalf("distinct user bob = (%v, %v), want (false, nil)", allowed, err)
	}
	if calls.Load() != 4 {
		t.Fatalf("bob should miss cache: calls = %d, want 4", calls.Load())
	}

	// 5. Same maintainer in a different repo must NOT hit cache.
	otherRepoPR := gh.PR{BaseRepo: "o/other", Author: "someone-else", AuthorID: 99}
	allowed, err = cache.canRecheck(ctx, c, otherRepoPR, maintReply)
	if err != nil || allowed {
		t.Fatalf("same user in o/other = (%v, %v), want (false, nil)", allowed, err)
	}
	if calls.Load() != 5 {
		t.Fatalf("o/other should miss cache: calls = %d, want 5", calls.Load())
	}
}

func TestQueueRechecksBoundedConcurrencyAndEarlyStopOnCoreRateLimit(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	enabled := now.Add(-time.Hour)

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const numPRs = 8
	for pr := 1; pr <= numPRs; pr++ {
		saveTestPRDoc(t, st, "o", "r", pr, int64(pr*100), fmt.Sprintf("h-%d", pr))
	}
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	var inFlight, maxInFlight atomic.Int32
	var getPRCalls atomic.Int32
	var rateLimitOnGetPR atomic.Int32
	var waitForOverlap atomic.Bool
	waitForOverlap.Store(true)
	overlapReached := make(chan struct{})
	var overlapOnce sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", now.Format(http.TimeFormat))
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
			return
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		if waitForOverlap.Load() {
			if cur >= 2 {
				overlapOnce.Do(func() { close(overlapReached) })
			}
			select {
			case <-overlapReached:
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}

		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.HasSuffix(r.URL.Path, "/comments"):
			numStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/"), "/comments")
			prNum, _ := strconv.Atoi(numStr)
			at := enabled.Add(time.Minute).Format(time.RFC3339)
			fmt.Fprintf(w, `[{"id":%d,"pull_request_review_id":%d,"user":{"id":9}},{"id":%d,"in_reply_to_id":%d,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck","created_at":%q,"updated_at":%q}]`,
				prNum*100, prNum*10, prNum*100+1, prNum*100, at, at)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/"):
			n := getPRCalls.Add(1)
			if target := rateLimitOnGetPR.Load(); target > 0 && n >= target {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(10*time.Minute).Unix(), 10))
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
				return
			}
			numStr := strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/")
			prNum, _ := strconv.Atoi(numStr)
			fmt.Fprintf(w, `{"number":%d,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h-%d"}}`, prNum, prNum)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	var replies []gh.ReplyComment
	for pr := 1; pr <= numPRs; pr++ {
		at := enabled.Add(time.Minute)
		replies = append(replies, gh.ReplyComment{
			PullComment: gh.PullComment{
				ID: int64(pr*100 + 1), InReplyToID: int64(pr * 100),
				Author: "alice", AuthorID: 42, AuthorType: "User",
				Body: "/margo recheck", CreatedAt: at, LastUpdatedAt: at,
			},
			Number: pr, UpdatedAt: at,
		})
	}

	// Subtest 1: Unpaced bounded concurrency (limit=4) achieves max_in_flight > 1 and <= 4.
	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := c.CurrentUser(ctx); err != nil {
		t.Fatal(err)
	}
	idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, replies)

	if err := QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{}); err != nil {
		t.Fatalf("bounded concurrent pass failed: %v", err)
	}
	if got := maxInFlight.Load(); got < 2 || got > defaultRecheckPRConcurrency {
		t.Fatalf("max_in_flight = %d, want in [2, %d]", got, defaultRecheckPRConcurrency)
	}
	waitForOverlap.Store(false)

	// Subtest 2: When ReadBlockedUntil("core") becomes active, stop scheduling additional PRs
	// before they even reach ReadScheduler (verified via pre-scheduler HeadSeq dispatch count
	// and returned error count, which would both equal numPRs without the recheck.go guard).
	countJoinedErrors := func(err error) int {
		var walk func(error) int
		walk = func(e error) int {
			if e == nil {
				return 0
			}
			if j, ok := e.(interface{ Unwrap() []error }); ok {
				n := 0
				for _, sub := range j.Unwrap() {
					n += walk(sub)
				}
				return n
			}
			return 1
		}
		return walk(err)
	}
	newRateLimitedClient := func(t *testing.T) (*gh.Client, func()) {
		t.Helper()
		var clockMu sync.Mutex
		curTime := now
		sched := gh.NewReadSchedulerWithClock(
			func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return curTime
			},
			func(d time.Duration) <-chan time.Time {
				clockMu.Lock()
				curTime = curTime.Add(d)
				ts := curTime
				clockMu.Unlock()
				ch := make(chan time.Time, 1)
				ch <- ts
				return ch
			},
		)
		cli := &gh.Client{BaseURL: server.URL, HTTP: server.Client(), Scheduler: sched}
		if _, err := cli.CurrentUser(ctx); err != nil {
			sched.Close()
			t.Fatal(err)
		}
		return cli, sched.Close
	}

	// Subtest 2a: Concurrent worker pool (MaxConcurrency: 2) stops dispatching once core is blocked.
	c2, closeSched2 := newRateLimitedClient(t)
	defer closeSched2()
	var dispatched atomic.Int32
	getPRCalls.Store(0)
	rateLimitOnGetPR.Store(1)
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, replies)

	const maxConc = 2
	err = QueueRechecksWithOptions(ctx, st, book, c2, "me", "o/r", idx, now, QueueOptions{
		MaxConcurrency: maxConc,
		HeadSeq: func() uint64 {
			dispatched.Add(1)
			return 0
		},
	})
	if err == nil {
		t.Fatal("expected rate limit error")
	}
	if got := dispatched.Load(); got < 1 || got > maxConc {
		t.Fatalf("dispatched %d/%d PR fetches before ReadScheduler despite ReadBlockedUntil(core) active (want in [1, %d])", got, numPRs, maxConc)
	}
	if got := getPRCalls.Load(); got < 1 || got > maxConc {
		t.Fatalf("HTTP getPRCalls = %d, want in [1, %d]", got, maxConc)
	}
	if got := countJoinedErrors(err); got < 1 || got > maxConc {
		t.Fatalf("returned error count = %d, want in [1, %d] (err=%v)", got, maxConc, err)
	}

	// Subtest 2b: While core is already blocked, a subsequent pass dispatches 0 PRs.
	dispatched.Store(0)
	getPRCalls.Store(0)
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, replies)
	if err := QueueRechecksWithOptions(ctx, st, book, c2, "me", "o/r", idx, now, QueueOptions{
		MaxConcurrency: maxConc,
		HeadSeq: func() uint64 {
			dispatched.Add(1)
			return 0
		},
	}); err != nil {
		t.Fatalf("pre-blocked pass returned unexpected error: %v", err)
	}
	if got := dispatched.Load(); got != 0 {
		t.Fatalf("pre-blocked pass dispatched %d PR fetches, want 0", got)
	}
	if got := getPRCalls.Load(); got != 0 {
		t.Fatalf("pre-blocked pass made %d HTTP GetPR calls, want 0", got)
	}

	// Subtest 2c: Serial worker path (MaxConcurrency: 1) stops after the first 403.
	c3, closeSched3 := newRateLimitedClient(t)
	defer closeSched3()
	dispatched.Store(0)
	getPRCalls.Store(0)
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, replies)
	err = QueueRechecksWithOptions(ctx, st, book, c3, "me", "o/r", idx, now, QueueOptions{
		MaxConcurrency: 1,
		HeadSeq: func() uint64 {
			dispatched.Add(1)
			return 0
		},
	})
	if err == nil {
		t.Fatal("expected rate limit error in serial pass")
	}
	if got := dispatched.Load(); got != 1 {
		t.Fatalf("serial pass dispatched %d/%d PR fetches despite ReadBlockedUntil(core) active, want 1", got, numPRs)
	}
	if got := getPRCalls.Load(); got != 1 {
		t.Fatalf("serial pass HTTP getPRCalls = %d, want 1", got)
	}
	if got := countJoinedErrors(err); got != 1 {
		t.Fatalf("serial pass returned error count = %d, want 1 (err=%v)", got, err)
	}

	// Subtest 2d: Partial success before core rate-limit triggers commits already-fetched PRs
	// while preserving unfetched/rate-limited PRs in b.Pending (serial and concurrent paths).
	c4, closeSched4 := newRateLimitedClient(t)
	defer closeSched4()
	dispatched.Store(0)
	getPRCalls.Store(0)
	rateLimitOnGetPR.Store(3) // PRs 1 and 2 succeed; PR 3 triggers 403 core rate limit.
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, replies)
	err = QueueRechecksWithOptions(ctx, st, book, c4, "me", "o/r", idx, now, QueueOptions{
		MaxConcurrency: 1,
		HeadSeq: func() uint64 {
			dispatched.Add(1)
			return 0
		},
	})
	if err == nil {
		t.Fatal("expected rate limit error in partial-success serial pass")
	}
	if got := dispatched.Load(); got != 3 {
		t.Fatalf("partial-success serial pass dispatched %d/%d PR fetches, want 3", got, numPRs)
	}
	if got := getPRCalls.Load(); got != 3 {
		t.Fatalf("partial-success serial pass HTTP getPRCalls = %d, want 3", got)
	}
	if got := countJoinedErrors(err); got != 1 {
		t.Fatalf("partial-success serial pass error count = %d, want 1 (err=%v)", got, err)
	}
	b4, err := LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(b4.Rechecks) != 2 {
		t.Fatalf("partial-success serial pass committed %d rechecks, want 2", len(b4.Rechecks))
	}
	if len(b4.Pending) != numPRs-2 {
		t.Fatalf("partial-success serial pass left %d pending replies, want %d", len(b4.Pending), numPRs-2)
	}
	for pr := 1; pr <= 2; pr++ {
		replyID := int64(pr*100 + 1)
		if _, ok := b4.Request(replyID); !ok {
			t.Fatalf("PR #%d reply %d should be committed in b.Rechecks", pr, replyID)
		}
		if _, stillPending := b4.Pending[replyID]; stillPending {
			t.Fatalf("PR #%d reply %d should be removed from b.Pending after commit", pr, replyID)
		}
	}
	for pr := 3; pr <= numPRs; pr++ {
		replyID := int64(pr*100 + 1)
		if len(b4.Pending[replyID]) != 1 {
			t.Fatalf("PR #%d reply %d should remain in b.Pending after rate limit", pr, replyID)
		}
	}

	c5, closeSched5 := newRateLimitedClient(t)
	defer closeSched5()
	dispatched.Store(0)
	getPRCalls.Store(0)
	rateLimitOnGetPR.Store(3) // With MaxConcurrency: 2, at least 1 PR completes before GetPR #3 hits 403.
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, replies)
	err = QueueRechecksWithOptions(ctx, st, book, c5, "me", "o/r", idx, now, QueueOptions{
		MaxConcurrency: maxConc,
		HeadSeq: func() uint64 {
			dispatched.Add(1)
			return 0
		},
	})
	if err == nil {
		t.Fatal("expected rate limit error in partial-success concurrent pass")
	}
	if got := dispatched.Load(); got < 3 || got > 2+maxConc {
		t.Fatalf("partial-success concurrent pass dispatched %d/%d PR fetches, want in [3, %d]", got, numPRs, 2+maxConc)
	}
	if got := getPRCalls.Load(); got < 3 || got > 2+maxConc {
		t.Fatalf("partial-success concurrent pass HTTP getPRCalls = %d, want in [3, %d]", got, 2+maxConc)
	}
	if got := countJoinedErrors(err); got < 1 || got > maxConc {
		t.Fatalf("partial-success concurrent pass error count = %d, want in [1, %d] (err=%v)", got, maxConc, err)
	}
	b5, err := LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(b5.Rechecks) < 1 || len(b5.Rechecks) > 2 {
		t.Fatalf("partial-success concurrent pass committed %d rechecks, want in [1, 2]", len(b5.Rechecks))
	}
	if len(b5.Rechecks)+len(b5.Pending) != numPRs {
		t.Fatalf("partial-success concurrent pass committed(%d)+pending(%d) = %d, want %d", len(b5.Rechecks), len(b5.Pending), len(b5.Rechecks)+len(b5.Pending), numPRs)
	}
	for _, q := range b5.Rechecks {
		for _, tr := range q.Triggers {
			if _, stillPending := b5.Pending[tr.CommentID]; stillPending {
				t.Fatalf("committed reply %d should not remain in b.Pending", tr.CommentID)
			}
		}
	}
}

func TestRecheckMemoizationCallCounts(t *testing.T) {
	ctx := t.Context()

	t.Run("unpaced_1repo_5pr_4replies_zero_redundant_canrecheck", func(t *testing.T) {
		now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
		enabled := now.Add(-time.Hour)
		const numPRs = 5
		const repliesPerPR = 4

		var totalCalls, permCalls, inFlight, maxInFlight atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Date", now.Format(http.TimeFormat))
			if r.URL.Path == "/user" {
				fmt.Fprint(w, `{"id":9,"login":"me"}`)
				return
			}
			totalCalls.Add(1)
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			switch {
			case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.HasSuffix(r.URL.Path, "/comments"):
				numStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/"), "/comments")
				prNum, _ := strconv.Atoi(numStr)
				rootID := int64(prNum * 1000)
				payload := []map[string]any{{"id": rootID, "pull_request_review_id": prNum * 10, "user": map[string]any{"id": 9}}}
				for j := 0; j < repliesPerPR; j++ {
					id := rootID + int64(j+1)
					at := enabled.Add(time.Duration(id) * time.Second).Format(time.RFC3339)
					payload = append(payload, map[string]any{
						"id": id, "in_reply_to_id": rootID,
						"user":       map[string]any{"id": 43, "login": "maint", "type": "User"},
						"body":       "/margo recheck",
						"created_at": at, "updated_at": at,
					})
				}
				_ = json.NewEncoder(w).Encode(payload)
			case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/"):
				numStr := strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/")
				prNum, _ := strconv.Atoi(numStr)
				fmt.Fprintf(w, `{"number":%d,"state":"open","user":{"id":42,"login":"author"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h-%d"}}`, prNum, prNum)
			case r.URL.Path == "/repos/o/r/collaborators/maint/permission":
				permCalls.Add(1)
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"maint","type":"User"}}`)
			default:
				w.WriteHeader(404)
			}
		}))
		defer server.Close()

		runPass := func(maxConc int) (int32, int32, int32) {
			st, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var replies []gh.ReplyComment
			for pr := 1; pr <= numPRs; pr++ {
				rootID := int64(pr * 1000)
				saveTestPRDoc(t, st, "o", "r", pr, rootID, fmt.Sprintf("h-%d", pr))
				for j := 0; j < repliesPerPR; j++ {
					id := rootID + int64(j+1)
					at := enabled.Add(time.Duration(id) * time.Second)
					replies = append(replies, gh.ReplyComment{
						PullComment: gh.PullComment{
							ID: id, InReplyToID: rootID, Author: "maint", AuthorID: 43, AuthorType: "User",
							Body: "/margo recheck", CreatedAt: at, LastUpdatedAt: at,
						},
						Number: pr, UpdatedAt: at,
					})
				}
			}
			book, err := state.OpenBook(st, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
			if _, err := c.CurrentUser(ctx); err != nil {
				t.Fatal(err)
			}
			idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
			seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, replies)

			totalCalls.Store(0)
			permCalls.Store(0)
			maxInFlight.Store(0)
			if err := QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{MaxConcurrency: maxConc}); err != nil {
				t.Fatalf("QueueRechecksWithOptions(maxConc=%d) failed: %v", maxConc, err)
			}
			return totalCalls.Load(), permCalls.Load(), maxInFlight.Load()
		}

		serialCalls, serialPerm, serialMax := runPass(1)
		concCalls, concPerm, concMax := runPass(defaultRecheckPRConcurrency)

		if serialPerm != 1 || concPerm != 1 {
			t.Fatalf("expected 1 permission call (0 redundant), got serial=%d concurrent=%d", serialPerm, concPerm)
		}
		// 5 GetPR + 5 ListPullComments + 1 CanRecheck = 11 total calls (down from 30 without memoization).
		if serialCalls != 11 || concCalls != 11 {
			t.Fatalf("expected 11 total GitHub calls, got serial=%d concurrent=%d", serialCalls, concCalls)
		}
		if serialMax != 1 {
			t.Fatalf("expected serial max_in_flight=1, got %d", serialMax)
		}
		if concMax > defaultRecheckPRConcurrency {
			t.Fatalf("expected concurrent max_in_flight <= %d, got %d", defaultRecheckPRConcurrency, concMax)
		}
	})

	t.Run("unpaced_5repos_4pr_5replies_zero_redundant_canrecheck", func(t *testing.T) {
		now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
		enabled := now.Add(-time.Hour)
		const numRepos = 5
		const numPRs = 4
		const repliesPerPR = 5

		var totalCalls, permCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Date", now.Format(http.TimeFormat))
			if r.URL.Path == "/user" {
				fmt.Fprint(w, `{"id":9,"login":"me"}`)
				return
			}
			totalCalls.Add(1)
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
			if len(parts) < 3 {
				w.WriteHeader(404)
				return
			}
			repoFull := parts[0] + "/" + parts[1]
			switch {
			case len(parts) == 5 && parts[2] == "pulls" && parts[4] == "comments":
				prNum, _ := strconv.Atoi(parts[3])
				rootID := int64(prNum * 1000)
				payload := []map[string]any{{"id": rootID, "pull_request_review_id": prNum * 10, "user": map[string]any{"id": 9}}}
				for j := 0; j < repliesPerPR; j++ {
					id := rootID + int64(j+1)
					at := enabled.Add(time.Duration(id) * time.Second).Format(time.RFC3339)
					payload = append(payload, map[string]any{
						"id": id, "in_reply_to_id": rootID,
						"user":       map[string]any{"id": 43, "login": "maint", "type": "User"},
						"body":       "/margo recheck",
						"created_at": at, "updated_at": at,
					})
				}
				_ = json.NewEncoder(w).Encode(payload)
			case len(parts) == 4 && parts[2] == "pulls":
				prNum, _ := strconv.Atoi(parts[3])
				fmt.Fprintf(w, `{"number":%d,"state":"open","user":{"id":42,"login":"author"},"base":{"repo":{"full_name":%q}},"head":{"sha":"h-%d"}}`, prNum, repoFull, prNum)
			case len(parts) == 5 && parts[2] == "collaborators" && parts[4] == "permission":
				permCalls.Add(1)
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"maint","type":"User"}}`)
			default:
				w.WriteHeader(404)
			}
		}))
		defer server.Close()

		st, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		repoReplies := make(map[string][]gh.ReplyComment, numRepos)
		for ri := 1; ri <= numRepos; ri++ {
			repoName := fmt.Sprintf("r%d", ri)
			full := "o/" + repoName
			for pr := 1; pr <= numPRs; pr++ {
				rootID := int64(pr * 1000)
				saveTestPRDoc(t, st, "o", repoName, pr, rootID, fmt.Sprintf("h-%d", pr))
				for j := 0; j < repliesPerPR; j++ {
					id := rootID + int64(j+1)
					at := enabled.Add(time.Duration(id) * time.Second)
					repoReplies[full] = append(repoReplies[full], gh.ReplyComment{
						PullComment: gh.PullComment{
							ID: id, InReplyToID: rootID, Author: "maint", AuthorID: 43, AuthorType: "User",
							Body: "/margo recheck", CreatedAt: at, LastUpdatedAt: at,
						},
						Number: pr, UpdatedAt: at,
					})
				}
			}
		}
		book, err := state.OpenBook(st, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
		if _, err := c.CurrentUser(ctx); err != nil {
			t.Fatal(err)
		}
		allIdx := Registered(book, 9, func(state.PRKey) bool { return true })
		for ri := 1; ri <= numRepos; ri++ {
			full := fmt.Sprintf("o/r%d", ri)
			seedPendingInbox(t, st, server.URL, 9, full, enabled, repoReplies[full])
			if err := QueueRechecksWithOptions(ctx, st, book, c, "me", full, allIdx[full], now, QueueOptions{}); err != nil {
				t.Fatalf("repo %s failed: %v", full, err)
			}
		}
		// 5 repos * (4 GetPR + 4 ListPullComments + 1 CanRecheck) = 45 calls, 5 perm calls (0 redundant, down from 95 redundant).
		if permCalls.Load() != numRepos {
			t.Fatalf("expected %d permission calls (0 redundant), got %d", numRepos, permCalls.Load())
		}
		if totalCalls.Load() != numRepos*(numPRs*2+1) {
			t.Fatalf("expected %d total calls, got %d", numRepos*(numPRs*2+1), totalCalls.Load())
		}
	})

	t.Run("read_scheduler_1repo_1pr_4replies_call_counts", func(t *testing.T) {
		now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
		enabled := now.Add(-time.Hour)
		const repliesPerPR = 4

		var totalCalls, permCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Date", now.Format(http.TimeFormat))
			totalCalls.Add(1)
			switch r.URL.Path {
			case "/user":
				fmt.Fprint(w, `{"id":9,"login":"me"}`)
			case "/repos/o/r/pulls/7":
				fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"author"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h-7"}}`)
			case "/repos/o/r/pulls/7/comments":
				payload := []map[string]any{{"id": 1000, "pull_request_review_id": 70, "user": map[string]any{"id": 9}}}
				for j := 0; j < repliesPerPR; j++ {
					id := int64(1001 + j)
					at := enabled.Add(time.Duration(j+1) * time.Second).Format(time.RFC3339)
					payload = append(payload, map[string]any{
						"id": id, "in_reply_to_id": 1000,
						"user":       map[string]any{"id": 43, "login": "maint", "type": "User"},
						"body":       "/margo recheck",
						"created_at": at, "updated_at": at,
					})
				}
				_ = json.NewEncoder(w).Encode(payload)
			case "/repos/o/r/collaborators/maint/permission":
				permCalls.Add(1)
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"maint","type":"User"}}`)
			default:
				w.WriteHeader(404)
			}
		}))
		defer server.Close()

		st, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		saveTestPRDoc(t, st, "o", "r", 7, 1000, "h-7")
		book, err := state.OpenBook(st, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		var replies []gh.ReplyComment
		for j := 0; j < repliesPerPR; j++ {
			id := int64(1001 + j)
			at := enabled.Add(time.Duration(j+1) * time.Second)
			replies = append(replies, gh.ReplyComment{
				PullComment: gh.PullComment{
					ID: id, InReplyToID: 1000, Author: "maint", AuthorID: 43, AuthorType: "User",
					Body: "/margo recheck", CreatedAt: at, LastUpdatedAt: at,
				},
				Number: 7, UpdatedAt: at,
			})
		}

		var clockMu sync.Mutex
		curTime := now
		sched := gh.NewReadSchedulerWithClock(
			func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return curTime
			},
			func(d time.Duration) <-chan time.Time {
				clockMu.Lock()
				curTime = curTime.Add(d)
				ts := curTime
				clockMu.Unlock()
				ch := make(chan time.Time, 1)
				ch <- ts
				return ch
			},
		)
		defer sched.Close()
		c := &gh.Client{BaseURL: server.URL, HTTP: server.Client(), Scheduler: sched}
		idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
		seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, replies)

		if _, err := c.CurrentUser(ctx); err != nil {
			t.Fatal(err)
		}
		if err := QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{}); err != nil {
			t.Fatalf("QueueRechecksWithOptions under ReadScheduler failed: %v", err)
		}

		// 1 CurrentUser + 1 GetPR + 1 ListPullComments + 1 CanRecheck = 4 calls (down from 7).
		if totalCalls.Load() != 4 || permCalls.Load() != 1 {
			t.Fatalf("got total_calls=%d perm_calls=%d, want 4 and 1", totalCalls.Load(), permCalls.Load())
		}
	})
}

func BenchmarkRecheckMemoization(b *testing.B) {
	ctx := b.Context()

	b.Run("unpaced_1repo_5pr_4replies_serial", func(b *testing.B) {
		benchmarkRecheckMemoUnpaced(b, ctx, 1)
	})
	b.Run("unpaced_1repo_5pr_4replies_concurrent", func(b *testing.B) {
		benchmarkRecheckMemoUnpaced(b, ctx, defaultRecheckPRConcurrency)
	})
	b.Run("production_read_scheduler_1repo_1pr_4replies", func(b *testing.B) {
		now := time.Now().UTC()
		enabled := now.Add(-time.Hour)
		const repliesPerPR = 4

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Date", now.Format(http.TimeFormat))
			switch r.URL.Path {
			case "/user":
				fmt.Fprint(w, `{"id":9,"login":"me"}`)
			case "/repos/o/r/pulls/7":
				fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"author"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h-7"}}`)
			case "/repos/o/r/pulls/7/comments":
				payload := []map[string]any{{"id": 1000, "pull_request_review_id": 70, "user": map[string]any{"id": 9}}}
				for j := 0; j < repliesPerPR; j++ {
					id := int64(1001 + j)
					at := enabled.Add(time.Duration(j+1) * time.Second).Format(time.RFC3339)
					payload = append(payload, map[string]any{
						"id": id, "in_reply_to_id": 1000,
						"user":       map[string]any{"id": 43, "login": "maint", "type": "User"},
						"body":       "/margo recheck",
						"created_at": at, "updated_at": at,
					})
				}
				_ = json.NewEncoder(w).Encode(payload)
			case "/repos/o/r/collaborators/maint/permission":
				fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"maint","type":"User"}}`)
			default:
				w.WriteHeader(404)
			}
		}))
		defer server.Close()

		var replies []gh.ReplyComment
		for j := 0; j < repliesPerPR; j++ {
			id := int64(1001 + j)
			at := enabled.Add(time.Duration(j+1) * time.Second)
			replies = append(replies, gh.ReplyComment{
				PullComment: gh.PullComment{
					ID: id, InReplyToID: 1000, Author: "maint", AuthorID: 43, AuthorType: "User",
					Body: "/margo recheck", CreatedAt: at, LastUpdatedAt: at,
				},
				Number: 7, UpdatedAt: at,
			})
		}

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			st, err := state.Open(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			saveTestPRDoc(b, st, "o", "r", 7, 1000, "h-7")
			book, err := state.OpenBook(st, func() time.Time { return now })
			if err != nil {
				b.Fatal(err)
			}
			sched := gh.NewReadScheduler()
			c := &gh.Client{BaseURL: server.URL, HTTP: server.Client(), Scheduler: sched}
			idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
			seedPendingInbox(b, st, server.URL, 9, "o/r", enabled, replies)
			b.StartTimer()

			if _, err := c.CurrentUser(ctx); err != nil {
				sched.Close()
				b.Fatal(err)
			}
			if err := QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{}); err != nil {
				sched.Close()
				b.Fatalf("QueueRechecksWithOptions under ReadScheduler failed: %v", err)
			}
			b.StopTimer()
			sched.Close()
		}
	})
}

func benchmarkRecheckMemoUnpaced(b *testing.B, ctx context.Context, maxConc int) {
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	enabled := now.Add(-time.Hour)
	const numPRs = 5
	const repliesPerPR = 4
	const rtt = 20 * time.Millisecond

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", now.Format(http.TimeFormat))
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
			return
		}
		time.Sleep(rtt)
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.HasSuffix(r.URL.Path, "/comments"):
			numStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/"), "/comments")
			prNum, _ := strconv.Atoi(numStr)
			rootID := int64(prNum * 1000)
			payload := []map[string]any{{"id": rootID, "pull_request_review_id": prNum * 10, "user": map[string]any{"id": 9}}}
			for j := 0; j < repliesPerPR; j++ {
				id := rootID + int64(j+1)
				at := enabled.Add(time.Duration(id) * time.Second).Format(time.RFC3339)
				payload = append(payload, map[string]any{
					"id": id, "in_reply_to_id": rootID,
					"user":       map[string]any{"id": 43, "login": "maint", "type": "User"},
					"body":       "/margo recheck",
					"created_at": at, "updated_at": at,
				})
			}
			_ = json.NewEncoder(w).Encode(payload)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/"):
			numStr := strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/")
			prNum, _ := strconv.Atoi(numStr)
			fmt.Fprintf(w, `{"number":%d,"state":"open","user":{"id":42,"login":"author"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h-%d"}}`, prNum, prNum)
		case r.URL.Path == "/repos/o/r/collaborators/maint/permission":
			fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"maint","type":"User"}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		st, err := state.Open(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		var replies []gh.ReplyComment
		for pr := 1; pr <= numPRs; pr++ {
			rootID := int64(pr * 1000)
			saveTestPRDoc(b, st, "o", "r", pr, rootID, fmt.Sprintf("h-%d", pr))
			for j := 0; j < repliesPerPR; j++ {
				id := rootID + int64(j+1)
				at := enabled.Add(time.Duration(id) * time.Second)
				replies = append(replies, gh.ReplyComment{
					PullComment: gh.PullComment{
						ID: id, InReplyToID: rootID, Author: "maint", AuthorID: 43, AuthorType: "User",
						Body: "/margo recheck", CreatedAt: at, LastUpdatedAt: at,
					},
					Number: pr, UpdatedAt: at,
				})
			}
		}
		book, err := state.OpenBook(st, func() time.Time { return now })
		if err != nil {
			b.Fatal(err)
		}
		c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
		if _, err := c.CurrentUser(ctx); err != nil {
			b.Fatal(err)
		}
		idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
		seedPendingInbox(b, st, server.URL, 9, "o/r", enabled, replies)
		b.StartTimer()

		if err := QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{MaxConcurrency: maxConc}); err != nil {
			b.Fatalf("QueueRechecksWithOptions(maxConc=%d) failed: %v", maxConc, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestRecheckAuthCachePanicPropagatesErrorToWaiters(t *testing.T) {
	ctx := t.Context()
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	c := &gh.Client{
		BaseURL: "https://api.example.test",
		HTTP: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
					panic("boom in CanRecheck")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"role_name":"maintain","user":{"id":43,"login":"maint","type":"User"}}`)),
				}, nil
			}),
		},
	}

	waiterAttached := make(chan struct{}, 1)
	cache := recheckAuthCache{
		onWait: func() {
			select {
			case waiterAttached <- struct{}{}:
			default:
			}
		},
	}
	pr := gh.PR{BaseRepo: "o/r", Author: "author", AuthorID: 42}
	reply := gh.PullComment{Author: "maint", AuthorID: 43, AuthorType: "User"}

	leaderDone := make(chan any, 1)
	go func() {
		defer func() {
			leaderDone <- recover()
		}()
		_, _ = cache.canRecheck(ctx, c, pr, reply)
	}()

	<-entered

	type waiterResult struct {
		allowed bool
		err     error
	}
	waiterDone := make(chan waiterResult, 1)
	go func() {
		allowed, err := cache.canRecheck(ctx, c, pr, reply)
		waiterDone <- waiterResult{allowed: allowed, err: err}
	}()

	// Wait until the waiter has attached to the in-flight call before releasing the leader to panic.
	<-waiterAttached
	close(release)

	if recovered := <-leaderDone; recovered == nil {
		t.Fatal("expected leader goroutine to panic")
	}
	res := <-waiterDone
	if res.allowed || !errors.Is(res.err, errRecheckAuthAborted) {
		t.Fatalf("waiter got (%v, %v), want (false, %v)", res.allowed, res.err, errRecheckAuthAborted)
	}

	// Subsequent call must retry and succeed (panic must not be cached).
	allowed, err := cache.canRecheck(ctx, c, pr, reply)
	if err != nil || !allowed {
		t.Fatalf("subsequent call after panic got (%v, %v), want (true, nil)", allowed, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("HTTP calls = %d, want 2", got)
	}
}

func TestQueueRechecksCanceledContextStopsScheduling(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	enabled := now.Add(-time.Hour)

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saveTestPRDoc(t, st, "o", "r", 1, 100, "h-1")
	saveTestPRDoc(t, st, "o", "r", 2, 200, "h-2")
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
			return
		}
		calls.Add(1)
		w.WriteHeader(200)
	}))
	defer server.Close()

	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := c.CurrentUser(ctx); err != nil {
		t.Fatal(err)
	}
	idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
	at := enabled.Add(time.Minute)
	seedPendingInbox(t, st, server.URL, 9, "o/r", enabled, []gh.ReplyComment{
		{PullComment: gh.PullComment{ID: 101, InReplyToID: 100, Author: "alice", AuthorID: 42, AuthorType: "User", Body: "/margo recheck", CreatedAt: at, LastUpdatedAt: at}, Number: 1, UpdatedAt: at},
		{PullComment: gh.PullComment{ID: 201, InReplyToID: 200, Author: "alice", AuthorID: 42, AuthorType: "User", Body: "/margo recheck", CreatedAt: at, LastUpdatedAt: at}, Number: 2, UpdatedAt: at},
	})

	cancel()
	err = QueueRechecksWithOptions(ctx, st, book, c, "me", "o/r", idx, now, QueueOptions{})
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 PR fetches after cancellation, got %d", calls.Load())
	}
}
