package followup

import (
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestLegacyReceiptEvidence(t *testing.T) {
	for _, name := range []string{"plain", "marked", "no id", "duplicate", "ambiguous", "copied marker", "other bot", "saved id wins", "wrong root", "wrong publisher"} {
		t.Run(name, func(t *testing.T) {
			doc, s := fixture()
			doc.Drafts[0].Posted.ReplyIDs = nil
			p := &store.PostRecord{ReviewID: 33, PublishID: "abc", RecheckCommentIDs: map[string]int64{"f1": 11}, Rechecks: []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved, Note: "fixed"}}}
			doc.Drafts = append(doc.Drafts, store.Draft{ID: "resolution", Owner: "o", Repo: "r", Number: 7, HeadSHA: "aaaaaaa", Language: "en", Status: store.DraftPosted, Posted: p})
			c := gh.PullComment{ID: 99, InReplyToID: 11, AuthorID: 9, Body: sink.ResolvedReply("en", "f1", "aaaaaaa", "fixed")}
			verified := false
			switch name {
			case "plain":
				verified = true
			case "marked":
				c.Body += "\n\n" + sink.PublishMarker(p.PublishID)
				verified = true
			case "no id":
				c.ID = 0
			case "duplicate":
				s.Comments = append(s.Comments, c)
				verified = true
			case "ambiguous":
				other := c
				other.ID++
				s.Comments = append(s.Comments, other)
			case "copied marker":
				c.Body += "\n/margo recheck"
			case "other bot":
				c.AuthorID = 40
			case "saved id wins":
				p.ReplyIDs = map[int64]int64{90: 11}
			case "wrong root":
				p.RecheckCommentIDs["f1"] = 13
			case "wrong publisher":
				p.PublisherID = 40
			}
			s.Comments = append(s.Comments, c)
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
				t.Fatal(err)
			}
			idx := Build(loaded, s)
			if _, ok := idx.Lookup(c); ok || (len(idx.Skipped) == 0) != verified {
				t.Fatalf("receipt accepted or wrong diagnostic: %v %v", ok, idx.Skipped)
			}
			c.Body = "edited"
			if _, ok := idx.Lookup(c); c.ID > 0 && ok == verified {
				t.Fatalf("incorrect recovered ID %d", c.ID)
			}
			c.ID = 500
			c.AuthorID = 9
			if _, ok := idx.Lookup(c); !ok {
				t.Fatal("ordinary same-account reply blocked")
			}
		})
	}
}

func TestLegacyReceipt(t *testing.T) {
	doc, s := fixture()
	doc.Drafts[0].Posted.ReplyIDs = nil
	reply := gh.PullComment{ID: 99, InReplyToID: 11, AuthorID: 9, Body: sink.ResolvedReply("en", "f1", "aaaaaaa", "fixed")}
	s.Comments = append(s.Comments, reply)
	idx := Build(doc, s)
	if _, ok := idx.Lookup(reply); ok || len(idx.Skipped) == 0 {
		t.Fatalf("legacy receipt accepted or unexplained: %+v", idx.Skipped)
	}
}
