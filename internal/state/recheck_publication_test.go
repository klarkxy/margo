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
