package followup

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
)

func replyClient(t *testing.T, handler http.HandlerFunc) *gh.Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("unexpected %s", r.Method)
		}
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(s.Close)
	c := &gh.Client{BaseURL: s.URL, HTTP: s.Client()}
	if _, err := c.CurrentUser(t.Context()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReplyRestartAndMovingPages(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := start.Add(24 * time.Hour)
	var requests atomic.Int32
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		w.Header().Set("Date", at.Format(http.TimeFormat))
		if n == 1 {
			fmt.Fprint(w, "[]")
			return
		}
		q := r.URL.Query()
		if q.Get("since") != start.Add(-time.Minute).Format(time.RFC3339) {
			t.Errorf("skipped range %v", q)
		}
		page2 := q.Get("page") == "2"
		if n == 3 {
			if !page2 {
				t.Error("expected page two")
			}
			w.WriteHeader(503)
			return
		}
		// During recovery the first comment moves to the end, displacing
		// comment 101 onto page one between requests 4 and 5.
		first, last := 1, 100
		if page2 {
			first, last = 1, 1
		} else {
			if n >= 6 {
				first, last = 2, 101
			}
			w.Header().Set("Link", "<"+r.URL.RequestURI()+`&page=2>; rel="next"`)
		}
		rows := []map[string]any{}
		for i := first; i <= last; i++ {
			body := "ordinary reply"
			if i == 101 {
				body = "@margo check"
			}
			if i == 1 && page2 {
				body = "edited in the same second"
			}
			rows = append(rows, map[string]any{"id": 1000 + i, "in_reply_to_id": 11, "body": body, "created_at": at, "updated_at": at, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7"})
		}
		_ = json.NewEncoder(w).Encode(rows)
	})
	dir := t.TempDir()
	open := func() *state.Store {
		db, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	doc, _ := fixture()
	idx := Registered(registeredBook(t, doc), 9, func(state.PRKey) bool { return true })["o/r"]
	poll := func() error { return Poll(t.Context(), db, c, "me", "o/r", idx, start) }
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	if err := poll(); gh.ReadErrorCode(err) != "http_503" {
		t.Fatalf("page 2: %v", err)
	}
	db = open()
	b, err := LoadInbox(db, c.BaseURL, 9, "o/r")
	if err != nil || len(b.Pending) != 100 || !b.Since.Equal(start.Add(-time.Minute)) {
		t.Fatal(err, len(b.Pending), b.Since)
	}
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	b, err = LoadInbox(open(), c.BaseURL, 9, "o/r")
	if err != nil || len(b.Pending) != 101 || len(b.Pending[1001]) != 2 || len(b.Pending[1101]) != 1 || b.Pending[1101][0].Body != "@margo check" || requests.Load() != 9 {
		t.Fatal(err, len(b.Pending), requests.Load())
	}
	for id, versions := range b.Pending {
		if id != 1001 && len(versions) != 1 {
			t.Errorf("id %d repeated", id)
		}
	}
	t.Logf("GETs %d: initial 1, interrupted 2 (one 503), restart 2 (one page-two retry) + moving-page verification 4", requests.Load())
}

func TestReplyVerificationRevalidatesOnlyInteriorPages(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := start.Add(time.Hour)
	var calls, unchanged atomic.Int32
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/repos/o/r/pulls/comments" {
			t.Errorf("request left original repo: %s", r.URL.Path)
		}
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		if page == 0 {
			page = 1
		}
		tag := fmt.Sprintf(`"page-%d"`, page)
		wantTag := ""
		if n == 3 || n == 6 || n == 7 {
			wantTag = tag
		}
		if got := r.Header.Get("If-None-Match"); got != wantTag {
			t.Errorf("request %d page %d validator %q, want %q", n, page, got, wantTag)
		}
		w.Header().Set("Date", at.Format(http.TimeFormat))
		if wantTag != "" {
			unchanged.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", tag)
		// Page two has the same body across passes, but gains a next link.
		if page == 1 || (page == 2 && n >= 4) {
			q.Set("page", strconv.Itoa(page+1))
			w.Header().Set("Link", "<http://"+r.Host+"/repositories/12345/pulls/comments?"+q.Encode()+`>; rel="next"`)
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 900 + page, "in_reply_to_id": 11, "created_at": at, "updated_at": at, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7"}})
	})
	doc, _ := fixture()
	idx := Registered(registeredBook(t, doc), 9, func(state.PRKey) bool { return true })["o/r"]
	db, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := Poll(t.Context(), db, c, "me", "o/r", idx, start); err != nil {
		t.Fatal(err)
	}
	b, err := LoadInbox(db, c.BaseURL, 9, "o/r")
	if err != nil || calls.Load() != 8 || unchanged.Load() != 3 || len(b.Pending) != 3 || len(b.Pending[903]) != 1 || !b.Since.Equal(at.Add(-overlap)) {
		t.Fatalf("poll: err=%v calls=%d unchanged=%d pending=%d cursor=%v", err, calls.Load(), unchanged.Load(), len(b.Pending), b.Since)
	}
}

func TestReplyFilterAndETag(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Date", start.Add(time.Duration(n-1)*time.Minute).Format(http.TimeFormat))
		if r.Header.Get("If-None-Match") != "" {
			t.Error("cached a page containing skipped rows")
		}
		w.Header().Set("ETag", `"tag"`)
		var rows []map[string]any
		for i, root := range []int{11, 77, 11, 11, 11, 11} {
			created := start
			if i == 0 {
				created = start.Add(-time.Hour)
			}
			number := 7
			if i == 3 {
				number = 8
			}
			body := "irrelevant"
			if i == 5 {
				body = sink.ResolvedReply("en", "f1", "aaaaaaa", "fixed")
			}
			if i == 4 {
				body = "ordinary"
			}
			rows = append(rows, map[string]any{"id": 10 + i, "in_reply_to_id": root, "body": body, "created_at": created, "updated_at": start, "pull_request_url": fmt.Sprintf("http://%s/repos/o/r/pulls/%d", r.Host, number)})
		}
		_ = json.NewEncoder(w).Encode(rows)
	})
	doc, _ := fixture()
	idx := Registered(registeredBook(t, doc), 9, func(state.PRKey) bool { return true })["o/r"]
	db, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := Poll(t.Context(), db, c, "me", "o/r", idx, start); err != nil {
			t.Fatal(err)
		}
	}
	b, err := LoadInbox(db, c.BaseURL, 9, "o/r")
	if err != nil || len(b.Pending) != 1 || len(b.Pending[14]) != 1 || b.Pending[14][0].Body != "ordinary" {
		t.Fatal(err, b)
	}
	if _, err := LoadInbox(db, c.BaseURL, 8, "o/r"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := LoadInbox(db, c.BaseURL, 9, "o/s"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestReplyDelayedRegistration(t *testing.T) {
	var calls atomic.Int32
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", start.Add(time.Duration(calls.Add(1))*5*time.Minute).Format(http.TimeFormat))
		since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since"))
		if err != nil {
			t.Error(err)
		}
		if !start.After(since) {
			fmt.Fprint(w, "[]")
			return
		}
		w.Header().Set("ETag", `"same"`)
		if r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(304)
			return
		}
		fmt.Fprintf(w, `[{"id":5001,"in_reply_to_id":77,"created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}]`, start.Format(time.RFC3339), start.Format(time.RFC3339), r.Host)
	})
	doc, _ := fixture()
	idx := Registered(registeredBook(t, doc), 9, func(state.PRKey) bool { return true })["o/r"]
	db, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := Poll(t.Context(), db, c, "me", "o/r", idx, start); err != nil {
			t.Fatal(err)
		}
		thread := idx.roots[11]
		thread.RootID = 77
		idx.roots[77] = thread
	}
	b, err := LoadInbox(db, c.BaseURL, 9, "o/r")
	if err != nil || len(b.Pending[5001]) != 1 {
		t.Fatal(err, b)
	}
}

