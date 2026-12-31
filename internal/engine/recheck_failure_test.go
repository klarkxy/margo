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
	"github.com/klarkxy/margo/internal/followup"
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
		task := last.Parts[len(last.Parts)-1].Text
		response := `{"findings":[]}`
		switch {
		case strings.Contains(task, "rechecker"):
			if s.err != nil {
				yield(llm.Event{}, s.err)
				return
			}
			response = `{"rechecks":[{"id":"f2","status":"unclear"}]}`
		case strings.Contains(task, "# Your task: survey the change"):
			response = "1. Purpose\nSmall change.\n2. Facts\nUpdated file.\n3. Open questions\nNone."
		case strings.Contains(task, "# Next task: plan the review"):
			response = `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"change","focus":"check change","questions":["ok?"]}]}`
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
				if b := r.dailyTokenBudget(h.clock.Now(), k.FullName()); b.GlobalUsed != 28 || b.OwnerUsed != 28 || b.RepoUsed != 28 {
					t.Errorf("expected push and recheck charged once at every scope: %+v", b)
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

func independentGroupHandoff(t *testing.T) (*harness, func(func()), func(int32), state.PRDoc, Attempt, AttemptView) {
	t.Helper()
	h, _, actor, scan := setupRecheckInbox(t)
	e := h.engine
	k := state.NewPRKey("o", "r", 7)
	scan(0)
	before := e.book.PublishedPR(k)
	scan(5)
	actor(func() {
		e.cfg.Watch.AutoPost = true
		h.cfg.Watch.AutoPost = true
		e.settings.PerHour = 1
		pr := e.prs[k]
		pr.obs.HeadSHA = "next"
		pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
		e.decideAndDispatch([]state.PRKey{k})
	})
	push := h.awaitStarted()
	if len(push.Pending) != 1 || push.Pending[0].ID != 25 {
		t.Fatal(push)
	}
	d := draftFor("o", "r", 7, "next")
	input := &source.ReviewInput{Mode: source.ModePR, Head: push.Head, RepoDir: t.TempDir(), Diff: &diff.Set{Files: []*diff.File{{Path: "x.go", Status: diff.StatusModified, Added: 1}}}, Prior: []source.PriorFinding{{Finding: before.Findings[1].Finding}}}
	res, err := review.Run(t.Context(), review.Options{Input: input, Client: pushRecheckStream{errors.New("recheck failed")}, Model: "fake", Artifacts: &review.Artifacts{Dir: t.TempDir()}})
	if err != nil || res.Coverage == nil || res.Coverage.RunFailure == nil || !res.Coverage.RunFailure.RecheckOnly || res.Coverage.CompletedDirections != 1 {
		t.Fatalf("expected a real recheck-only failure, got %+v, %v", res.Coverage, err)
	}
	d.Coverage = res.Coverage
	d.Assessment = res.Assessment
	d.RecheckApprovalWithheld = res.RecheckApprovalWithheld
	if d.Assessment == nil || d.Assessment.Verdict != finding.AssessmentNeedsDecision {
		t.Fatalf("approval not withheld: %+v", d.Assessment)
	}
	d.Rechecks = append(res.Rechecks, finding.Recheck{ID: "f1", Status: finding.RecheckOpen})
	v := h.finishAndWait(push.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 17}})
	if v.Publish == nil || v.Publish.Status != PublicationDeferred || v.Publish.Reason != ReasonRecheckPending {
		t.Fatal(v.Publish)
	}
	scan(21)
	actor(func() {
		if len(e.pendingRechecks(k)) != 2 {
			t.Error("missing A or B")
		}
	})
	expectNoPost(h)
	return h, actor, scan, before, push, v
}

