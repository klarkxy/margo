package followup

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

func TestRecheckKeyEvidence(t *testing.T) {
	at := time.Now().UTC()
	a := Trigger{CommentID: 17, UpdatedAt: at, AuthorID: 42, Body: "a", Reason: "why"}
	b := Trigger{CommentID: 18, UpdatedAt: at}
	q := Recheck{ID: 18, Triggers: []Trigger{b, a}}
	key := q.Key()
	a.UpdatedAt = at.In(time.FixedZone("other", 3600))
	q.Triggers = []Trigger{a, b}
	if key != q.Key() || key.CommentID != 18 || q.Triggers[0] != a {
		t.Fatal("key depends on order or time zone, or mutated the inbox")
	}
	for _, change := range []func(*Trigger){
		func(t *Trigger) { t.CommentID-- },
		func(t *Trigger) { t.AuthorID++ },
		func(t *Trigger) { t.UpdatedAt = t.UpdatedAt.Add(-time.Nanosecond) },
		func(t *Trigger) { t.Body += "!" },
		func(t *Trigger) { t.Reason += "!" },
	} {
		q.Triggers[0] = a
		change(&q.Triggers[0])
		if got := q.Key(); got == key || got.CompareVersion(key) != 0 {
			t.Fatalf("changed earlier evidence lost or reordered: %+v", q)
		}
	}
}

func completeGroup(t *testing.T, book *state.Book, q Recheck, status string) {
	t.Helper()
	before, ok := book.RecheckTarget(q.PR, q.Key())
	if !ok {
		t.Fatalf("missing target %+v", q)
	}
	finish := state.AttemptEvent{Ev: state.EvFinished, ID: fmt.Sprint(len(q.Triggers)), At: q.Key().UpdatedAt, Outcome: state.OutcomeSucceeded, PR: q.PR.String(), Head: q.Head}
	result := finding.Recheck{ID: q.FindingID, Status: status}
	if applied, err := book.ApplyRecheck(q.PR, q.Key(), before, result, finish); !applied || err != nil {
		t.Fatalf("apply = %v, %v", applied, err)
	}
}

func TestRecheckExpandedAfterCompletion(t *testing.T) {
	for _, status := range []string{finding.RecheckOpen, finding.RecheckUnclear, finding.RecheckResolved, finding.RecheckRebutted} {
		t.Run(status, func(t *testing.T) {
			doc, _ := fixture()
			book := registeredBook(t, doc)
			at := time.Now().UTC()
			b := Trigger{CommentID: 18, UpdatedAt: at, Body: "b"}
			a := Trigger{CommentID: 17, UpdatedAt: at.Add(-time.Minute)}
			q := Recheck{PR: doc.Key, ID: 18, RootID: 11, Head: "current", FindingID: "f1", DraftID: "local", Triggers: []Trigger{b}}
			old := q.Key()
			completeGroup(t, book, q, status)
			q.Triggers = []Trigger{b, a}
			if _, ok := book.RecheckResult(doc.Key, q.Key()); ok {
				t.Fatal("single result attributed to expanded group")
			}
			for _, mutate := range []func(*Recheck){
				func(r *Recheck) { r.Head = "different" },
				func(r *Recheck) { r.ID++ },
				func(r *Recheck) { r.Triggers[0].Body = "changed" },
				func(r *Recheck) { r.Triggers[1].UpdatedAt = at.Add(-5 * time.Minute) },
				func(r *Recheck) { r.Triggers = []Trigger{a} },
			} {
				other := q
				other.Triggers = []Trigger{b, a}
				mutate(&other)
				if _, ok := book.RecheckTarget(doc.Key, other.Key()); ok {
					t.Fatalf("accepted unrelated group %+v", other)
				}
			}
			completeGroup(t, book, q, finding.RecheckOpen)
			for _, key := range []state.RecheckKey{old, q.Key()} {
				if _, ok := book.RecheckTarget(doc.Key, key); ok {
					t.Fatal("replayed consumed group")
				}
			}
		})
	}
}