func TestReplyRegistrationAfterRestart(t *testing.T) {
	start := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	at := start.Add(30 * time.Second)
	var requests atomic.Int32
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		w.Header().Set("Date", start.Add(time.Duration(2+5*(n-1))*time.Minute).Format(http.TimeFormat))
		since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since"))
		if err != nil {
			t.Error(err)
		}
		t.Logf("GET %d since=%s", n, since)
		if n == 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if n == 5 && !since.After(at) {
			t.Error("continued replay after successful catch-up")
		}
		if !at.After(since) {
			w.Header().Set("ETag", `"empty"`)
			fmt.Fprint(w, "[]")
			return
		}
		if r.Header.Get("If-None-Match") != "" {
			t.Error("validator from later window")
		}
		rows := []map[string]any{}
		for i, root := range []int{77, 11, 99, 77} {
			created := at
			if i == 3 {
				created = start.Add(-time.Hour)
			}
			rows = append(rows, map[string]any{"id": 5001 + i, "in_reply_to_id": root, "created_at": created, "updated_at": at, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7"})
		}
		_ = json.NewEncoder(w).Encode(rows)
	})
	dir := t.TempDir()
	doc, _ := fixture()
	late, _ := fixture()
	d := late.Drafts[0]
	row := late.Findings[0]
	d.ID = "late"
	d.Posted.ReviewID = 33
	d.Posted.PublisherID = 0
	d.Posted.RootCommentIDs = nil
	d.Findings[0].ID = "late"
	row.Finding.ID = "late"
	row.PostedDraftID = d.ID
	row.CommentID = 0
	doc.Drafts = append(doc.Drafts, d)
	doc.Findings = append(doc.Findings, row)
	for round := range 5 {
		db, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if round == 2 {
			doc.Drafts[1].Posted.PublisherID = 9
			doc.Drafts[1].Posted.RootCommentIDs = map[string]int64{"late": 77}
			doc.Findings[1].CommentID = 77
		}
		if round == 0 || round == 2 {
			if err := db.SavePR(doc); err != nil {
				t.Fatal(err)
			}
		}
		book, err := state.OpenBook(db, nil)
		if err != nil {
			t.Fatal(err)
		}
		idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
		err = Poll(t.Context(), db, c, "me", "o/r", idx, start.Add(time.Duration(round)*5*time.Minute))
		if round == 2 {
			if gh.ReadErrorCode(err) != "http_503" {
				t.Fatal("expected catch-up failure", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		b, err := LoadInbox(db, c.BaseURL, 9, "o/r")
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if round >= 3 {
			want = 1
		}
		if len(b.Pending[5001]) != want || len(b.Pending[5002]) != 1 || len(b.Pending) != 1+want || !b.Since.After(at) {
			t.Fatalf("round %d: since=%s pending=%d versions[5001]=%d", round, b.Since, len(b.Pending), len(b.Pending[5001]))
		}
	}
	if requests.Load() != 5 {
		t.Fatal(requests.Load())
	}
}

func TestReplyBoundedCatchup(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := start.Add(30 * 24 * time.Hour)
	var calls, phase atomic.Int32
	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		round := phase.Load()
		q := r.URL.Query()
		since, err := time.Parse(time.RFC3339, q.Get("since"))
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Date", recent.Add(time.Duration(round)*5*time.Minute).Format(http.TimeFormat))
		if round == 2 && !since.Equal(recent.Add(-4*time.Minute)) {
			t.Errorf("new root since=%v", since)
		}
		if round == 4 && !since.Equal(recent.Add(9*time.Minute)) {
			t.Errorf("returning root since=%v", since)
		}
		page, _ := strconv.Atoi(q.Get("page"))
		if page == 0 {
			page = 1
		}
		var rows = []map[string]any{}
		add := func(id, root int, at time.Time) {
			if at.After(since) {
				rows = append(rows, map[string]any{"id": id, "in_reply_to_id": root, "created_at": at, "updated_at": at, "pull_request_url": "http://" + r.Host + "/repos/o/r/pulls/7"})
			}
		}
		for i := range 1001 {
			add(10000+i, 99, start.Add(time.Hour))
		}
		if round >= 2 {
			add(5001, 77, recent.Add(-3*time.Minute))
		}
		if round >= 3 {
			add(5002, 11, recent.Add(11*time.Minute))
		}
		if len(rows) > page*100 {
			q.Set("page", strconv.Itoa(page+1))
			w.Header().Set("Link", "<"+r.URL.Path+"?"+q.Encode()+`>; rel="next"`)
		}
		_ = json.NewEncoder(w).Encode(rows[(page-1)*100 : min(len(rows), page*100)])
	})
	dir := t.TempDir()
	doc, _ := fixture()
	doc.Drafts[0].Posted.PostedAt = start
	for round, want := range []int32{22, 1, 1, 1, 1, 1} {
		phase.Store(int32(round))
		calls.Store(0)
		if round == 2 {
			other, _ := fixture()
			d := other.Drafts[0]
			d.ID = "recent"
			d.Posted.ReviewID = 33
			d.Posted.PostedAt = recent.Add(-3 * time.Minute)
			d.Posted.RootCommentIDs = map[string]int64{"recent": 77}
			d.Findings[0].ID = "recent"
			row := other.Findings[0]
			row.Finding.ID = "recent"
			row.PostedDraftID = d.ID
			row.CommentID = 77
			doc.Drafts = append(doc.Drafts, d)
			doc.Findings = append(doc.Findings, row)
		}
		idx := Registered(registeredBook(t, doc), 9, func(state.PRKey) bool { return true })["o/r"]
		if round == 3 {
			delete(idx.roots, 11)
		}
		db, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := Poll(t.Context(), db, c, "me", "o/r", idx, start); err != nil {
			t.Fatal(err)
		}
		b, err := LoadInbox(db, c.BaseURL, 9, "o/r")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("round %d GETs=%d pending=%d", round, calls.Load(), len(b.Pending))
		if calls.Load() != want {
			t.Errorf("round %d got %d GETs want %d", round, calls.Load(), want)
		}
		if round >= 2 && len(b.Pending[5001]) != 1 || round == 3 && len(b.Pending[5002]) != 0 || round >= 4 && len(b.Pending[5002]) != 1 {
			t.Fatal("missing or duplicate reply", b.Pending)
		}
	}
}

func TestPollWithCommitRejectsPostClosureRepliesWhilePreservingPreClosurePending(t *testing.T) {
	ctx := t.Context()
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	at1 := start.Add(time.Minute)
	at2 := start.Add(2 * time.Minute)
	at3 := start.Add(3 * time.Minute)

	doc, _ := fixture()
	doc.Drafts[0].HeadSHA = "h1"
	doc.Findings[0].LastCheckedHead = "h1"
	k := doc.Key

	db, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SavePR(doc); err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(db, func() time.Time { return at3 })
	if err != nil {
		t.Fatal(err)
	}

	var stage atomic.Int32
	var closeOnPoll atomic.Bool
	var permFail atomic.Bool
	var closeErr atomic.Bool
	var inCommit atomic.Bool
	var networkDuringCommit atomic.Bool

	c := replyClient(t, func(w http.ResponseWriter, r *http.Request) {
		if inCommit.Load() {
			networkDuringCommit.Store(true)
			t.Errorf("GitHub request %s ran while commit lock was held", r.URL.Path)
		}
		st := stage.Load()
		w.Header().Set("Date", at3.Add(time.Minute).Format(http.TimeFormat))
		reply1 := fmt.Sprintf(`{"id":101,"in_reply_to_id":11,"pull_request_review_id":22,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\nfirst","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, at1.Format(time.RFC3339), at1.Format(time.RFC3339), r.Host)
		reply2 := fmt.Sprintf(`{"id":102,"in_reply_to_id":11,"pull_request_review_id":22,"user":{"id":43,"login":"bob","type":"User"},"body":"/margo recheck\npre-closure","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, at2.Format(time.RFC3339), at2.Format(time.RFC3339), r.Host)
		reply3 := fmt.Sprintf(`{"id":103,"in_reply_to_id":11,"pull_request_review_id":22,"user":{"id":42,"login":"alice","type":"User"},"body":"/margo recheck\npost-closure","created_at":%q,"updated_at":%q,"pull_request_url":"http://%s/repos/o/r/pulls/7"}`, at3.Format(time.RFC3339), at3.Format(time.RFC3339), r.Host)
		switch r.URL.Path {
		case "/repos/o/r/pulls/comments":
			if st == 0 {
				fmt.Fprintf(w, "[%s,%s]", reply1, reply2)
				return
			}
			if closeOnPoll.Swap(false) {
				b, loadErr := LoadInbox(db, "http://"+r.Host, 9, "o/r")
				if loadErr != nil {
					closeErr.Store(true)
					t.Errorf("load inbox: %v", loadErr)
				} else if q, ok := b.Request(101); !ok {
					closeErr.Store(true)
					t.Errorf("missing request 101")
				} else if before, ok := book.RecheckTarget(k, q.Key()); !ok {
					closeErr.Store(true)
					t.Errorf("missing target 101")
				} else if applied, applyErr := book.ApplyRecheck(k, q.Key(), before, finding.Recheck{ID: "f1", Status: finding.RecheckRebutted, Note: "closed"}, state.AttemptEvent{
					Ev: state.EvFinished, ID: "a1", PR: k.String(), Head: "h1", At: at2, Outcome: state.OutcomeSucceeded,
				}); applyErr != nil || !applied {
					closeErr.Store(true)
					t.Errorf("ApplyRecheck: applied=%v err=%v", applied, applyErr)
				}
			}
			fmt.Fprintf(w, "[%s,%s,%s]", reply1, reply2, reply3)
		case "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"h1"}}`)
		case "/repos/o/r/pulls/7/comments":
			if st == 0 {
				fmt.Fprintf(w, `[{"id":11,"pull_request_review_id":22,"user":{"id":9}},%s,%s]`, reply1, reply2)
			} else {
				fmt.Fprintf(w, `[{"id":11,"pull_request_review_id":22,"user":{"id":9}},%s,%s,%s]`, reply1, reply2, reply3)
			}
		case "/repos/o/r/collaborators/bob/permission":
			if permFail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{}`)
				return
			}
			fmt.Fprint(w, `{"role_name":"maintain","user":{"id":43,"login":"bob"}}`)
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(404)
		}
	})

	fresh := func() Index {
		return Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
	}
	commit := func(write func() error) error {
		inCommit.Store(true)
		defer inCommit.Store(false)
		return write()
	}

	// Stage 0: discover pre-closure comments 101 and 102; 101 queues, 102 stays in Pending due to 503.
	permFail.Store(true)
	if err := PollWithCommit(ctx, db, c, "me", "o/r", fresh(), start, fresh, commit); err != nil {
		t.Fatal(err)
	}
	if err := QueueRechecksAtWithCommit(ctx, db, book, c, "me", "o/r", fresh(), at2, commit); err == nil {
		t.Fatal("expected transient error for comment 102")
	}
	b, err := LoadInbox(db, c.BaseURL, 9, "o/r")
	if err != nil || len(b.Pending[102]) != 1 {
		t.Fatalf("expected 102 in Pending: %+v %v", b.Pending, err)
	}

	// Stage 1: f1 closes during Poll's HTTP call, and post-closure comment 103 arrives on the same page.
	// PollWithCommit must reject 103 using fresh() under commit while keeping pre-closure 102 in Pending.
	stage.Store(1)
	permFail.Store(false)
	closeOnPoll.Store(true)
	staleOpenIdx := fresh()
	if err := PollWithCommit(ctx, db, c, "me", "o/r", staleOpenIdx, start, fresh, commit); err != nil {
		t.Fatal(err)
	}
	if closeErr.Load() || networkDuringCommit.Load() {
		t.Fatalf("closeErr=%v networkDuringCommit=%v", closeErr.Load(), networkDuringCommit.Load())
	}
	b, err = LoadInbox(db, c.BaseURL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Pending[103]) != 0 {
		t.Fatalf("post-closure comment 103 persisted into Pending: %+v", b.Pending[103])
	}
	if len(b.Pending[102]) != 1 {
		t.Fatalf("pre-closure comment 102 lost from Pending: %+v", b.Pending)
	}

	// QueueRechecks accepts pre-closure 102 via retry path, while 103 is never queued.
	if err := QueueRechecksAtWithCommit(ctx, db, book, c, "me", "o/r", fresh(), at3, commit); err != nil {
		t.Fatal(err)
	}
	b, err = LoadInbox(db, c.BaseURL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if q, ok := b.Request(102); !ok || q.ID != 101 || len(q.Triggers) != 2 {
		t.Fatalf("pre-closure comment 102 not merged into closed group 101: ok=%v q=%+v", ok, q)
	}
	if _, ok := b.Request(103); ok {
		t.Fatalf("post-closure comment 103 was queued: %+v", b.Rechecks)
	}
}
