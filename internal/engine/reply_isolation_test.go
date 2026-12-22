package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/followup"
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
