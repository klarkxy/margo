package followup

import (
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestBuildRecognizesRepliesOnPartReviewRootComments(t *testing.T) {
	fPart := finding.Finding{
		ID:        "f001",
		Kind:      finding.KindBug,
		Severity:  finding.SeverityError,
		Path:      "a.go",
		StartLine: 10,
		EndLine:   10,
		Title:     "Part review finding",
		Inline:    true,
	}
	fPrimary := finding.Finding{
		ID:        "f051",
		Kind:      finding.KindBug,
		Severity:  finding.SeverityError,
		Path:      "b.go",
		StartLine: 20,
		EndLine:   20,
		Title:     "Primary review finding",
		Inline:    true,
	}
	draft := store.Draft{
		ID:       "r-7-aaaaaaa-1",
		Owner:    "o",
		Repo:     "r",
		Number:   7,
		HeadSHA:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Status:   store.DraftPosted,
		Findings: []finding.Finding{fPart, fPrimary},
		Posted: &store.PostRecord{
			ReviewID:       101,
			ReviewIDs:      []int64{100, 101},
			PublisherID:    77,
			RootCommentIDs: map[string]int64{"f001": 1001, "f051": 1002},
		},
	}
	doc := state.PRDoc{
		Key:    state.NewPRKey("o", "r", 7),
		Drafts: []store.Draft{draft},
		Findings: []state.FindingEntry{
			{PRFinding: store.PRFinding{Repo: "o/r", Number: 7, Finding: fPart, Status: store.PRFindingOpen, CommentID: 1001, PostedDraftID: draft.ID}},
			{PRFinding: store.PRFinding{Repo: "o/r", Number: 7, Finding: fPrimary, Status: store.PRFindingOpen, CommentID: 1002, PostedDraftID: draft.ID}},
		},
	}
	snap := Snapshot{
		PR:        gh.PR{Number: 7, State: "open", BaseRepo: "o/r"},
		Monitored: true,
		ViewerID:  77,
		Comments: []gh.PullComment{
			{ID: 1001, ReviewID: 100, AuthorID: 77, Body: "<!-- margo {\"id\":\"f001\",\"kind\":\"bug\"} -->\nbody"},
			{ID: 1002, ReviewID: 101, AuthorID: 77, Body: "<!-- margo {\"id\":\"f051\",\"kind\":\"bug\"} -->\nbody"},
			{ID: 2001, InReplyToID: 1001, AuthorID: 99, Body: "/margo recheck\nfixed"},
		},
	}

	idx := Build(doc, snap)
	thread, ok := idx.Lookup(snap.Comments[2])
	if !ok {
		t.Fatalf("reply to part-review root comment was dropped: skipped=%v", idx.Skipped)
	}
	if thread.ReviewID != 100 || thread.RootID != 1001 || thread.Finding.ID != "f001" {
		t.Fatalf("unexpected thread: %#v", thread)
	}
}
