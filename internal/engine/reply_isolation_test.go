package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestPushReplyIsolation(t *testing.T) {
	h, c, _, scan := setupRecheckInbox(t)
	scan(0)
	scan(1)
	k := state.NewPRKey("o", "r", 7)
	q := followup.Recheck{ID: 21, PR: k, Head: "old", RootID: 2, FindingID: "f2", DraftID: "posted", Triggers: []followup.Trigger{{CommentID: 21, AuthorID: 42, Body: "/margo recheck", UpdatedAt: h.clock.Now().Add(time.Minute)}}}
	x := RunnerExecutor{GitHub: c, Book: h.engine.book}
	for _, mode := range []string{"control", "edited", "viewer", "head", "target"} {
		t.Run(mode, func(t *testing.T) {
			request := q
			request.Triggers = append([]followup.Trigger(nil), q.Triggers...)
			a := Attempt{PR: k, Head: "same", replyLogin: "me", replyViewer: 9, Params: state.ReviewParams{Timeout: "deliberately-invalid"}}
			if mode == "edited" || mode == "target" {
				request.Triggers[0].Body += "\nstale"
			}
			if mode == "viewer" {
				a.replyViewer = 55
			}
			if mode == "head" {
				a.Head = "moved"
			}
			a.Pending = []followup.Recheck{request}
			var target *followup.Recheck
			if mode == "target" {
				target = &request
			}
			// Stop at runner validation, before repository or model access.
			got := x.prepare(t.Context(), store.Config{}, a, func(Progress) {}, target)
			if mode == "control" || mode == "edited" {
				if got.PRUnverified || !errors.Is(got.Err, runner.ErrUsage) {
					t.Fatalf("did not reach ordinary preparation: %v unverified=%v", got.Err, got.PRUnverified)
				}
			} else if got.Err == nil || !got.PRUnverified {
				t.Fatalf("guard bypassed: %+v", got)
			}
		})
	}
}

func TestPushReplyIsolationRefresh(t *testing.T) {
	h, c, _, scan := setupRecheckInbox(t)
	scan(0)
	scan(14)
	k := state.NewPRKey("o", "r", 7)
	checks := replyChecks{client: c, attempt: Attempt{Head: "next", replyLogin: "me", replyViewer: 9}, closed: map[int64]bool{}, rejected: map[state.RecheckKey]bool{}, excluded: map[int64]bool{}}
	makeQ := func(id, author int64, body string, minutes time.Duration) followup.Recheck {
		return followup.Recheck{ID: id, PR: k, Head: "same", RootID: 2, FindingID: "f2", DraftID: "posted", Triggers: []followup.Trigger{{CommentID: id, AuthorID: author, Body: "/margo recheck\n" + body, UpdatedAt: h.clock.Now().Add(minutes * time.Minute)}}}
	}
	valid, revoked := makeQ(25, 42, "B", 1), makeQ(29, 43, "A", 2)
	for _, pending := range [][]followup.Recheck{{valid}, {revoked, valid}, {revoked}} {
		got, err := checks.verify(t.Context(), pending, false)
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if pending[len(pending)-1].ID == 29 {
			want = 0
		}
		if len(got) != want || want > 0 && got[0].Key() != valid.Key() || checks.excluded[25] || checks.excluded[29] != (pending[0].ID == 29) || checks.rejected[revoked.Key()] != (pending[0].ID == 29) {
			t.Fatalf("accepted=%v excluded=%v rejected=%v", got, checks.excluded, checks.rejected)
		}
	}
	if _, err := checks.verify(t.Context(), []followup.Recheck{revoked}, true); !errors.Is(err, followup.ErrInvalidTrigger) {
		t.Fatalf("target: %v", err)
	}
}

