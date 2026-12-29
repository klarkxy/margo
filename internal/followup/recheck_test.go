package followup

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestRecheckMergeWindow(t *testing.T) {
	thread := Thread{PR: state.NewPRKey("o", "r", 7), RootID: 9}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var b Inbox
	for _, tc := range []struct {
		id    int64
		head  string
		delta time.Duration
		want  int64
	}{
		{10, "a", 0, 10},
		{11, "a", 4 * time.Minute, 10},
		{12, "b", 4 * time.Minute, 12},
		{13, "a", 5 * time.Minute, 13},
	} {
		b.enqueue(thread, tc.head, Trigger{CommentID: tc.id, UpdatedAt: at.Add(tc.delta)})
		q, ok := b.Request(tc.id)
		if !ok || q.ID != tc.want {
			t.Fatalf("reply %d got %+v, want request %d", tc.id, q, tc.want)
		}
	}
}

func TestRecheckLateGroup(t *testing.T) {
	var b Inbox
	thread := Thread{PR: state.NewPRKey("o", "r", 7), RootID: 9}
	at := time.Now().UTC()
	for _, id := range []int64{8, 1, 4} {
		b.enqueue(thread, "head", Trigger{CommentID: id, UpdatedAt: at.Add(time.Duration(id) * time.Minute)})
	}
	q, ok := b.Request(4)
	if !ok || q.ID != 8 || q.Key().CommentID != 8 {
		t.Fatalf("late reply picked wrong group or version: %+v", q)
	}
	b.enqueue(thread, "head", Trigger{CommentID: 11, UpdatedAt: at.Add(11 * time.Minute)})
	if len(b.Rechecks) != 3 {
		t.Fatal("late replies expanded merge window")
	}
}

func TestRecheckPageGap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing int
		status  int
	}{
		{"reply", 17, 200}, {"root", 11, 200}, {"deleted reply", 17, 404}, {"deleted root", 11, 404}, {"unavailable", 17, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			doc, _ := fixture()
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			at := start.Add(time.Minute).Format(time.RFC3339)
			const root = `{"id":11,"pull_request_review_id":22,"user":{"id":9}}`
			var discovery, lists, probes, unchanged atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Date", start.Add(10*time.Minute).Format(http.TimeFormat))
				reply := fmt.Sprintf(`{"id":17,"in_reply_to_id":11,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\nlock","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, at, at, r.Host)
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"id":9,"login":"me"}`)
				case "/repos/o/r/pulls/comments":
					if discovery.Add(1) == 1 {
						fmt.Fprintf(w, "[%s]", reply)
						return
					}
					if r.Header.Get("If-None-Match") == `"idle"` {
						unchanged.Add(1)
						w.WriteHeader(304)
						return
					}
					w.Header().Set("ETag", `"idle"`)
					fmt.Fprint(w, "[]")
				case "/repos/o/r/pulls/7":
					fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"current"}}`)
				case "/repos/o/r/pulls/7/comments":
					if r.URL.Query().Get("page") == "2" {
						fmt.Fprint(w, `[{"id":18}]`)
						return
					}
					if lists.Add(1) == 1 {
						w.Header().Set("Link", `<http://`+r.Host+`/repos/o/r/pulls/7/comments?page=2>; rel="next"`)
						if tc.missing == 11 {
							fmt.Fprintf(w, "[%s]", reply)
						} else {
							fmt.Fprintf(w, "[%s]", root)
						}
						return
					}
					fmt.Fprintf(w, "[%s,%s]", root, reply)
				case fmt.Sprintf("/repos/o/r/pulls/comments/%d", tc.missing):
					probes.Add(1)
					w.WriteHeader(tc.status)
					fmt.Fprintf(w, `{"id":%d}`, tc.missing)
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			open := func() *state.Store {
				st, err := state.Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				return st
			}
			st := open()
			if err := st.SavePR(doc); err != nil {
				t.Fatal(err)
			}
			scan := func(first bool) Inbox {
				c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
				if _, err := c.CurrentUser(ctx); err != nil {
					t.Fatal(err)
				}
				book, err := state.OpenBook(st, nil)
				if err != nil {
					t.Fatal(err)
				}
				idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
				poll := func() {
					if err := Poll(ctx, st, c, "me", "o/r", idx, start); err != nil {
						t.Fatal(err)
					}
				}
				poll()
				err = QueueRechecks(ctx, st, book, c, "me", "o/r", idx)
				if first && tc.status == 503 {
					if !gh.IsTransient(err) {
						t.Fatalf("want transient error, got %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if first {
					poll()
				} // Checkpoint the empty window's validator before restarting.
				b, err := LoadInbox(st, server.URL, 9, "o/r")
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			b := scan(true)
			deleted := tc.status == 404
			if !b.Since.After(start.Add(time.Minute)) || len(b.Rechecks) != 0 || (len(b.Pending[17]) > 0) == deleted {
				t.Fatalf("first pass: since=%v pending=%d requests=%d", b.Since, len(b.Pending[17]), len(b.Rechecks))
			}
			st = open()
			scan(false)
			b = scan(false)
			if probes.Load() != 1 || unchanged.Load() != 2 || len(b.Pending) != 0 {
				t.Fatalf("probes=%d 304s=%d pending=%d", probes.Load(), unchanged.Load(), len(b.Pending))
			}
			if deleted {
				if lists.Load() != 1 || len(b.Rechecks) != 0 {
					t.Fatal("retried deleted comment")
				}
				return
			}
			q, ok := b.Request(17)
			if !ok || len(b.Rechecks) != 1 || len(q.Triggers) != 1 || q.Triggers[0].Reason != "lock" || q.Head != "current" || lists.Load() != 2 {
				t.Fatalf("recovery: %+v", b.Rechecks)
			}
		})
	}
}

