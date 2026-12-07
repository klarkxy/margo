package store

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
)

func openPRFindingsTestDB(t *testing.T) *DB {
	t.Helper()
	restore := SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	db, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPRFindingsLifecycle(t *testing.T) {
	db := openPRFindingsTestDB(t)
	f := finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityHigh, Path: "x.go", StartLine: 1, EndLine: 2, Title: "title"}
	if err := db.UpsertPRFindings([]PRFinding{{Repo: "O/R", Number: 7, Finding: f, Status: PRFindingOpen, CommentID: 42, PostedDraftID: "d1", LastCheckedHead: "h1"}}); err != nil {
		t.Fatal(err)
	}
	f.Title = "changed"
	if err := db.UpsertPRFindings([]PRFinding{{Repo: "o/r", Number: 7, Finding: f, Status: PRFindingUnclear, CommentID: 0, PostedDraftID: "d2", LastCheckedHead: "h2"}}); err != nil {
		t.Fatal(err)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].CommentID != 0 || rows[0].Status != PRFindingUnclear || rows[0].PostedDraftID != "d2" {
		t.Fatalf("rows %#v", rows)
	}
	if err := db.SetPRFindingStatus("o/r", 7, "f1", PRFindingResolved, "h3"); err != nil {
		t.Fatal(err)
	}
	rows, _ = db.PRFindings("o/r", 7)
	if rows[0].Status != PRFindingResolved || rows[0].LastCheckedHead != "h3" {
		t.Fatalf("row %#v", rows[0])
	}
}

func TestLocalFindingWritesApplyDespiteNewerReceiptTimestamp(t *testing.T) {
	db := openPRFindingsTestDB(t)
	f := finding.Finding{ID: "f1"}
	entry := PRFinding{Repo: "o/r", Number: 7, Finding: f, Status: PRFindingOpen}
	draft := Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "h"}
	if err := db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	_, token, err := db.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := db.BeginPublish(draft.ID, token, PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	record := PostRecord{PublishID: intent.ID, ReviewID: 123, PostedAt: time.Now().Add(time.Hour)}
	if err := db.FinishPublish(draft.ID, token, record, []PRFinding{entry}, false); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		rows, err := db.PRFindings("o/r", 7)
		if err != nil || len(rows) != 1 || rows[0].Status != want {
			t.Errorf("want %s, got %#v, %v", want, rows, err)
		}
	}
	if err := db.SetPRFindingStatus("o/r", 7, f.ID, PRFindingUnclear, "local"); err != nil {
		t.Fatal(err)
	}
	check(PRFindingUnclear)
	entry.Status = PRFindingResolved
	if err := db.UpsertPRFindings([]PRFinding{entry}); err != nil {
		t.Fatal(err)
	}
	check(PRFindingResolved)
}

func TestLatestPostedDraftPicksNewest(t *testing.T) {
	db := openPRFindingsTestDB(t)
	for i, tm := range []time.Time{time.Unix(100, 0), time.Unix(200, 0)} {
		d := Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "h", Model: "m", Language: "en", Findings: []finding.Finding{}}
		if err := db.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
		if err := db.MarkDraftPosted(d.ID, PostRecord{ReviewID: int64((i + 1) * 10), PostedAt: tm}); err != nil {
			t.Fatal(err)
		}
	}
	got, ok, err := db.LatestPostedDraft("o", "r", 7)
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if got.Posted.ReviewID != 20 {
		t.Fatalf("got %#v", got.Posted)
	}
	if _, ok, err := db.LatestPostedDraft("o", "r", 8); err != nil || ok {
		t.Fatalf("unexpected %v %v", ok, err)
	}
	d := Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "h", CreatedAt: time.Now().Add(time.Hour)}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDraftPosted(d.ID, PostRecord{ReviewID: 15, PostedAt: time.Unix(200, 0)}); err != nil {
		t.Fatal(err)
	}
	got, ok, err = db.LatestPostedDraft("o", "r", 7)
	if err != nil || !ok || got.Posted.ReviewID != 20 {
		t.Fatalf("same-time baseline review: %#v, %v, %v", got.Posted, ok, err)
	}
}

