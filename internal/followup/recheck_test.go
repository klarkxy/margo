package followup

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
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