func TestMergedReplyEvidence(t *testing.T) {
	h, c, _, scan := setupRecheckInbox(t)
	scan(0)
	scan(8)
	scan(9)
	inbox, err := followup.LoadInbox(h.store, c.BaseURL, 9, "o/r")
	q, ok := inbox.Request(29)
	if err != nil || !ok || len(q.Triggers) != 2 || q.ID != 25 {
		t.Fatal(inbox.Rechecks, err)
	}
	original := q.Key()
	for _, mode := range []string{"edited", "revoked", "temporary", "first edited"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%v", mode, reverse), func(t *testing.T) {
				group := q
				group.Triggers = slices.Clone(q.Triggers)
				if reverse {
					slices.Reverse(group.Triggers)
				}
				bad, good := int64(29), int64(25)
				if mode == "first edited" {
					bad, good = good, bad
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.Method + " " + r.URL.Path {
					case "GET /user":
						fmt.Fprint(w, `{"id":9,"login":"me"}`)
					case "GET /repos/o/r/pulls/7":
						fmt.Fprint(w, `{"number":7,"state":"open","user":{"id":42,"login":"alice"},"base":{"repo":{"full_name":"o/r"}},"head":{"sha":"next"}}`)
					case "GET /repos/o/r/pulls/7/comments":
						fmt.Fprint(w, `[{"id":2,"user":{"id":9}}`)
						for _, tr := range group.Triggers {
							body := tr.Body
							if tr.CommentID == bad && mode != "revoked" && mode != "temporary" {
								body = "edited"
							}
							fmt.Fprintf(w, `,{"id":%d,"in_reply_to_id":2,"user":{"id":%d,"type":"User","login":"alice"},"body":%q,"updated_at":%q}`, tr.CommentID, tr.AuthorID, body, tr.UpdatedAt.Format(time.RFC3339Nano))
						}
						fmt.Fprint(w, `]`)
					case "GET /repos/o/r/collaborators/alice/permission":
						if mode == "temporary" {
							w.WriteHeader(503)
							return
						}
						role := "maintain"
						if mode == "revoked" {
							role = "read"
						}
						fmt.Fprintf(w, `{"role_name":%q,"user":{"id":43,"login":"alice"}}`, role)
					case "POST /graphql":
						fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":2}]}}]}}}}}`)
					default:
						t.Errorf("unexpected request %s", r.URL)
					}
				}))
				defer server.Close()
				checks := replyChecks{client: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, attempt: Attempt{Head: "next", replyLogin: "me", replyViewer: 9}, closed: map[int64]bool{}, rejected: map[state.RecheckKey]bool{}, excluded: map[int64]bool{}}
				checks.attempt.Pending = []followup.Recheck{group}
				checks.attempt.RefreshPending = func(context.Context) ([]followup.Recheck, error) { return []followup.Recheck{group}, nil }
				for _, phase := range []string{"initial", "refresh", "target"} {
					var req runner.PRRequest
					var target *followup.Recheck
					if phase == "target" {
						target = &group
					}
					err := checks.prepare(t.Context(), &req, target)
					accepted := req.Pending
					if err == nil && phase == "refresh" {
						accepted, err = req.RefreshPending(t.Context())
					}
					if mode == "temporary" {
						if err == nil || len(accepted) > 0 || len(checks.rejected) > 0 {
							t.Fatal("partial authorization")
						}
						continue
					}
					if err != nil || len(accepted) != 1 || len(accepted[0].Triggers) != 1 || accepted[0].Triggers[0].CommentID != good || !checks.excluded[bad] || checks.excluded[good] || len(checks.rejected) > 0 {
						t.Fatalf("accepted %v excluded %v err %v", accepted, checks.excluded, err)
					}
					filtered := accepted[0]
					if filtered.Key() != original || filtered.ID != q.ID || len(group.Triggers) != 2 {
						t.Fatal("lost original version")
					}
					if phase == "target" && (req.Target == nil || len(req.Target.Triggers) != 1 || req.Target.Triggers[0].CommentID != good) {
						t.Fatal("unfiltered target")
					}
					if !req.ExcludedReplies[bad] || req.ExcludedReplies[good] {
						t.Fatal("ordinary discussion fallback")
					}
					if got := consumedRechecks(Attempt{Pending: accepted}, store.Draft{Rechecks: []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}}); len(got) != 1 || got[0] != original {
						t.Fatal("wrong consumption key", got)
					}
					filtered.Head = "next"
					d := newReplyDraft(filtered, finding.Finding{}, finding.Recheck{ID: "f2"}, "en", "me", 9, server.URL)
					if phase == "refresh" {
						st, err := state.Open(t.TempDir())
						if err != nil {
							t.Fatal(err)
						}
						doc := h.engine.book.PublishedPR(q.PR)
						if err := st.SavePR(doc); err != nil {
							t.Fatal(err)
						}
						book, err := state.OpenBook(st, h.clock.Now)
						if err != nil {
							t.Fatal(err)
						}
						parent := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "next", Rechecks: d.Rechecks}
						finish := state.AttemptEvent{ID: "push", Ev: state.EvFinished, Head: "next", At: h.clock.Now(), Outcome: state.OutcomeSucceeded}
						if err := book.SaveDraftWithReplies(&parent, finish, []state.RecheckKey{filtered.Key()}, nil, []store.Draft{d}); err != nil {
							t.Fatal(err)
						}
						reopened, err := state.OpenBook(st, h.clock.Now)
						if err != nil {
							t.Fatal(err)
						}
						if _, pending := reopened.RecheckTarget(q.PR, original); pending {
							t.Fatal("merged group replayed")
						}
						if len(parent.ReplyDraftIDs) != 1 || parent.ReplyDraftIDs[0] != state.ReplyID(q.RootID, q.ID) {
							t.Fatal(parent.ReplyDraftIDs)
						}
						d, err = reopened.LoadDraft(parent.ReplyDraftIDs[0])
						if err != nil || d.Reply == nil || len(d.Reply.Triggers) != 1 || d.Reply.Triggers[0].CommentID != good {
							t.Fatal(d, err)
						}
					}
					if err := followup.VerifyReply(t.Context(), checks.client, "me", 9, followup.DraftRequest(d)); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}
