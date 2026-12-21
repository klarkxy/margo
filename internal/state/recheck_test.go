package state

import (
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func recheckBook(t *testing.T) (*Book, PRKey, RecheckKey) {
	t.Helper()
	b := openTestBook(t)
	d := bookTestDraft()
	d.Status = store.DraftPosted
	d.Posted = &store.PostRecord{ReviewID: 11, PostedAt: d.CreatedAt}
	if err := b.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	f := d.Findings[0]
	f.Evidence = []finding.Ref{{Note: "original"}}
	a := store.PRFinding{Repo: "o/r", Number: 7, Finding: f, Status: store.PRFindingOpen, CommentID: 1, PostedDraftID: d.ID, LastCheckedHead: d.HeadSHA}
	other := a
	other.Finding.ID, other.CommentID = "f2", 2
	if err := b.UpsertPRFindings([]store.PRFinding{a, other}); err != nil {
		t.Fatal(err)
	}
	return b, NewPRKey("o", "r", 7), RecheckKey{FindingID: f.ID, DraftID: d.ID, Head: "new", RootID: 1, CommentID: 3, UpdatedAt: d.CreatedAt}
}

func recheckFinish(k PRKey, key RecheckKey) AttemptEvent {
	return AttemptEvent{
		Ev: EvFinished, ID: "recheck", At: key.UpdatedAt, Outcome: OutcomeSucceeded,
		PR: k.String(), Head: key.Head, Usage: &Usage{UncachedInput: 42, Output: 7},
	}
}

func TestBookRecheckPersistsOnlyTarget(t *testing.T) {
	b, k, key := recheckBook(t)
	draft, err := b.LoadDraft(key.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	before, ok := b.RecheckTarget(k, key)
	if !ok {
		t.Fatal("old checked head prevented handoff")
	}
	finish := recheckFinish(k, key)
	result := finding.Recheck{ID: key.FindingID, Status: finding.RecheckResolved, Note: "fixed"}
	if applied, err := b.ApplyRecheck(k, key, before, result, finish); err != nil || !applied {
		t.Fatalf("apply = %v, %v", applied, err)
	}
	b, err = OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.PendingAttemptFinishes(); !reflect.DeepEqual(got, []AttemptEvent{finish}) {
		t.Fatalf("pending finishes = %+v", got)
	}
	rows, err := b.PRFindings("o/r", 7)
	if err != nil || len(rows) != 2 || rows[0].Status != store.PRFindingResolved || rows[0].LastCheckedHead != key.Head || !reflect.DeepEqual(rows[0].Finding, before.Finding) || rows[1].Status != store.PRFindingOpen || rows[1].Finding.Severity != finding.SeverityHigh || rows[1].LastCheckedHead != draft.HeadSHA {
		t.Fatalf("findings = %+v, %v", rows, err)
	}
	if got, ok, err := b.LatestPostedDraft("o", "r", 7); err != nil || !ok || !reflect.DeepEqual(got, draft) {
		t.Fatalf("baseline = %+v, %v", got, err)
	}
	if got, ok := b.RecheckResult(k, key); !ok || got != result {
		t.Fatalf("result = %+v, %v", got, ok)
	}
	key.UpdatedAt = key.UpdatedAt.Add(time.Second)
	if _, ok := b.RecheckResult(k, key); ok {
		t.Fatal("returned result for different edit")
	}
	if _, ok := b.RecheckTarget(k, key); ok {
		t.Fatal("resolved finding eligible")
	}
}

func TestBookRecheckRejectsInvalidFinish(t *testing.T) {
	b, k, key := recheckBook(t)
	before, _ := b.RecheckTarget(k, key)
	result := finding.Recheck{ID: key.FindingID, Status: finding.RecheckResolved}
	for name, invalidate := range map[string]func(*AttemptEvent){
		"event":   func(e *AttemptEvent) { e.Ev = EvStarted },
		"id":      func(e *AttemptEvent) { e.ID = "" },
		"time":    func(e *AttemptEvent) { e.At = time.Time{} },
		"outcome": func(e *AttemptEvent) { e.Outcome = OutcomeFailed },
		"pr":      func(e *AttemptEvent) { e.PR = NewPRKey("o", "r", 8).String() },
		"head":    func(e *AttemptEvent) { e.Head = "old" },
		"draft":   func(e *AttemptEvent) { e.DraftID = key.DraftID },
	} {
		t.Run(name, func(t *testing.T) {
			finish := recheckFinish(k, key)
			invalidate(&finish)
			if applied, err := b.ApplyRecheck(k, key, before, result, finish); applied || err == nil {
				t.Fatalf("apply = %v, %v", applied, err)
			}
			if got, ok := b.RecheckTarget(k, key); !ok || !reflect.DeepEqual(got, before) || len(b.PendingAttemptFinishes()) != 0 {
				t.Fatal("invalid finish changed recheck state")
			}
		})
	}
}

func TestBookRecheckStaleSnapshot(t *testing.T) {
	b, k, key := recheckBook(t)
	before, ok := b.RecheckTarget(k, key)
	if !ok {
		t.Fatal("missing target")
	}
	finish := recheckFinish(k, key)
	result := finding.Recheck{ID: key.FindingID, Status: finding.RecheckUnclear, Note: "need details"}
	stale := before
	stale.LastReviewID++
	if applied, err := b.ApplyRecheck(k, key, stale, result, finish); applied || err != nil {
		t.Fatalf("changed review = %v, %v", applied, err)
	}
	before.Finding.Evidence[0].Note = "changed"
	if applied, err := b.ApplyRecheck(k, key, before, result, finish); applied || err != nil {
		t.Fatalf("changed evidence = %v, %v", applied, err)
	}
	if got := b.PendingAttemptFinishes(); len(got) != 0 {
		t.Fatalf("stale snapshot staged finishes = %+v", got)
	}
	before, ok = b.RecheckTarget(k, key)
	if !ok || before.Finding.Evidence[0].Note != "original" {
		t.Fatal("snapshot leaked into book")
	}
	if applied, err := b.ApplyRecheck(k, key, before, result, finish); !applied || err != nil {
		t.Fatalf("apply = %v, %v", applied, err)
	}
	if _, ok := b.RecheckTarget(k, key); ok {
		t.Fatal("duplicate trigger eligible")
	}
	key.CommentID++
	staleFinish := finish
	staleFinish.ID = "stale"
	if applied, err := b.ApplyRecheck(k, key, before, result, staleFinish); applied || err != nil {
		t.Fatalf("stale apply = %v, %v", applied, err)
	}
	if got := b.PendingAttemptFinishes(); !reflect.DeepEqual(got, []AttemptEvent{finish}) {
		t.Fatalf("stale apply changed pending finishes = %+v", got)
	}
	if _, ok := b.RecheckTarget(k, key); !ok {
		t.Fatal("newer comment on unclear finding lost")
	}
}

func TestBookRecheckPushWatermark(t *testing.T) {
	b, k, key := recheckBook(t)
	before, _ := b.RecheckTarget(k, key)
	newer := key
	newer.UpdatedAt = newer.UpdatedAt.Add(time.Second)
	draft := bookTestDraft()
	draft.ID = "push"
	finish := AttemptEvent{Ev: EvFinished, ID: "attempt", At: newer.UpdatedAt, Outcome: OutcomeSucceeded}
	if err := b.SaveDraftWithAttemptFinish(&draft, finish, newer, key); err != nil {
		t.Fatal(err)
	}
	b, err := OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.RecheckTarget(k, newer); ok {
		t.Fatal("watermark regressed")
	}
	if _, ok := b.RecheckResult(k, newer); ok {
		t.Fatal("push manufactured result")
	}
	newer.CommentID++
	after, ok := b.RecheckTarget(k, newer)
	if !ok || !reflect.DeepEqual(before.PRFinding, after.PRFinding) || before.LastReviewID != after.LastReviewID || !before.UpdatedAt.Equal(after.UpdatedAt) {
		t.Fatalf("push changed finding: %+v", after)
	}
}