func TestRecheckPendingSource(t *testing.T) {
	doc, _ := fixture()
	book := registeredBook(t, doc)
	at := time.Now().UTC()
	q := Recheck{PR: doc.Key, ID: 18, RootID: 11, Head: "current", FindingID: "f1", DraftID: "local", Triggers: []Trigger{{CommentID: 18, UpdatedAt: at}, {CommentID: 17, UpdatedAt: at}}}
	completeGroup(t, book, q, finding.RecheckResolved)
	for _, tc := range []struct{ source, id int64 }{{0, 19}, {20, 19}, {18, 17}, {18, 18}, {18, 19}} {
		q.PendingFrom, q.ID = tc.source, tc.id
		q.Triggers = []Trigger{{CommentID: tc.id, UpdatedAt: at.Add(6 * time.Minute)}}
		if _, ok := book.RecheckTarget(doc.Key, q.Key()); ok != (tc.source == 18 && tc.id == 19) {
			t.Fatalf("source=%d id=%d eligible=%v", tc.source, tc.id, ok)
		}
	}
	q.ID, q.PendingFrom = 19, 18
	a := Trigger{CommentID: 19, UpdatedAt: at.Add(5 * time.Minute)}
	b := Trigger{CommentID: 20, UpdatedAt: at.Add(6 * time.Minute)}
	for _, bad := range [][]Trigger{{a, a}, {b}, {a, {CommentID: 17, UpdatedAt: b.UpdatedAt}}, {a, {CommentID: 20, UpdatedAt: at.Add(10 * time.Minute)}}, {a, {CommentID: 20, UpdatedAt: at.Add(299 * time.Second)}}} {
		q.Triggers = bad
		if _, ok := book.RecheckTarget(doc.Key, q.Key()); ok {
			t.Fatalf("accepted invalid pending group: %+v", bad)
		}
	}
}

func TestClosedGroupPendingAuthorization(t *testing.T) {
	doc, _ := fixture()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SavePR(doc); err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	q := Recheck{PR: doc.Key, ID: 18, RootID: 11, Head: "current", FindingID: "f1", DraftID: "local", Triggers: []Trigger{{CommentID: 18, UpdatedAt: at}}}
	completeGroup(t, book, q, finding.RecheckResolved)
	book, err = state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	const body = "/margo recheck\nlock"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":9,"login":"me"}`)
		case "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"current"}}`)
		case "/repos/o/r/pulls/7/comments":
			fmt.Fprintf(w, `[{"id":11,"pull_request_review_id":22,"user":{"id":9}},{"id":17,"in_reply_to_id":11,"user":{"id":42,"login":"alice","type":"User"},"body":%q}]`, body)
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	c := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	ctx := t.Context()
	if _, err := c.CurrentUser(ctx); err != nil {
		t.Fatal(err)
	}
	start := at.Add(-time.Hour)
	a := gh.ReplyComment{PullComment: gh.PullComment{ID: 17, InReplyToID: 11, AuthorID: 42, Body: body, CreatedAt: start}, UpdatedAt: at.Add(-time.Minute), Number: 7}
	data, err := json.Marshal(Inbox{Enabled: start, Since: at, Pending: map[int64][]gh.ReplyComment{17: {a}}, Rechecks: []Recheck{q}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WriteFileAtomic(inboxName(server.URL, 9, "o/r"), data); err != nil {
		t.Fatal(err)
	}
	idx := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
	if _, ok := idx.Lookup(a.PullComment); ok {
		t.Fatal("closed thread accepts new discovery")
	}
	if err := Poll(ctx, st, c, "me", "o/r", idx, start); err != nil {
		t.Fatal(err)
	}
	if err := QueueRechecks(ctx, st, book, c, "me", "o/r", idx); err != nil {
		t.Fatal(err)
	}
	got, err := LoadInbox(st, server.URL, 9, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	expanded, ok := got.Request(17)
	if !ok || expanded.ID != q.ID || len(expanded.Triggers) != 2 || len(got.Pending) != 0 {
		t.Fatalf("retry = %+v", got)
	}
	completeGroup(t, book, expanded, finding.RecheckOpen)
}
