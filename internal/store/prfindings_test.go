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

func TestLatestPostedDraftPicksNewest(t *testing.T) {
	db := openPRFindingsTestDB(t)
	for i, tm := range []time.Time{time.Unix(100, 0), time.Unix(200, 0)} {
		d := Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "h", Model: "m", Language: "en", Findings: []finding.Finding{}}
		if err := db.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
		if err := db.MarkDraftPosted(d.ID, PostRecord{ReviewID: int64(i + 1), PostedAt: tm}); err != nil {
			t.Fatal(err)
		}
	}
	got, ok, err := db.LatestPostedDraft("o", "r", 7)
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if got.Posted.ReviewID != 2 {
		t.Fatalf("got %#v", got.Posted)
	}
	if _, ok, err := db.LatestPostedDraft("o", "r", 8); err != nil || ok {
		t.Fatalf("unexpected %v %v", ok, err)
	}
}
