package followup

import (
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"testing"
)

const marker = `<!-- margo {"id":"f1","kind":"bug"} -->`

func fixture() (state.PRDoc, Snapshot) {
	f := finding.Finding{ID: "f1", Title: "original", Inline: true, Path: "a.go", StartLine: 1, EndLine: 1, Severity: finding.SeverityError, Kind: finding.KindBug}
	d := store.Draft{ID: "local", Owner: "o", Repo: "r", Number: 7, Status: store.DraftPosted, Findings: []finding.Finding{f}, Posted: &store.PostRecord{ReviewID: 22, PublisherID: 9, RootCommentIDs: map[string]int64{"f1": 11}, ReplyIDs: map[int64]int64{12: 11}}}
	row := store.PRFinding{Repo: "o/r", Number: 7, PostedDraftID: d.ID, Finding: f, CommentID: 11, Status: store.PRFindingUnclear}
	doc := state.PRDoc{Key: state.NewPRKey("o", "r", 7), Repo: "o/r", Number: 7, Tracked: true, Drafts: []store.Draft{d}, Findings: []state.FindingEntry{{PRFinding: row}}}
	s := Snapshot{PR: gh.PR{BaseRepo: "O/R", Number: 7, State: "open"}, Monitored: true, ViewerID: 9, ClosedThreads: map[int64]bool{11: true}, Comments: []gh.PullComment{
		{ID: 11, ReviewID: 22, AuthorID: 9, Body: marker},
		{ID: 13, ReviewID: 23, AuthorID: 9, Body: marker},
		{ID: 14, ReviewID: 24, AuthorID: 10, Body: marker},
		{ID: 15, ReviewID: 25, AuthorID: 9},
		{ID: 16, ReviewID: 22, AuthorID: 9, Body: marker, InReplyToID: 11},
	}}
	return doc, s
}

func TestOwnershipRestart(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		doc, s := fixture()
		if legacy {
			doc.Drafts[0].Posted = &store.PostRecord{ReviewID: 22}
			doc.Findings[0].CommentID = 0
		}
		dir := t.TempDir()
		db, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SavePR(doc); err != nil {
			t.Fatal(err)
		}
		db, err = state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		loaded, ok, err := db.LoadPR(doc.Key)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		idx := Build(loaded, s)
		reply := gh.PullComment{ID: 17, AuthorID: 9, Body: marker, InReplyToID: 11}
		thread, ok := idx.Lookup(reply)
		if !ok || thread.Finding.Title != "original" || thread.DraftID != "local" || thread.ReviewID != 22 || thread.PublisherID != 9 || !thread.DiscussionClosed || thread.TechnicalStatus != store.PRFindingUnclear {
			t.Fatalf("legacy=%v thread=%+v skips=%v", legacy, thread, idx.Skipped)
		}
		for _, id := range []int64{0, 13, 14, 15, 16} {
			reply.InReplyToID = id
			if _, ok := idx.Lookup(reply); ok {
				t.Fatalf("foreign root %d", id)
			}
		}
		reply.InReplyToID = 11
		if !legacy {
			reply.ID = 12
			if _, ok := idx.Lookup(reply); ok {
				t.Fatal("self receipt")
			}
		}
	}
}

func TestOwnershipStops(t *testing.T) {
	for _, name := range []string{"account", "identity missing", "monitor", "closed", "repo", "number", "deleted", "summary", "local ignore", "dismissed", "resolved", "rebutted", "wrong review", "wrong draft", "ambiguous legacy", "no ID", "unpublished", "dropped", "other instance"} {
		t.Run(name, func(t *testing.T) {
			doc, s := fixture()
			row := &doc.Findings[0]
			d := &doc.Drafts[0]
			switch name {
			case "account":
				s.ViewerID = 10
			case "identity missing":
				s.Comments[0].AuthorID = 0
			case "monitor":
				s.Monitored = false
			case "closed":
				s.PR.State = "closed"
			case "repo":
				s.PR.BaseRepo = "x/r"
			case "number":
				s.PR.Number++
			case "deleted":
				s.Comments = s.Comments[1:]
			case "summary":
				d.Findings[0].Inline = false
			case "local ignore":
				s.Ignored = map[string]bool{"f1": true}
			case "dismissed":
				row.Status = store.PRFindingDismissed
			case "resolved":
				row.Status = store.PRFindingResolved
			case "rebutted":
				row.Status = store.PRFindingRebutted
			case "wrong review":
				s.Comments[0].ReviewID++
			case "wrong draft":
				row.PostedDraftID = "elsewhere"
			case "ambiguous legacy":
				d.Posted = &store.PostRecord{ReviewID: 22}
				row.CommentID = 0
				s.Comments[1].ReviewID = 22
			case "no ID":
				row.CommentID = 0
				d.Posted.RootCommentIDs = nil
				s.Comments[0].ID = 0
			case "unpublished":
				d.Posted = nil
			case "dropped":
				d.Posted.Dropped = []string{"f1"}
			case "other instance":
				doc.Drafts = nil
			}
			idx := Build(doc, s)
			if idx.Skipped["f1"] == "" {
				t.Fatal("missing diagnostic")
			}
			for _, id := range []int64{11, 13, 14, 15, 16} {
				if _, ok := idx.Lookup(gh.PullComment{ID: 17, InReplyToID: id}); ok {
					t.Fatalf("accepted %d", id)
				}
			}
		})
	}
}
