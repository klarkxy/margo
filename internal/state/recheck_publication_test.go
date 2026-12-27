package state

import (
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestFinishPublishPreservesFailedRecheckHistory(t *testing.T) {
	book, key, target := recheckBook(t)
	before := book.PublishedPR(key)
	draft := bookTestDraft()
	draft.HeadSHA = "new-head"
	draft.Findings = nil
	draft.Rechecks = []finding.Recheck{
		{ID: target.FindingID, Status: finding.RecheckUnclear, ExecutionFailed: true},
		{ID: "f2", Status: finding.RecheckResolved, Note: "checked"},
	}
	if err := book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(draft.ID, token, store.PublishIntent{Rechecks: draft.Rechecks})
	if err != nil {
		t.Fatal(err)
	}
	record := store.PostRecord{PublishID: intent.ID, ReviewID: 100, PostedAt: time.Now().Add(time.Minute), Rechecks: draft.Rechecks}
	if err := book.FinishPublish(draft.ID, token, record, nil, false); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenBook(book.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	after := reopened.PublishedPR(key)
	if len(after.Findings) != 2 {
		t.Fatalf("unexpected findings: %+v", after.Findings)
	}
	for _, row := range after.Findings {
		switch row.Finding.ID {
		case target.FindingID:
			for _, old := range before.Findings {
				if old.Finding.ID == row.Finding.ID && !reflect.DeepEqual(row, old) {
					t.Fatalf("failed placeholder changed prior history: before=%+v after=%+v", old, row)
				}
			}
		case "f2":
			if row.Status != finding.RecheckResolved || row.LastCheckedHead != draft.HeadSHA || row.LastReviewID != 100 {
				t.Fatalf("completed decision was lost: %+v", row)
			}
		}
	}
}

func TestUnconfirmedReviewEvidenceBoundToClaimAndIntent(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	parts, pending := []int64{98}, []int64{101}
	if book.SaveUnconfirmedReviews(d.ID, "stale", intent.ID, parts, pending) == nil || book.SaveUnconfirmedReviews(d.ID, token, "stale", parts, pending) == nil {
		t.Fatal("accepted a stale claim or intent")
	}
	if err := book.SaveUnconfirmedReviews(d.ID, token, intent.ID, parts, pending); err != nil {
		t.Fatal(err)
	}
	parts[0], pending[0] = 1, 2
	saved, err := book.LoadDraft(d.ID)
	if err != nil || saved.PublishIntent == nil || !reflect.DeepEqual(saved.PublishIntent.PartReviewIDs, []int64{98}) ||
		!reflect.DeepEqual(saved.PublishIntent.PendingReviewIDs, []int64{101}) {
		t.Fatalf("aliased evidence: %+v %v", saved.PublishIntent, err)
	}
	record := store.PostRecord{PublishID: intent.ID, ReviewID: 99, PostedAt: time.Now(), ReviewIDs: []int64{98, 99}, PendingReviewIDs: []int64{101}}
	if err := book.FinishPublish(d.ID, token, record, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := book.SaveUnconfirmedReviews(d.ID, token, intent.ID, nil, nil); err == nil {
		t.Fatal("changed confirmed receipt")
	}
	saved, err = book.LoadDraft(d.ID)
	if err != nil || saved.PublishIntent == nil || saved.Posted == nil || len(saved.PublishIntent.PartReviewIDs)+len(saved.PublishIntent.PendingReviewIDs) != 0 ||
		!reflect.DeepEqual(saved.Posted.PendingReviewIDs, record.PendingReviewIDs) {
		t.Fatalf("wrong evidence owner after receipt: %+v %v", saved, err)
	}
}