func TestRecheckIndependentGroupHandoff(t *testing.T) {
	h, _, _, before, push, v := independentGroupHandoff(t)
	e := h.engine
	k := state.NewPRKey("o", "r", 7)
	h.cancel()
	<-e.loopDone
	e.bgWG.Wait()
	r, book := recoverFinishForTest(t, h)
	r.watcher = e.watcher
	r.publisher = h.publisher
	r.executor = targetExecutor{h.exec}
	r.me = "me"
	r.settings = e.settings
	r.settings.PerHour = 10
	r.discovery.inventory = e.discovery.inventory
	r.pr(k).obs = e.prs[k].obs
	h.engine = r
	ctx, cancel := context.WithCancel(t.Context())
	go r.loop(ctx)
	defer func() { cancel(); <-r.loopDone; r.bgWG.Wait() }()
	if err := r.call(ctx, func() error { r.startReplies(); return nil }); err != nil {
		t.Fatal(err)
	}
	retry := h.awaitStarted()
	if retry.Head != "next" || retry.RequestID != "f2" {
		t.Fatal(retry)
	}
	seen := map[int64]bool{}
	for _, q := range retry.Pending {
		seen[q.ID] = true
	}
	if !seen[25] || !seen[61] {
		t.Error("target missing one of A and B", seen)
	}
	final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "both groups checked"}
	for _, q := range retry.Pending {
		if q.ID == 61 {
			row, ok := book.RecheckTarget(k, q.Key())
			if !ok {
				t.Fatal("missing B")
			}
			applied, err := book.ApplyRecheck(k, q.Key(), row, final, state.AttemptEvent{Ev: state.EvFinished, ID: "only-b", PR: k.String(), Head: retry.Head, At: h.clock.Now(), Outcome: state.OutcomeSucceeded})
			if err != nil || applied {
				t.Fatal("B alone displaced A", applied, err)
			}
		}
	}
	h.finishAndWait(retry.ID, ExecResult{Rechecks: []finding.Recheck{final}, Usage: &state.Usage{Output: 11}})
	reopened, err := state.OpenBook(h.store, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range retry.Pending {
		if got, ok := reopened.RecheckResult(k, group.Key()); !ok || got != final {
			t.Fatalf("lost result for %d: %+v", group.ID, got)
		}
	}
	saved, err := book.LoadDraft(v.DraftID)
	if err != nil || len(saved.PendingRechecks) != 0 || len(saved.Rechecks) != 2 || saved.Rechecks[0] != final || saved.Rechecks[1].ID != "f1" {
		t.Fatalf("draft stranded: pending=%v results=%v err=%v", saved.PendingRechecks, saved.Rechecks, err)
	}
	if saved.Coverage == nil || saved.Coverage.RunFailure != nil || saved.Coverage.Status != store.CoverageComplete || saved.BlocksAutoPost() {
		t.Fatal("repaired coverage still blocked", saved.Coverage)
	}
	if saved.Assessment == nil || saved.Assessment.Verdict != finding.AssessmentApproved || saved.Assessment.Summary != "ok" {
		t.Fatalf("repaired draft lost original assessment: %+v", saved.Assessment)
	}
	select {
	case posted := <-h.publisher.posts:
		if posted != saved.ID {
			t.Fatal(posted)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("not posted")
	}
	r.pubWG.Wait()
	h.barrier()
	after := book.PublishedPR(k)
	if !reflect.DeepEqual(before.Drafts, after.Drafts) || !reflect.DeepEqual(before.Findings[0], after.Findings[0]) {
		t.Fatal("unrelated change")
	}
	if err := r.call(ctx, func() error {
		r.decideAndDispatch(nil)
		if len(r.pendingRechecks(k)) != 0 || len(r.watchStarts) != 2 {
			t.Error("unexpected replay")
		}
		if g, p := r.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 28 || p != 28 {
			t.Error(g, p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertSingleFinishedEvent(t, h.store, push.ID)
	assertSingleFinishedEvent(t, h.store, retry.ID)
	expectNoPost(h)
	h.expectNoStart()
}

func TestRecheckIndependentGroupH3(t *testing.T) {
	h, actor, scan, before, h2, v2 := independentGroupHandoff(t)
	e := h.engine
	k := state.NewPRKey("o", "r", 7)
	actor(func() {
		e.settings.PerHour = 2
		pr := e.prs[k]
		pr.obs.HeadSHA = "third"
		pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
		e.decideAndDispatch([]state.PRKey{k})
	})
	push := h.awaitStarted()
	if push.Head != "third" || len(push.Pending) != 2 {
		t.Fatal(push)
	}
	scan(22)
	d := draftFor("o", "r", 7, "third")
	d.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckUnclear, ExecutionFailed: true}, {ID: "f1", Status: finding.RecheckOpen}}
	v := h.finishAndWait(push.ID, ExecResult{Draft: d, Usage: &state.Usage{Output: 13}})
	if v.Publish == nil || v.Publish.Status != PublicationDeferred {
		t.Fatal(v)
	}
	expectNoPost(h)
	h.cancel()
	<-e.loopDone
	e.bgWG.Wait()
	r, book := recoverFinishForTest(t, h)
	r.watcher = e.watcher
	r.publisher = h.publisher
	r.executor = targetExecutor{h.exec}
	r.me = "me"
	r.settings = e.settings
	r.settings.PerHour = 10
	r.discovery.inventory = e.discovery.inventory
	r.pr(k).obs = e.prs[k].obs
	h.engine = r
	old, err := book.LoadDraft(v2.DraftID)
	if err != nil || old.Status != store.DraftStale {
		t.Fatal(old, err)
	}
	groups := r.pendingRechecks(k)
	if len(groups) != 2 {
		t.Fatal(groups)
	}
	for _, q := range groups {
		row, ok := book.RecheckTarget(k, q.Key())
		if !ok || row.RecheckHead(q.Key()) != map[int64]string{25: "third", 61: "next"}[q.ID] {
			t.Fatal("wrong execution head", q)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	go r.loop(ctx)
	defer func() { cancel(); <-r.loopDone; r.bgWG.Wait() }()
	if err := r.call(ctx, func() error { r.startReplies(); return nil }); err != nil {
		t.Fatal(err)
	}
	retry := h.awaitStarted()
	if retry.Head != "third" || retry.ExpectedHead != "third" || retry.Trigger != triggerRecheck || len(retry.Pending) != 0 {
		t.Fatal(retry)
	}
	if err := r.call(ctx, func() error {
		if r.prs[k].running.target.request.ID != 25 {
			t.Error("expected only A")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := book.ClaimDraft(v.DraftID); !errors.Is(err, store.ErrRecheckPending) {
		t.Fatal(err)
	}
	expectNoPost(h)
	final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "A on H3"}
	done := h.finishAndWait(retry.ID, ExecResult{Rechecks: []finding.Recheck{final}, Usage: &state.Usage{Output: 11}})
	if done.Outcome != state.OutcomeSucceeded {
		t.Fatal(done)
	}
	select {
	case posted := <-h.publisher.posts:
		if posted != v.DraftID {
			t.Fatal(posted)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("H3 not posted")
	}
	r.pubWG.Wait()
	h.barrier()
	saved, err := book.LoadDraft(v.DraftID)
	if err != nil || len(saved.PendingRechecks) != 0 || len(saved.Rechecks) != 2 || saved.Rechecks[0] != final || saved.Rechecks[1].ID != "f1" {
		t.Fatal(saved, err)
	}
	if err := r.call(ctx, func() error {
		r.decideAndDispatch(nil)
		left := r.pendingRechecks(k)
		if len(left) != 1 || left[0].ID != 61 {
			t.Error("B consumed", left)
		}
		if g, p := r.dailyTokenUsage(h.clock.Now(), k.FullName()); g != 41 || p != 41 {
			t.Error(g, p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after := book.PublishedPR(k)
	if !reflect.DeepEqual(before.Drafts, after.Drafts) || !reflect.DeepEqual(before.Findings[0], after.Findings[0]) {
		t.Fatal("unrelated change")
	}
	for _, a := range []Attempt{h2, push, retry} {
		assertSingleFinishedEvent(t, h.store, a.ID)
	}
	expectNoPost(h)
	h.expectNoStart()
}

func TestRecheckOlderAfterRefresh(t *testing.T) {
	for _, status := range []string{finding.RecheckResolved, finding.RecheckRebutted} {
		t.Run(status, func(t *testing.T) {
			h, c, actor, scan := setupRecheckInbox(t, func() {})
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			before := e.book.PublishedPR(k)
			actor(func() { e.executor = targetExecutor{h.exec} })
			scan(30)
			first := h.awaitStarted()
			queue := func(wantErr bool) {
				idx := followup.Registered(e.book, 9, func(state.PRKey) bool { return true })[k.FullName()]
				if err := followup.QueueRechecks(t.Context(), h.store, e.book, c, "me", k.FullName(), idx); (err != nil) != wantErr {
					t.Fatalf("authorization retry: %v", err)
				}
			}
			queue(true)
			b, err := followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			if err != nil || len(b.Pending[28]) != 1 || len(b.Pending[29]) != 1 {
				t.Fatal("both replies must be pending", err)
			}
			if v := h.finishAndWait(first.ID, ExecResult{Rechecks: []finding.Recheck{{ID: "f2", Status: status}}}); v.Outcome != state.OutcomeSucceeded {
				t.Fatal(v)
			}
			queue(true)
			actor(func() {
				e.executor = h.exec
				pr := e.prs[k]
				pr.obs.HeadSHA = "next"
				pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
				e.decideAndDispatch([]state.PRKey{k})
			})
			push := h.awaitStarted()
			input, err := push.RefreshPending(t.Context())
			if err != nil || len(input) != 1 || input[0].ID != 29 {
				t.Fatal(input, err)
			}
			queue(false)
			b, err = followup.LoadInbox(h.store, c.BaseURL, 9, k.FullName())
			old, ok := b.Request(28)
			if err != nil || !ok || old.ID != 28 || old.PendingFrom != 25 {
				t.Fatal(b.Rechecks, err)
			}
			actor(func() {
				if len(e.pendingRechecks(k)) != 2 {
					t.Error("expected both eligible before finish")
				}
			})
			d := draftFor("o", "r", 7, "next")
			d.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}
			v := h.finishAndWait(push.ID, ExecResult{Draft: d, RecheckInput: input})
			h.cancel()
			<-e.loopDone
			e.bgWG.Wait()
			r, book := recoverFinishForTest(t, h)
			r.watcher = e.watcher
			r.executor = targetExecutor{h.exec}
			r.me = "me"
			r.settings = e.settings
			r.discovery.inventory = e.discovery.inventory
			r.pr(k).obs = e.prs[k].obs
			h.engine = r
			ctx, cancel := context.WithCancel(t.Context())
			go r.loop(ctx)
			defer func() { cancel(); <-r.loopDone; r.bgWG.Wait() }()
			row, ok := book.RecheckTarget(k, old.Key())
			if !ok || !row.BoundRecheck(old.Key()) || row.RecheckHead(old.Key()) != "next" {
				t.Fatal("older group lost after restart")
			}
			if _, ok := book.RecheckResult(k, old.Key()); ok {
				t.Fatal("unread group credited")
			}
			if _, ok := book.RecheckTarget(k, input[0].Key()); ok {
				t.Fatal("replayed checked group")
			}
			final := finding.Recheck{ID: "f2", Status: finding.RecheckOpen, Note: "checked 28"}
			if err := r.call(ctx, func() error { r.startReplies(); return nil }); err != nil {
				t.Fatal(err)
			}
			retry := h.awaitStarted()
			if retry.Head != "next" || retry.RequestID != "f2" {
				t.Fatal(retry)
			}
			if err := r.call(ctx, func() error {
				if r.pr(k).running.target.request.Key() != old.Key() {
					t.Error("wrong retry evidence")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if done := h.finishAndWait(retry.ID, ExecResult{Rechecks: []finding.Recheck{final}}); done.Outcome != state.OutcomeSucceeded {
				t.Fatal(done)
			}
			book, err = state.OpenBook(h.store, h.clock.Now)
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range b.Rechecks {
				if _, ok := book.RecheckTarget(k, q.Key()); ok {
					t.Fatalf("replay %d", q.ID)
				}
			}
			saved, err := book.LoadDraft(v.DraftID)
			if err != nil || len(saved.PendingRechecks) != 0 || len(saved.Rechecks) != 1 || saved.Rechecks[0] != final {
				t.Fatal(saved, err)
			}
			after := book.PublishedPR(k)
			if !reflect.DeepEqual(before.Drafts, after.Drafts) || !reflect.DeepEqual(before.Findings[0], after.Findings[0]) {
				t.Fatal("baseline or blocker changed")
			}
		})
	}
}
