package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestPushReviewSkipsRequestedResolutionReply(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openBookLedger(t)
	f := postTestFinding()
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: f, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Model: "fake", ReplyRequests: map[string]int64{f.ID: 10}, Rechecks: []finding.Recheck{{ID: f.ID, Status: finding.RecheckResolved}}}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	result, err := Post(t.Context(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil || result.ReviewID == 0 {
		t.Fatalf("review %+v %v", result, err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.replyPosts != 0 {
		t.Fatalf("unexpected resolution replies %d", ts.replyPosts)
	}
}

func TestStandaloneReply(t *testing.T) {
	for _, mode := range []string{"success", "manual first", "parent first", "response lost", "restart", "policy changed", "account", "closed", "head"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			open := func() *state.Book {
				st, err := state.Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				b, err := state.OpenBook(st, nil)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			linked := mode == "manual first" || mode == "parent first"
			var writes, reviews atomic.Int32
			var sent atomic.Value
			var visible atomic.Bool
			visible.Store(mode != "restart")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /user":
					if mode == "account" {
						fmt.Fprint(w, `{"id":3,"login":"other"}`)
						return
					}
					fmt.Fprint(w, `{"id":1,"login":"bot"}`)
				case "GET /repos/o/r/pulls/7":
					if mode == "head" {
						fmt.Fprint(w, `{"number":7,"state":"open","head":{"sha":"new"},"base":{"repo":{"full_name":"o/r"}}}`)
						return
					}
					fmt.Fprint(w, `{"number":7,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}},"user":{"id":2,"login":"author"}}`)
				case "POST /graphql":
					var op struct{ Query string }
					if e := json.NewDecoder(r.Body).Decode(&op); e != nil || !strings.HasPrefix(op.Query, "query") || strings.Contains(op.Query, "mutation") {
						t.Errorf("unexpected thread operation %q", op.Query)
					}
					fmt.Fprintf(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"isResolved":%t,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":9}]}}]}}}}}`, mode == "closed")
				case "GET /repos/o/r/pulls/7/comments":
					fmt.Fprint(w, `[{"id":9,"user":{"id":1}},{"id":10,"in_reply_to_id":9,"user":{"id":2,"login":"author","type":"User"},"body":"/margo recheck","updated_at":"2026-01-01T00:00:00Z"}`)
					if body, ok := sent.Load().(string); ok {
						fmt.Fprintf(w, `,{"id":11,"in_reply_to_id":9,"user":{"id":2},"body":%q},{"id":12,"in_reply_to_id":8,"user":{"id":1},"body":%q},{"id":13,"in_reply_to_id":9,"user":{"id":1},"body":%q}`, body, body, "edited "+body)
						if visible.Load() {
							fmt.Fprintf(w, `,{"id":14,"in_reply_to_id":9,"user":{"id":1},"body":%q}`, body)
						}
					}
					fmt.Fprint(w, `]`)
				case "POST /repos/o/r/pulls/7/reviews":
					if !linked {
						t.Error("unexpected review")
					}
					reviews.Add(1)
					fmt.Fprint(w, `{"id":123,"submitted_at":"2026-01-01T00:00:01Z","html_url":"https://example.test/review/123"}`)
				case "POST /repos/o/r/pulls/7/comments/9/replies":
					writes.Add(1)
					var req struct{ Body string }
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					sent.Store(req.Body)
					if mode != "success" && !linked {
						panic(http.ErrAbortHandler)
					}
					fmt.Fprint(w, `{"id":14}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			d := store.Draft{
				Owner: "o", Repo: "r", Number: 7, HeadSHA: "abc", Model: "fake",
				Rechecks: []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved}},
				Reply: &store.ReplyDraft{
					RequestID: 10, RootID: 9, ViewerID: 1, Login: "bot", BaseURL: server.URL,
					Body: "Fixed.", OriginID: "origin", FindingID: "f1",
					Triggers: []store.ReplyTrigger{{CommentID: 10, AuthorID: 2, Body: "/margo recheck", UpdatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}},
				},
			}
			deps := Deps{Ledger: open(), GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, Config: store.Config{Labels: testLabelsConfig()}}
			var parent store.Draft
			if linked {
				deps.Config.Labels = store.LabelsConfig{}
				deps.AllowAutoPost = func(gh.PR) bool { return true }
				d.ID = state.ReplyID(d.Reply.RootID, d.Reply.RequestID)
				parent = store.Draft{
					Owner: d.Owner, Repo: d.Repo, Number: d.Number, HeadSHA: d.HeadSHA, Model: d.Model,
					Rechecks: d.Rechecks, ReplyRequests: map[string]int64{"f1": 10}, ReplyDraftIDs: []string{d.ID},
				}
				if err := deps.Ledger.SaveDraft(&parent); err != nil {
					t.Fatal(err)
				}
				d.Reply.ParentID = parent.ID
			}
			if err := deps.Ledger.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			if p, err := PreviewDraftReview(nil, d, nil); err != nil || p.Body != "Fixed." || len(p.Comments) != 0 {
				t.Fatalf("review preview %+v %v", p, err)
			}
			if p, err := PreviewDraft(nil, d, nil); err != nil || p != "Fixed." {
				t.Fatalf("preview %q %v", p, err)
			}
			postParent := func() {
				t.Helper()
				auto := deps
				auto.SkipDraft = true
				res, err := Post(t.Context(), auto, parent.ID, nil, confirmYes)
				if err != nil || res.ReviewID != 123 || reviews.Load() != 1 {
					t.Fatalf("parent review %+v writes %d err %v", res, reviews.Load(), err)
				}
			}
			switch mode {
			case "manual first":
				asked := false
				_, err := Post(t.Context(), deps, d.ID, nil, func(store.Draft, string) bool { asked = true; return false })
				if !asked || err == nil || writes.Load() != 0 || reviews.Load() != 0 {
					t.Fatalf("declined reply: asked %t replies %d reviews %d err %v", asked, writes.Load(), reviews.Load(), err)
				}
				auto := deps
				auto.SkipDraft = true
				_, err = Post(t.Context(), auto, d.ID, nil, confirmYes)
				if !errors.Is(err, ErrAutoPostSkipped) || writes.Load() != 0 || reviews.Load() != 0 {
					t.Fatalf("unauthorized reply: replies %d reviews %d err %v", writes.Load(), reviews.Load(), err)
				}
			case "parent first":
				postParent()
				child, err := open().LoadDraft(d.ID)
				if err != nil || !child.Reply.AutoPending || writes.Load() != 0 {
					t.Fatalf("pending reply %+v writes %d err %v", child, writes.Load(), err)
				}
				deps.SkipDraft = true
			}
			denied := errors.New("policy changed")
			confirmed := false
			deps.CanWriteReview = func(string, string) error {
				if mode == "policy changed" && confirmed {
					return denied
				}
				return nil
			}
			result, err := Post(t.Context(), deps, d.ID, nil, func(_ store.Draft, p string) bool { confirmed = true; return p == "Fixed." })
			if mode == "closed" || mode == "account" || mode == "head" {
				saved, loadErr := open().LoadDraft(d.ID)
				if err == nil || writes.Load() != 0 || loadErr != nil || saved.Posted != nil || saved.PublishIntent != nil || saved.Reply.Body != "Fixed." {
					t.Fatalf("blocked reply %+v writes %d err %v / %v", saved, writes.Load(), err, loadErr)
				}
				return
			}
			if mode == "policy changed" {
				if !errors.Is(err, denied) || writes.Load() != 0 {
					t.Fatalf("writes %d error %v", writes.Load(), err)
				}
				return
			}
			if mode == "restart" {
				var pending *store.PublishPendingError
				if !errors.As(err, &pending) {
					t.Fatalf("expected pending, got %v", err)
				}
				deps.Ledger = open()
				saved, e := deps.Ledger.LoadDraft(d.ID)
				if e != nil || saved.PublishIntent == nil || saved.Posted != nil {
					t.Fatalf("pending %+v %v", saved, e)
				}
				if _, e := Reconcile(t.Context(), deps, d.ID, saved.PublishIntent.ID); !errors.As(e, &pending) {
					t.Fatalf("wrong match %v", e)
				}
				visible.Store(true)
				result, err = Reconcile(t.Context(), deps, d.ID, saved.PublishIntent.ID)
			}
			if err != nil || !confirmed || result.Reconciled != (mode != "success" && !linked) || !strings.HasSuffix(result.HTMLURL, "#discussion_r14") || writes.Load() != 1 {
				t.Fatalf("result %+v writes %d error %v", result, writes.Load(), err)
			}
			saved, err := open().LoadDraft(d.ID)
			p := saved.Posted
			if err != nil || saved.PublishIntent != nil || p == nil || p.ReviewID != 0 || p.ReplyIDs[14] != 9 || p.PublishID == "" || sent.Load() != "Fixed.\n\n<!-- margo-publish:"+p.PublishID+" -->" {
				t.Fatalf("receipt %+v %v", p, err)
			}
			if mode == "manual first" {
				postParent()
				after, err := open().LoadDraft(d.ID)
				if err != nil || after.Reply.AutoPending || after.PublishIntent != nil || !reflect.DeepEqual(after.Posted, p) || writes.Load() != 1 {
					t.Fatalf("reply after parent %+v writes %d err %v", after, writes.Load(), err)
				}
			}
		})
	}
}