func TestQueueRechecksIsolatesFailingPRWithBackoffAndQuarantine(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	oldNow := followupNow
	followupNow = func() time.Time { return now }
	t.Cleanup(func() { followupNow = oldNow })

	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mkDoc := func(prNum int, rootID int64) state.PRDoc {
		f := finding.Finding{ID: fmt.Sprintf("f-%d", prNum), Title: "bug", Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
		d := store.Draft{ID: fmt.Sprintf("d-%d", prNum), Owner: "o", Repo: "r", Number: prNum, Status: store.DraftPosted, Findings: []finding.Finding{f}, Posted: &store.PostRecord{ReviewID: int64(prNum * 10), PublisherID: 9, RootCommentIDs: map[string]int64{f.ID: rootID}}}
		row := store.PRFinding{Repo: "o/r", Number: prNum, PostedDraftID: d.ID, Finding: f, CommentID: rootID, Status: store.PRFindingOpen}
		return state.PRDoc{Key: state.NewPRKey("o", "r", prNum), Repo: "o/r", Number: prNum, Tracked: true, Drafts: []store.Draft{d}, Findings: []state.FindingEntry{{PRFinding: row}}}
	}
	if err := st.SavePR(mkDoc(7, 100)); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePR(mkDoc(8, 200)); err != nil {
		t.Fatal(err)
	}

	var pr7Calls, pr8Calls atomic.Int32
	var pr7Healthy atomic.Bool
	start := now.Add(-time.Hour)
	at := start.Add(5 * time.Minute).Format(time.RFC3339)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", now.Format(http.TimeFormat))
		reply7 := fmt.Sprintf(`{"id":101,"in_reply_to_id":100,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\npoison","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, at, at, r.Host)
		reply8 := fmt.Sprintf(`{"id":201,"in_reply_to_id":200,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\nhealthy","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/8"}`, at, at, r.Host)
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
		case "/repos/o/r/pulls/comments":
			// First page at per_page=100 overflows 4 MiB; fallback per_page=25 succeeds!
			if r.URL.Query().Get("per_page") == "100" {
				_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
				return
			}
			fmt.Fprintf(w, "[%s,%s]", reply7, reply8)
		case "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h7"}}`)
		case "/repos/o/r/pulls/8":
			fmt.Fprint(w, `{"number":8,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h8"}}`)
		case "/repos/o/r/pulls/7/comments":
			pr7Calls.Add(1)
			if !pr7Healthy.Load() {
				_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
				return
			}
			fmt.Fprintf(w, `[{"id":100,"pull_request_review_id":70,"user":{"id":9}},%s]`, reply7)
		case "/repos/o/r/pulls/8/comments":
			pr8Calls.Add(1)
			fmt.Fprintf(w, `[{"id":200,"pull_request_review_id":80,"user":{"id":9}},%s]`, reply8)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := c.CurrentUser(ctx); err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]

	// Poll succeeds via adaptive per_page fallback and advances Since/RootSince.
	if err := Poll(ctx, st, c, "me", "o/r", idx, start); err != nil {
		t.Fatalf("Poll with adaptive fallback failed: %v", err)
	}
	b, err := LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if !b.Since.After(start) || !b.RootSince[100].Equal(b.Since) || !b.RootSince[200].Equal(b.Since) {
		t.Fatalf("Poll did not advance Since/RootSince: since=%v roots=%v", b.Since, b.RootSince)
	}

	// Pass 1: PR #7 fails with ErrResponseTooLarge, PR #8 still succeeds and is queued!
	err = QueueRechecks(ctx, st, book, c, "me", "o/r", idx)
	if !errors.Is(err, gh.ErrResponseTooLarge) {
		t.Fatalf("pass 1 expected ErrResponseTooLarge, got %v", err)
	}
	b, err = LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Request(201); !ok {
		t.Fatalf("healthy PR #8 recheck was blocked by failing PR #7: %+v", b.Rechecks)
	}
	fail := b.PRFailures[7]
	if fail.Count != 1 || fail.Code != "response_too_large" || !fail.NextTryAt.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("unexpected PR #7 failure state: %+v", fail)
	}
	callsAfterPass1 := pr7Calls.Load()

	// Pass 2 (5 minutes later, still in 10m backoff): PR #7 is skipped cleanly with no error.
	now = now.Add(5 * time.Minute)
	if err := QueueRechecks(ctx, st, book, c, "me", "o/r", idx); err != nil {
		t.Fatalf("pass 2 during backoff should succeed cleanly, got %v", err)
	}
	if pr7Calls.Load() != callsAfterPass1 {
		t.Fatalf("PR #7 was polled during backoff: calls %d -> %d", callsAfterPass1, pr7Calls.Load())
	}

	// Escalate failures through quarantine threshold (counts 2, 3, 4, 5).
	wantBackoffs := []time.Duration{30 * time.Minute, 2 * time.Hour, 6 * time.Hour, 24 * time.Hour}
	for i, wantBackoff := range wantBackoffs {
		b, _ = LoadInbox(st, server.URL, 9, "o/r")
		now = b.PRFailures[7].NextTryAt
		err = QueueRechecks(ctx, st, book, c, "me", "o/r", idx)
		count := i + 2
		if count < prQuarantineThreshold && !errors.Is(err, gh.ErrResponseTooLarge) {
			t.Fatalf("count %d expected ErrResponseTooLarge, got %v", count, err)
		}
		if count >= prQuarantineThreshold && err != nil {
			t.Fatalf("quarantined count %d should suppress repo error, got %v", count, err)
		}
		b, _ = LoadInbox(st, server.URL, 9, "o/r")
		if b.PRFailures[7].Count != count || !b.PRFailures[7].NextTryAt.Equal(now.Add(wantBackoff)) {
			t.Fatalf("count %d state = %+v, want backoff %v", count, b.PRFailures[7], wantBackoff)
		}
		if got, want := b.PRFailures[7].Quarantined(), count >= prQuarantineThreshold; got != want {
			t.Fatalf("count %d Quarantined() = %v, want %v", count, got, want)
		}
	}

	// Once PR #7 recovers after backoff, QueueRechecks queues it and clears PRFailures[7].
	pr7Healthy.Store(true)
	b, _ = LoadInbox(st, server.URL, 9, "o/r")
	now = b.PRFailures[7].NextTryAt
	if err := QueueRechecks(ctx, st, book, c, "me", "o/r", idx); err != nil {
		t.Fatalf("recovery pass failed: %v", err)
	}
	b, _ = LoadInbox(st, server.URL, 9, "o/r")
	if _, ok := b.Request(101); !ok {
		t.Fatalf("recovered PR #7 recheck not queued: %+v", b.Rechecks)
	}
	if _, stillFailed := b.PRFailures[7]; stillFailed {
		t.Fatalf("PRFailures[7] not cleared after recovery: %+v", b.PRFailures)
	}
}

