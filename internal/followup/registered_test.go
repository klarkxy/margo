package followup

import (
	"fmt"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func registeredBook(t *testing.T, docs ...state.PRDoc) *state.Book {
	t.Helper()
	db, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		if err := db.SavePR(doc); err != nil {
			t.Fatal(err)
		}
	}
	book, err := state.OpenBook(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	return book
}

func TestStandaloneReplyReceipt(t *testing.T) {
	doc, snapshot := fixture()
	doc.Drafts = append(doc.Drafts, store.Draft{
		ID: "reply-11-13", Owner: "o", Repo: "r", Number: 7, Status: store.DraftPosted,
		Reply:  &store.ReplyDraft{RootID: 11, RequestID: 13, OriginID: "local", FindingID: "f1"},
		Posted: &store.PostRecord{PublisherID: 9, ReplyIDs: map[int64]int64{99: 11}},
	})
	book := registeredBook(t, doc)
	registered := Registered(book, 9, func(state.PRKey) bool { return true })["o/r"]
	for _, idx := range []Index{registered, Build(book.PublishedPR(doc.Key), snapshot)} {
		reply := gh.PullComment{ID: 99, InReplyToID: 11, AuthorID: 9, Body: "/margo recheck"}
		if _, ok := idx.Lookup(reply); ok {
			t.Fatal("edited standalone reply triggered a recheck")
		}
		reply.ID = 17
		if _, ok := idx.Lookup(reply); !ok {
			t.Fatal("unrelated reply suppressed")
		}
	}
}

func TestRegisteredEvidence(t *testing.T) {
	doc, _ := fixture()
	doc.Findings[0].CommentID = 0
	doc.Findings[0].Finding.Title = "later edit"
	doc.Drafts = append(doc.Drafts, store.Draft{ID: "later", Owner: "O", Repo: "R", Number: 7, Status: store.DraftPosted, Posted: &store.PostRecord{ReviewID: 23, ReplyIDs: map[int64]int64{15: 11}}})
	book := registeredBook(t, doc)
	active := func(k state.PRKey) bool { return k == doc.Key }
	idx := Registered(book, 9, active)["o/r"]
	thread, ok := idx.Lookup(gh.PullComment{ID: 17, InReplyToID: 11})
	if !ok || thread.PR != doc.Key || thread.Finding.Title != "original" || thread.DraftID != "local" || thread.TechnicalStatus != store.PRFindingUnclear || thread.ReviewID != 22 || thread.PublisherID != 9 {
		t.Fatalf("unexpected thread %+v", thread)
	}
	for _, id := range []int64{12, 15} {
		if _, ok := idx.Lookup(gh.PullComment{ID: id, InReplyToID: 11}); ok {
			t.Fatalf("accepted receipt %d", id)
		}
	}
	if len(Registered(book, 9, func(state.PRKey) bool { return false })) != 0 || len(Registered(book, 0, active)) != 0 || len(Registered(book, 10, active)) != 0 {
		t.Fatal("registered inactive PR or wrong viewer")
	}
}

func TestRegisteredExclusions(t *testing.T) {
	for _, name := range []string{"legacy", "missing root", "conflict", "dropped", "dismissed", "resolved", "folded", "wrong draft", "missing review"} {
		t.Run(name, func(t *testing.T) {
			doc, _ := fixture()
			d, row := &doc.Drafts[0], &doc.Findings[0]
			switch name {
			case "legacy":
				d.Posted.PublisherID = 0
			case "missing root":
				d.Posted.RootCommentIDs = nil
			case "conflict":
				row.CommentID = 99
			case "dropped":
				d.Posted.Dropped = []string{"f1"}
			case "dismissed":
				row.Status = store.PRFindingDismissed
			case "resolved":
				row.Status = store.PRFindingResolved
			case "folded":
				d.Findings[0].Inline = false
			case "wrong draft":
				row.PostedDraftID = "other"
			case "missing review":
				d.Posted.ReviewID = 0
			}
			if len(Registered(registeredBook(t, doc), 9, func(state.PRKey) bool { return true })) != 0 {
				t.Fatal("unexpected registered repository")
			}
		})
	}
}

func TestRegisteredHundredPRs(t *testing.T) {
	var docs []state.PRDoc
	for n := 1; n <= 100; n++ {
		doc, _ := fixture()
		doc.Key, doc.Number = state.NewPRKey("O", "R", n), n
		d, row := &doc.Drafts[0], &doc.Findings[0]
		d.ID, d.Number = fmt.Sprintf("draft-%d", n), n
		d.Posted.ReviewID, d.Posted.ReplyIDs = int64(n), nil
		row.Number, row.PostedDraftID, row.Status = n, d.ID, store.PRFindingOpen
		row.CommentID = int64(1000 + n)
		d.Posted.RootCommentIDs["f1"] = row.CommentID
		docs = append(docs, doc)
	}
	idx := Registered(registeredBook(t, docs...), 9, func(state.PRKey) bool { return true })["o/r"]
	for i := 0; i < 200; i++ {
		n := i%100 + 1
		thread, ok := idx.Lookup(gh.PullComment{ID: int64(2000 + i), InReplyToID: int64(1000 + n)})
		if !ok || thread.PR.Number != n || thread.TechnicalStatus != store.PRFindingOpen {
			t.Fatalf("reply %d expected PR %d, got %+v", i, n, thread)
		}
	}
}
