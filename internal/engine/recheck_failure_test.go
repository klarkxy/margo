package engine

import (
	"context"
	"errors"
	"iter"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type pushRecheckStream struct{ err error }

func (s pushRecheckStream) Stream(_ context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		last := req.Messages[len(req.Messages)-1]
		response := `{"findings":[]}`
		if strings.Contains(last.Parts[len(last.Parts)-1].Text, "rechecker") {
			if s.err != nil {
				yield(llm.Event{}, s.err)
				return
			}
			response = `{"rechecks":[{"id":"f2","status":"unclear"}]}`
		}
		if yield(llm.Event{Kind: llm.EventTextDelta, Text: response}, nil) {
			yield(llm.Event{Kind: llm.EventDone, StopReason: "stop"}, nil)
		}
	}
}

func TestPushRecheckExecutionFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"timeout", context.DeadlineExceeded}, {"permanent", errors.New("invalid request")}, {"model_unclear", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			failed := tc.err != nil
			h, _, actor, scan := setupRecheckInbox(t, func() {})
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			before := e.book.PublishedPR(k)
			scan(7)
			actor(func() {
				e.executor = targetExecutor{h.exec}
				e.settings.PerHour = 1
				pr := e.prs[k]
				pr.obs.HeadSHA = "next"
				pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
				e.decideAndDispatch([]state.PRKey{k})
			})
			a := h.awaitStarted()
			if a.Trigger != policy.TriggerWatch || a.Head != "next" || len(a.Pending) != 2 {
				t.Fatal(a)
			}
			pending, err := a.RefreshPending(t.Context())
			if err != nil || len(pending) != 2 {
				t.Fatal(pending, err)
			}
			// The current PR is now H2. The same comments must not start new requests.
			scan(10)
			d := draftFor("o", "r", 7, "next")
			file := &diff.File{Path: "x.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package x", HeadLine: 1}}}}}
			input := &source.ReviewInput{Mode: source.ModePR, Head: a.Head, RepoDir: t.TempDir(), Diff: &diff.Set{Files: []*diff.File{file}}, Prior: []source.PriorFinding{{Finding: before.Findings[1].Finding, Replies: []source.ThreadReply{{Body: pending[0].Triggers[0].Body}}}}}
			res, err := review.Run(t.Context(), review.Options{Input: input, Client: pushRecheckStream{tc.err}, Model: "fake", Plan: "groups", Artifacts: &review.Artifacts{Dir: t.TempDir()}})
			if err != nil || slices.ContainsFunc(res.Failures, func(f review.Failure) bool { return f.Agent == "recheck" }) != failed || !slices.ContainsFunc(res.Agents, func(a review.AgentReport) bool { return a.Kind == "reviewer" && !a.Failed }) || len(res.Rechecks) != 1 || res.Rechecks[0].Status != finding.RecheckUnclear || res.Rechecks[0].ExecutionFailed != failed {
				t.Fatal(err, res.Agents, res.Rechecks)
			}
			d.Rechecks = append(res.Rechecks, finding.Recheck{ID: "f1", Status: finding.RecheckOpen})
			v := h.finishAndWait(a.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 17}})
			if v.Outcome != state.OutcomeSucceeded {
				t.Fatal(v)
			}
			h.cancel()
			<-e.loopDone
			e.bgWG.Wait()
			r, book := recoverFinishForTest(t, h)
			r.watcher = e.watcher
			r.publisher = h.publisher
			r.executor = e.executor
			r.me = "me"
			r.settings = e.settings
			r.settings.PerHour = 10
			r.discovery.inventory = e.discovery.inventory
			r.pr(k).obs = e.prs[k].obs
			saved, err := book.LoadDraft(v.DraftID)
			if err != nil {
				t.Fatal(err)
			}
			if !failed {
				if len(saved.PendingRechecks) != 0 || len(r.pendingRechecks(k)) != 0 || saved.Rechecks[0].Status != finding.RecheckUnclear {
					t.Fatal("model unclear should consume")
				}
				return
			}
			if !saved.Rechecks[0].ExecutionFailed || len(r.pendingRechecks(k)) == 0 || !reflect.DeepEqual(saved.PendingRechecks, []string{"f2"}) {
				t.Fatal("failed placeholder consumed evidence or released draft")
			}
			if _, _, err := book.ClaimDraft(saved.ID); !errors.Is(err, store.ErrRecheckPending) {
				t.Fatal(err)
			}
			h.engine = r
			ctx, cancel := context.WithCancel(t.Context())
			go r.loop(ctx)
			defer func() { cancel(); <-r.loopDone; r.bgWG.Wait() }()
			if err := r.call(ctx, func() error { r.startReplies(); return nil }); err != nil {
				t.Fatal(err)
			}

			retry := h.awaitStarted()
			if retry.Head != "next" || retry.Trigger != triggerRecheck || retry.RequestID != "f2" {
				t.Fatal(retry)
			}
			final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "checked on H2"}
			v = h.finishAndWait(retry.ID, ExecResult{Rechecks: []finding.Recheck{final}, Usage: &state.Usage{Output: 11}})
			if v.Outcome != state.OutcomeSucceeded {
				t.Fatal(v)
			}
			saved, err = book.LoadDraft(saved.ID)
			if err != nil || len(saved.PendingRechecks) != 0 || len(saved.Rechecks) != 2 || saved.Rechecks[0] != final || saved.Rechecks[1].ID != "f1" {
				t.Fatal(saved, err)
			}
			after := book.PublishedPR(k)
			if !reflect.DeepEqual(before.Drafts, after.Drafts) || !reflect.DeepEqual(before.Findings[0], after.Findings[0]) {
				t.Fatal("baseline or other finding changed")
			}
			if err := r.call(ctx, func() error {
				if len(r.pendingRechecks(k)) != 0 || len(r.watchStarts) != 2 {
					t.Error("retry not consumed exactly once")
				}
				if g, p := r.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 28 || p != 28 {
					t.Error(g, p)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			assertSingleFinishedEvent(t, h.store, a.ID)
			assertSingleFinishedEvent(t, h.store, retry.ID)
			h.expectNoStart()
		})
	}
}