func TestFinishOlderPublishPreservesNewerFindingState(t *testing.T) {
	t.Run("different submission times", func(t *testing.T) {
		testFinishOlderPublish(t, time.Unix(200, 0), time.Unix(300, 0), false)
	})
	t.Run("same submission time", func(t *testing.T) {
		testFinishOlderPublish(t, time.Unix(200, 0), time.Unix(200, 0), false)
	})
	t.Run("repair saved receipt", func(t *testing.T) {
		testFinishOlderPublish(t, time.Unix(200, 0), time.Unix(300, 0), true)
	})
}

func testFinishOlderPublish(t *testing.T, olderAt, newerAt time.Time, partialReceipt bool) {
	t.Helper()
	db := openPRFindingsTestDB(t)
	type submission struct {
		draft  Draft
		token  string
		record PostRecord
	}
	begin := func(head string, id int64, postedAt time.Time, rechecks []finding.Recheck) submission {
		t.Helper()
		draft := Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Rechecks: rechecks}
		if err := db.SaveDraft(&draft); err != nil {
			t.Fatal(err)
		}
		_, token, err := db.ClaimDraft(draft.ID)
		if err != nil {
			t.Fatal(err)
		}
		intent, err := db.BeginPublish(draft.ID, token, PublishIntent{})
		if err != nil {
			t.Fatal(err)
		}
		return submission{draft, token, PostRecord{ReviewID: id, PostedAt: postedAt, PublishID: intent.ID}}
	}
	finish := func(s submission, entries ...PRFinding) {
		t.Helper()
		if err := db.FinishPublish(s.draft.ID, s.token, s.record, entries, false); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(s submission, id, status string) PRFinding {
		return PRFinding{Repo: "o/r", Number: 7, Finding: finding.Finding{ID: id},
			Status: status, PostedDraftID: s.draft.ID, LastCheckedHead: s.draft.HeadSHA}
	}
	initial := begin("first", 100, time.Unix(100, 0), nil)
	finish(initial, entry(initial, "both", PRFindingOpen), entry(initial, "older-only", PRFindingOpen))
	older := begin("older", 200, olderAt, []finding.Recheck{
		{ID: "both", Status: PRFindingUnclear},
		{ID: "older-only", Status: PRFindingResolved},
	})
	newer := begin("newer", 300, newerAt, []finding.Recheck{{ID: "both", Status: PRFindingResolved}})
	olderInline := entry(older, "republished", PRFindingDismissed)
	olderCompeting := entry(older, "with-thread", PRFindingDismissed)
	if partialReceipt {
		if err := db.FinishPublish(older.draft.ID, older.token, older.record, []PRFinding{olderInline, olderCompeting}, true); err != nil {
			t.Fatal(err)
		}
	}
	newerInline := entry(newer, "with-thread", PRFindingOpen)
	newerInline.CommentID = 601
	finish(newer, entry(newer, "republished", PRFindingOpen), newerInline)
	olderInline.CommentID = 501
	olderCompeting.CommentID = 502
	finish(older, olderInline, olderCompeting)
	rows, err := db.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 || rows[0].Status != PRFindingResolved || rows[0].LastCheckedHead != "newer" ||
		rows[1].Status != PRFindingResolved || rows[1].LastCheckedHead != "older" ||
		rows[2].Status != PRFindingOpen || rows[2].PostedDraftID != newer.draft.ID || rows[2].LastCheckedHead != "newer" ||
		rows[3].CommentID != 601 || rows[3].PostedDraftID != newer.draft.ID {
		t.Fatalf("unexpected finding state after out-of-order publish: %#v", rows)
	}
	if rows[2].CommentID != 501 {
		t.Fatalf("lost the only known comment ID: got %d, want 501", rows[2].CommentID)
	}
	draft, err := db.LoadDraft(older.draft.ID)
	if err != nil || draft.Posted == nil || draft.Posted.ReviewID != older.record.ReviewID || draft.PublishIntent != nil {
		t.Fatalf("older receipt was not recorded: %#v, %v", draft.Posted, err)
	}
}