func TestQueueRechecksAtWithCommitRunsNetworkOutsideCommit(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Hour)
	at1 := start.Add(5 * time.Minute)
	at2 := start.Add(6 * time.Minute)

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := finding.Finding{ID: "f1", Title: "bug", Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
	d := store.Draft{ID: "d-7", Owner: "o", Repo: "r", Number: 7, HeadSHA: "h1", Status: store.DraftPosted, Findings: []finding.Finding{f}, Posted: &store.PostRecord{ReviewID: 70, PublisherID: 9, RootCommentIDs: map[string]int64{f.ID: 100}}}
	row := store.PRFinding{Repo: "o/r", Number: 7, PostedDraftID: d.ID, Finding: f, CommentID: 100, Status: store.PRFindingOpen, LastCheckedHead: "h1"}
	k := state.NewPRKey("o", "r", 7)
	if err := st.SavePR(state.PRDoc{Key: k, Repo: "o/r", Number: 7, Tracked: true, Drafts: []store.Draft{d}, Findings: []state.FindingEntry{{PRFinding: row}}}); err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	var inCommit atomic.Bool
	var networkDuringCommit atomic.Bool
	var stage atomic.Int32
	var closeOnPerm atomic.Bool
	var permErr atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if inCommit.Load() {
			networkDuringCommit.Store(true)
			t.Errorf("GitHub request %s ran while commit lock was held", r.URL.Path)
		}
		w.Header().Set("Date", now.Format(http.TimeFormat))
		reply1 := fmt.Sprintf(`{"id":101,"in_reply_to_id":100,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\nfirst","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, at1.Format(time.RFC3339), at1.Format(time.RFC3339), r.Host)
		reply2 := fmt.Sprintf(`{"id":102,"in_reply_to_id":100,"user":{"id":43,"login":"bob","type":"User"},"body":"/margo recheck\nsecond","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, at2.Format(time.RFC3339), at2.Format(time.RFC3339), r.Host)
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
		case "/repos/o/r/pulls/comments":
			if stage.Load() == 1 {
				fmt.Fprintf(w, "[%s]", reply1)
			} else if stage.Load() == 2 {
				fmt.Fprintf(w, "[%s,%s]", reply1, reply2)
			} else {
				fmt.Fprint(w, "[]")
			}
		case "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h1"}}`)
		case "/repos/o/r/pulls/7/comments":
			if stage.Load() == 1 {
				fmt.Fprintf(w, `[{"id":100,"pull_request_review_id":70,"user":{"id":9}},%s]`, reply1)
			} else {
				fmt.Fprintf(w, `[{"id":100,"pull_request_review_id":70,"user":{"id":9}},%s,%s]`, reply1, reply2)
			}
		case "/repos/o/r/collaborators/bob/permission":
			// Simulate the actor closing f1 via ApplyRecheck for reply 101 while
			// QueueRechecksAtWithCommit is still in its network phase for reply 102.
			if closeOnPerm.Swap(false) {
				b, loadErr := LoadInbox(st, "http://"+r.Host, 9, "o/r")
				if loadErr != nil {
					permErr.Store(true)
					t.Errorf("load inbox: %v", loadErr)
				} else if q, ok := b.Request(101); !ok {
					permErr.Store(true)
					t.Errorf("missing request 101")
				} else if before, ok := book.RecheckTarget(k, q.Key()); !ok {
					permErr.Store(true)
					t.Errorf("missing recheck target 101")
				} else if applied, applyErr := book.ApplyRecheck(k, q.Key(), before, finding.Recheck{ID: "f1", Status: finding.RecheckRebutted, Note: "closed"}, state.AttemptEvent{
					Ev: state.EvFinished, ID: "a1", PR: k.String(), Head: "h1", At: now, Outcome: state.OutcomeSucceeded,
				}); applyErr != nil || !applied {
					permErr.Store(true)
					t.Errorf("ApplyRecheck: applied=%v err=%v", applied, applyErr)
				}
			}
			fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"bob"}}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := c.CurrentUser(ctx); err != nil {
		t.Fatal(err)
	}
	idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]

	var commits atomic.Int32
	commit := func(write func() error) error {
		commits.Add(1)
		inCommit.Store(true)
		defer inCommit.Store(false)
		return write()
	}

	// Pass 0 (idle): no pending commands, so commit must not be invoked at all.
	if err := Poll(ctx, st, c, "me", "o/r", idx, start); err != nil {
		t.Fatal(err)
	}
	if err := QueueRechecksAtWithCommit(ctx, st, book, c, "me", "o/r", idx, now, commit); err != nil {
		t.Fatal(err)
	}
	if commits.Load() != 0 {
		t.Fatalf("idle pass invoked commit %d times, want 0", commits.Load())
	}

	// Pass 1: queue reply 101. Commit runs once, after all HTTP reads.
	stage.Store(1)
	if err := Poll(ctx, st, c, "me", "o/r", idx, start); err != nil {
		t.Fatal(err)
	}
	if err := QueueRechecksAtWithCommit(ctx, st, book, c, "me", "o/r", idx, now, commit); err != nil {
		t.Fatal(err)
	}
	if commits.Load() != 1 || networkDuringCommit.Load() {
		t.Fatalf("pass 1 commits=%d networkDuringCommit=%v", commits.Load(), networkDuringCommit.Load())
	}

	// Pass 2: reply 102 arrives; during its CanRecheck HTTP call, reply 101 closes f1 in book.
	// Commit must re-evaluate against fresh book state and expand group 101 with trigger 102.
	stage.Store(2)
	closeOnPerm.Store(true)
	if err := Poll(ctx, st, c, "me", "o/r", idx, start); err != nil {
		t.Fatal(err)
	}
	if err := QueueRechecksAtWithCommit(ctx, st, book, c, "me", "o/r", idx, now, commit); err != nil {
		t.Fatal(err)
	}
	if commits.Load() != 2 || networkDuringCommit.Load() || permErr.Load() {
		t.Fatalf("pass 2 commits=%d networkDuringCommit=%v permErr=%v", commits.Load(), networkDuringCommit.Load(), permErr.Load())
	}
	b, err := LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	q, ok := b.Request(102)
	if !ok || q.ID != 101 || len(q.Triggers) != 2 {
		t.Fatalf("expected reply 102 merged into closed group 101, got ok=%v q=%+v", ok, q)
	}
	if _, eligible := book.RecheckTarget(k, q.Key()); !eligible {
		t.Fatalf("expanded group %+v should remain eligible for retry after concurrent closure", q)
	}
}
