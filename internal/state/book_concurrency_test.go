package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func seedHeavyPR(tb testing.TB, book *Book, key PRKey, numDrafts, numFindings int) {
	tb.Helper()
	baseTime := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	findingsPerDraft := max(1, numFindings/max(1, numDrafts))
	for i := range numDrafts {
		fs := make([]finding.Finding, findingsPerDraft)
		for j := range findingsPerDraft {
			idx := i*findingsPerDraft + j
			fs[j] = finding.Finding{
				ID:        fmt.Sprintf("f-%04d", idx),
				Kind:      finding.KindBug,
				Severity:  finding.SeverityError,
				Path:      fmt.Sprintf("pkg/file%d.go", idx%20),
				StartLine: 10 + j,
				EndLine:   12 + j,
				Title:     fmt.Sprintf("Finding %d title", idx),
				Scenario:  "Detailed scenario description for benchmark fixture",
				Evidence: []finding.Ref{
					{Path: fmt.Sprintf("pkg/file%d.go", idx%20), StartLine: 10 + j, EndLine: 12 + j, Note: "evidence"},
				},
				Status: "open",
				Inline: true,
			}
		}
		d := store.Draft{
			Owner:     key.Owner,
			Repo:      key.Repo,
			Number:    key.Number,
			Title:     fmt.Sprintf("Draft %d", i),
			HeadSHA:   fmt.Sprintf("%040x", i+1),
			CreatedAt: baseTime.Add(time.Duration(i) * time.Minute),
			Findings:  fs,
			Warnings:  []string{"warn-1"},
			RetryDrops: []string{
				"drop-1",
			},
		}
		if err := book.SaveDraft(&d); err != nil {
			tb.Fatal(err)
		}
	}
	entries := make([]store.PRFinding, numFindings)
	for i := range numFindings {
		entries[i] = store.PRFinding{
			Repo:   key.FullName(),
			Number: key.Number,
			Finding: finding.Finding{
				ID:        fmt.Sprintf("f-%04d", i),
				Kind:      finding.KindBug,
				Severity:  finding.SeverityError,
				Path:      fmt.Sprintf("pkg/file%d.go", i%20),
				StartLine: 10 + i%50,
				EndLine:   12 + i%50,
				Title:     fmt.Sprintf("Finding %d title", i),
				Scenario:  "Detailed scenario description for benchmark fixture",
				Evidence: []finding.Ref{
					{Path: fmt.Sprintf("pkg/file%d.go", i%20), StartLine: 10, EndLine: 12, Note: "evidence"},
				},
				Status: "open",
				Inline: true,
			},
			Status:          store.PRFindingOpen,
			LastCheckedHead: fmt.Sprintf("%040x", 1),
		}
	}
	if err := book.UpsertPRFindings(entries); err != nil {
		tb.Fatal(err)
	}
}

func TestBookReadsUnblockedDuringSavePR(t *testing.T) {
	book := openTestBook(t)
	key := NewPRKey("o", "r", 7)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	initialReq := Request{
		ID:          "req-1",
		Head:        d.HeadSHA,
		RequestedAt: time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC),
		Via:         "manual",
	}
	if err := book.SetRequest(key, initialReq); err != nil {
		t.Fatal(err)
	}

	// Pause Store.SavePR deterministically via the store test hook while it holds store.mu.
	enteredSavePR := make(chan struct{})
	releaseSavePR := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSavePR) }) }
	book.store.onSavePR = func() {
		close(enteredSavePR)
		<-releaseSavePR
	}

	nextReq := Request{
		ID:          "req-2",
		Head:        strings.Repeat("b", 40),
		RequestedAt: time.Date(2026, 3, 1, 2, 0, 0, 0, time.UTC),
		Via:         "manual",
	}
	writerDone := make(chan struct{})
	var writeErr error
	defer func() {
		release()
		<-writerDone
		book.store.onSavePR = nil
	}()
	go func() {
		defer close(writerDone)
		writeErr = book.SetRequest(key, nextReq)
	}()

	select {
	case <-enteredSavePR:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SetRequest to enter Store.SavePR")
	}

	// Facts and Request must complete without blocking while SavePR is paused.
	readDone := make(chan struct{})
	var gotReq *Request
	var gotHeads map[string]bool
	go func() {
		defer close(readDone)
		_, _, gotHeads = book.Facts(key)
		gotReq = book.Request(key)
	}()

	select {
	case <-readDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Book.Facts / Book.Request blocked while Store.SavePR was in flight")
	}

	if gotReq == nil || gotReq.ID != initialReq.ID {
		t.Fatalf("expected committed request %q during in-flight SavePR, got %+v", initialReq.ID, gotReq)
	}
	if !gotHeads[strings.ToLower(d.HeadSHA)] {
		t.Fatalf("expected committed head %q in Facts during in-flight SavePR, got %+v", d.HeadSHA, gotHeads)
	}

	// Allow SavePR to complete and verify the new request becomes visible.
	release()
	<-writerDone
	book.store.onSavePR = nil
	if writeErr != nil {
		t.Fatalf("SetRequest failed: %v", writeErr)
	}
	after := book.Request(key)
	if after == nil || after.ID != nextReq.ID {
		t.Fatalf("expected updated request %q after SavePR, got %+v", nextReq.ID, after)
	}
}

func TestBookFailedSaveLeavesStateUnchanged(t *testing.T) {
	book := openTestBook(t)
	key := NewPRKey("o", "r", 7)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	origReq := Request{ID: "req-1", Head: d.HeadSHA, RequestedAt: time.Now().UTC(), Via: "manual"}
	if err := book.SetRequest(key, origReq); err != nil {
		t.Fatal(err)
	}
	origVersion := book.DraftsVersion()
	origSummaries, err := book.ListDraftSummaries(0, 0, "")
	if err != nil {
		t.Fatal(err)
	}

	// Sabotage the prs directory so Store.SavePR fails on disk write.
	prsPath := filepath.Join(book.store.dir, "prs")
	if err := os.RemoveAll(prsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prsPath, []byte("not-a-directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := book.SetRequest(key, Request{ID: "req-fail", Head: strings.Repeat("c", 40), RequestedAt: time.Now().UTC(), Via: "manual"}); err == nil {
		t.Fatal("expected SetRequest to fail when prs path is a file")
	}
	newDraft := bookTestDraft()
	newDraft.ID = "should-not-exist"
	if err := book.SaveDraft(&newDraft); err == nil {
		t.Fatal("expected SaveDraft to fail when prs path is a file")
	}

	if got := book.DraftsVersion(); got != origVersion {
		t.Fatalf("version changed after failed writes: got %q, want %q", got, origVersion)
	}
	if got := book.Request(key); got == nil || got.ID != origReq.ID {
		t.Fatalf("request changed after failed write: %+v", got)
	}
	if _, err := book.LoadDraft("should-not-exist"); !errors.Is(err, store.ErrDraftNotFound) {
		t.Fatalf("failed draft became visible in ids: %v", err)
	}
	afterSummaries, err := book.ListDraftSummaries(0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(afterSummaries) != len(origSummaries) {
		t.Fatalf("draft index changed after failed writes: got %d, want %d", len(afterSummaries), len(origSummaries))
	}
}

func TestBookMutationIsolation(t *testing.T) {
	book := openTestBook(t)
	key := NewPRKey("o", "r", 7)

	// 1. SaveDraft caller input mutation isolation.
	d := store.Draft{
		ID:            "d-iso-1",
		Owner:         "o",
		Repo:          "r",
		Number:        7,
		Title:         "initial",
		HeadSHA:       strings.Repeat("a", 40),
		CreatedAt:     time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		ReplyDraftIDs: []string{"r-1"},
		ReplyRequests: map[string]int64{"f1": 10},
		Assessment:    &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "ok"},
		Findings: []finding.Finding{
			{
				ID:       "f1",
				Kind:     finding.KindBug,
				Severity: finding.SeverityError,
				Path:     "a.go",
				Title:    "orig-title",
				Evidence: []finding.Ref{{Path: "a.go", StartLine: 1, EndLine: 2, Note: "orig-note"}},
			},
		},
		Excluded:             []store.DraftExcluded{{Path: "x.go", Reason: diff.ExclusionAgentFailed}},
		IncompleteDirections: []string{"dir-1"},
		Coverage: &store.CoverageSummary{
			Status:               store.CoveragePartial,
			UnreviewedFiles:      []string{"u.go"},
			SkipReasons:          map[string]string{"s.go": "large"},
			IncompleteDirections: []string{"dir-1"},
			Failures:             []store.CoverageFailure{{Path: "f.go", Classification: store.FailureTimeout}},
			RunFailure:           &store.RunFailure{Classification: store.FailureTimeout, Reason: "orig"},
		},
		Warnings:        []string{"w1"},
		RetryDrops:      []string{"drop1"},
		Rechecks:        []finding.Recheck{{ID: "f1", Status: finding.RecheckOpen}},
		PendingRechecks: []string{},
	}
	finishEv := AttemptEvent{
		Ev:      EvFinished,
		ID:      "000000000000000000001",
		At:      time.Date(2026, 3, 1, 0, 1, 0, 0, time.UTC),
		Outcome: OutcomeSucceeded,
		Params:  &ReviewParams{Model: "m1"},
		Stages:  map[string]int64{"review": 100},
		Usage:   &Usage{Output: 50},
		Perf:    &Perf{ToolCalls: 3},
		Legacy:  &Legacy{PublishWarnings: []string{"lw1"}},
		Publish: &Publication{Status: "deferred", Warnings: []string{"pw1"}},
	}
	if err := book.SaveDraftWithAttemptFinish(&d, finishEv); err != nil {
		t.Fatal(err)
	}
	// Mutate caller's inputs after SaveDraftWithAttemptFinish.
	d.Findings[0].Title = "mutated"
	d.Findings[0].Evidence[0].Note = "mutated"
	d.ReplyDraftIDs[0] = "mutated"
	d.ReplyRequests["f1"] = 999
	d.Assessment.Summary = "mutated"
	d.Excluded[0].Path = "mutated"
	d.IncompleteDirections[0] = "mutated"
	d.Coverage.UnreviewedFiles[0] = "mutated"
	d.Coverage.SkipReasons["s.go"] = "mutated"
	d.Coverage.Failures[0].Path = "mutated"
	d.Coverage.RunFailure.Reason = "mutated"
	d.Warnings[0] = "mutated"
	d.RetryDrops[0] = "mutated"
	d.Rechecks[0].Status = "mutated"
	finishEv.Params.Model = "mutated"
	finishEv.Stages["review"] = 999
	finishEv.Usage.Output = 999
	finishEv.Perf.ToolCalls = 999
	finishEv.Legacy.PublishWarnings[0] = "mutated"

	// 2. LoadDraft returned value mutation isolation.
	loaded, err := book.LoadDraft("d-iso-1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Findings[0].Title != "orig-title" || loaded.Findings[0].Evidence[0].Note != "orig-note" ||
		loaded.ReplyDraftIDs[0] != "r-1" || loaded.ReplyRequests["f1"] != 10 ||
		loaded.Assessment.Summary != "ok" || loaded.Coverage.RunFailure.Reason != "orig" ||
		loaded.Warnings[0] != "w1" || loaded.RetryDrops[0] != "drop1" {
		t.Fatalf("caller SaveDraft mutation leaked into Book: %+v", loaded)
	}
	loaded.Findings[0].Evidence[0].Note = "mutated-load"
	loaded.Warnings[0] = "mutated-load"
	loaded.Coverage.SkipReasons["s.go"] = "mutated-load"
	reloaded, err := book.LoadDraft("d-iso-1")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Findings[0].Evidence[0].Note != "orig-note" || reloaded.Warnings[0] != "w1" || reloaded.Coverage.SkipReasons["s.go"] != "large" {
		t.Fatalf("LoadDraft returned value mutation leaked into Book: %+v", reloaded)
	}

	// PendingAttemptFinishes returned value mutation isolation.
	finishes := book.PendingAttemptFinishes()
	if len(finishes) != 1 || finishes[0].Params.Model != "m1" || finishes[0].Stages["review"] != 100 || finishes[0].Legacy.PublishWarnings[0] != "lw1" {
		t.Fatalf("caller AttemptEvent mutation leaked: %+v", finishes)
	}
	finishes[0].Params.Model = "mutated-ret"
	finishes[0].Stages["review"] = 777
	finishes[0].Legacy.PublishWarnings[0] = "mutated-ret"
	finishes2 := book.PendingAttemptFinishes()
	if finishes2[0].Params.Model != "m1" || finishes2[0].Stages["review"] != 100 || finishes2[0].Legacy.PublishWarnings[0] != "lw1" {
		t.Fatalf("PendingAttemptFinishes return mutation leaked: %+v", finishes2)
	}

	// 3. BeginPublish input and return mutation isolation.
	_, tok, err := book.ClaimDraft("d-iso-1")
	if err != nil {
		t.Fatal(err)
	}
	intentIn := store.PublishIntent{
		Dropped:              []string{"drop-a"},
		Rechecks:             []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved}},
		RecheckCommentIDs:    map[string]int64{"f1": 11},
		ResolutionCommentIDs: map[string]int64{"f1": 22},
	}
	intentRet, err := book.BeginPublish("d-iso-1", tok, intentIn)
	if err != nil {
		t.Fatal(err)
	}
	intentIn.Dropped[0] = "mutated-in"
	intentIn.Rechecks[0].Status = "mutated-in"
	intentIn.RecheckCommentIDs["f1"] = 999
	intentIn.ResolutionCommentIDs["f1"] = 999
	intentRet.Dropped[0] = "mutated-ret"
	intentRet.Rechecks[0].Status = "mutated-ret"
	intentRet.RecheckCommentIDs["f1"] = 888
	intentRet.ResolutionCommentIDs["f1"] = 888

	afterBegin, err := book.LoadDraft("d-iso-1")
	if err != nil {
		t.Fatal(err)
	}
	if afterBegin.PublishIntent == nil ||
		afterBegin.PublishIntent.Dropped[0] != "drop-a" ||
		afterBegin.PublishIntent.Rechecks[0].Status != finding.RecheckResolved ||
		afterBegin.PublishIntent.RecheckCommentIDs["f1"] != 11 ||
		afterBegin.PublishIntent.ResolutionCommentIDs["f1"] != 22 {
		t.Fatalf("BeginPublish mutation leaked into Book: %+v", afterBegin.PublishIntent)
	}

	// 4. FinishPublish + PRFindings + PublishedPR mutation isolation.
	postRec := store.PostRecord{
		PublishID:         intentRet.ID,
		ReviewID:          101,
		PostedAt:          time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC),
		ReplyIDs:          map[int64]int64{1: 2},
		RootCommentIDs:    map[string]int64{"f1": 33},
		ReviewIDs:         []int64{101},
		Quarantined:       []string{"q1"},
		Dropped:           []string{"drop-a"},
		Rechecks:          []finding.Recheck{{ID: "f1", Status: finding.RecheckOpen}},
		RecheckCommentIDs: map[string]int64{"f1": 44},
	}
	entries := []store.PRFinding{
		{
			Repo:   "o/r",
			Number: 7,
			Finding: finding.Finding{
				ID:       "f1",
				Kind:     finding.KindBug,
				Severity: finding.SeverityError,
				Path:     "a.go",
				Title:    "orig-title",
				Evidence: []finding.Ref{{Path: "a.go", StartLine: 1, EndLine: 2, Note: "orig-finding-ev"}},
			},
			Status:        store.PRFindingOpen,
			CommentID:     33,
			PostedDraftID: "d-iso-1",
		},
	}
	if err := book.FinishPublish("d-iso-1", tok, postRec, entries, false); err != nil {
		t.Fatal(err)
	}
	postRec.ReplyIDs[1] = 999
	postRec.RootCommentIDs["f1"] = 999
	postRec.ReviewIDs[0] = 999
	postRec.Quarantined[0] = "mutated"
	postRec.Dropped[0] = "mutated"
	postRec.Rechecks[0].Status = "mutated"
	postRec.RecheckCommentIDs["f1"] = 999
	entries[0].Finding.Evidence[0].Note = "mutated-entry"

	afterFinish, err := book.LoadDraft("d-iso-1")
	if err != nil {
		t.Fatal(err)
	}
	if afterFinish.Posted.ReplyIDs[1] != 2 || afterFinish.Posted.RootCommentIDs["f1"] != 33 ||
		afterFinish.Posted.ReviewIDs[0] != 101 || afterFinish.Posted.Quarantined[0] != "q1" ||
		afterFinish.Posted.Dropped[0] != "drop-a" || afterFinish.Posted.Rechecks[0].Status != finding.RecheckOpen ||
		afterFinish.Posted.RecheckCommentIDs["f1"] != 44 {
		t.Fatalf("FinishPublish PostRecord mutation leaked: %+v", afterFinish.Posted)
	}

	gotFindings, err := book.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotFindings) != 1 || gotFindings[0].Finding.Evidence[0].Note != "orig-finding-ev" {
		t.Fatalf("FinishPublish PRFinding mutation leaked: %+v", gotFindings)
	}
	gotFindings[0].Finding.Evidence[0].Note = "mutated-prfindings"
	gotFindings[0].Status = "mutated"
	gotFindings2, err := book.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if gotFindings2[0].Finding.Evidence[0].Note != "orig-finding-ev" || gotFindings2[0].Status != store.PRFindingOpen {
		t.Fatalf("PRFindings return mutation leaked: %+v", gotFindings2)
	}

	pub := book.PublishedPR(key)
	if len(pub.Findings) != 1 || len(pub.Drafts) != 1 {
		t.Fatalf("unexpected PublishedPR: %+v", pub)
	}
	pub.Findings[0].Finding.Evidence[0].Note = "mutated-pub"
	pub.Drafts[0].Findings[0].Title = "mutated-pub"
	pub.Drafts[0].Posted.RootCommentIDs["f1"] = 555
	pub2 := book.PublishedPR(key)
	if pub2.Findings[0].Finding.Evidence[0].Note != "orig-finding-ev" ||
		pub2.Drafts[0].Findings[0].Title != "orig-title" ||
		pub2.Drafts[0].Posted.RootCommentIDs["f1"] != 33 {
		t.Fatalf("PublishedPR return mutation leaked: %+v", pub2)
	}

	// 5. MarkDraftPosted caller input mutation isolation.
	d2 := bookTestDraft()
	d2.ID = "d-iso-2"
	if err := book.SaveDraft(&d2); err != nil {
		t.Fatal(err)
	}
	markRec := store.PostRecord{
		ReviewID:          202,
		PostedAt:          time.Date(2026, 3, 1, 2, 0, 0, 0, time.UTC),
		ReplyIDs:          map[int64]int64{5: 6},
		RootCommentIDs:    map[string]int64{"f1": 77},
		ReviewIDs:         []int64{202},
		Quarantined:       []string{"q2"},
		Dropped:           []string{"drop-b"},
		Rechecks:          []finding.Recheck{{ID: "f1", Status: finding.RecheckUnclear}},
		RecheckCommentIDs: map[string]int64{"f1": 88},
	}
	if err := book.MarkDraftPosted("d-iso-2", markRec); err != nil {
		t.Fatal(err)
	}
	markRec.ReplyIDs[5] = 999
	markRec.RootCommentIDs["f1"] = 999
	markRec.ReviewIDs[0] = 999
	markRec.Quarantined[0] = "mutated"
	markRec.Dropped[0] = "mutated"
	markRec.Rechecks[0].Status = "mutated"
	markRec.RecheckCommentIDs["f1"] = 999

	afterMark, err := book.LoadDraft("d-iso-2")
	if err != nil {
		t.Fatal(err)
	}
	if afterMark.Posted.ReplyIDs[5] != 6 || afterMark.Posted.RootCommentIDs["f1"] != 77 ||
		afterMark.Posted.ReviewIDs[0] != 202 || afterMark.Posted.Quarantined[0] != "q2" ||
		afterMark.Posted.Dropped[0] != "drop-b" || afterMark.Posted.Rechecks[0].Status != finding.RecheckUnclear ||
		afterMark.Posted.RecheckCommentIDs["f1"] != 88 {
		t.Fatalf("MarkDraftPosted PostRecord mutation leaked: %+v", afterMark.Posted)
	}
}

func TestBookFindingTransientFieldsCleared(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	book, err := OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := NewPRKey("o", "r", 7)

	// Produce a merged finding via Dedupe so its unexported mergedCodes field is populated.
	merged := finding.Dedupe([]finding.Finding{
		{
			ID:           "f-a",
			Kind:         finding.KindBug,
			Severity:     finding.SeverityError,
			Path:         "a.go",
			StartLine:    10,
			EndLine:      14,
			ExistingCode: "cfg := load()",
			Title:        "Load fails on nil",
			Status:       "open",
		},
		{
			ID:           "f-b",
			Kind:         finding.KindBug,
			Severity:     finding.SeverityWarning,
			Path:         "a.go",
			StartLine:    12,
			EndLine:      12,
			ExistingCode: "use(cfg.Field)",
			Title:        "Secondary deref",
			Status:       "open",
		},
	})
	if len(merged) != 1 {
		t.Fatalf("expected 1 merged finding, got %d", len(merged))
	}

	if err := book.UpsertPRFindings([]store.PRFinding{{
		Repo:    key.FullName(),
		Number:  key.Number,
		Finding: merged[0],
		Status:  store.PRFindingOpen,
	}}); err != nil {
		t.Fatal(err)
	}

	inMemEntries, err := book.PRFindings(key.FullName(), key.Number)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	diskEntries, err := reopened.PRFindings(key.FullName(), key.Number)
	if err != nil {
		t.Fatal(err)
	}

	candidate := []finding.Finding{{
		ID:           "f-new",
		Kind:         finding.KindBug,
		Severity:     finding.SeverityError,
		Path:         "a.go",
		StartLine:    13,
		EndLine:      13,
		ExistingCode: "use(cfg.Field)",
		Title:        "Unrelated title on merged snippet",
	}}
	inMemKept := finding.FilterKnownWithDiff(candidate, []finding.Finding{inMemEntries[0].Finding}, nil)
	diskKept := finding.FilterKnownWithDiff(candidate, []finding.Finding{diskEntries[0].Finding}, nil)
	if len(inMemKept) != len(diskKept) || len(inMemKept) != 1 {
		t.Fatalf("in-memory FilterKnownWithDiff (%d) diverged from reopened disk state (%d)", len(inMemKept), len(diskKept))
	}
}

func TestBookDraftPostingClearedOnSave(t *testing.T) {
	book := openTestBook(t)
	key := NewPRKey("o", "r", 7)
	d := bookTestDraft()
	d.ID = "d-posting"
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}

	// Claim the draft so LoadDraft returns Posting: true, then save it back.
	_, tok, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := book.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !claimed.Posting {
		t.Fatal("expected claimed draft to report Posting=true")
	}
	if err := book.SaveDraft(&claimed); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(d.ID, store.PostRecord{
		ReviewID: 42,
		PostedAt: time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	if err := book.UpsertPRFindings([]store.PRFinding{{
		Repo:          key.FullName(),
		Number:        key.Number,
		Finding:       d.Findings[0],
		Status:        store.PRFindingOpen,
		PostedDraftID: d.ID,
	}}); err != nil {
		t.Fatal(err)
	}
	_ = book.ReleaseDraft(d.ID, tok)

	loaded, err := book.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Posting {
		t.Fatal("LoadDraft returned Posting=true after claim release")
	}
	latest, ok, err := book.LatestPostedDraft(key.Owner, key.Repo, key.Number)
	if err != nil || !ok {
		t.Fatalf("LatestPostedDraft failed: ok=%v err=%v", ok, err)
	}
	if latest.Posting {
		t.Fatal("LatestPostedDraft returned stale Posting=true after claim release")
	}
	pub := book.PublishedPR(key)
	if len(pub.Drafts) != 1 || pub.Drafts[0].Posting {
		t.Fatalf("PublishedPR returned stale Posting=true: %+v", pub.Drafts)
	}
}

func TestBookFactsLatencyUnderConcurrentSetRequest(t *testing.T) {
	book := openTestBook(t)
	key := NewPRKey("o", "r", 7)
	seedHeavyPR(t, book, key, 15, 150)

	var stop atomic.Bool
	var writes atomic.Int64
	firstWrite := make(chan struct{})
	writerDone := make(chan struct{})
	var writeErr error
	go func() {
		defer close(writerDone)
		var firstOnce sync.Once
		for i := 0; !stop.Load(); i++ {
			req := Request{
				ID:          fmt.Sprintf("req-%d", i),
				Head:        fmt.Sprintf("%040x", i+1),
				RequestedAt: time.Now().UTC(),
				Via:         "manual",
			}
			if err := book.SetRequest(key, req); err != nil {
				writeErr = err
				return
			}
			writes.Add(1)
			firstOnce.Do(func() { close(firstWrite) })
		}
	}()
	defer func() {
		stop.Store(true)
		<-writerDone
	}()

	// Wait for at least one write to complete so readers overlap with disk I/O.
	select {
	case <-firstWrite:
	case <-writerDone:
		t.Fatalf("SetRequest writer exited before first write: %v", writeErr)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for first SetRequest write")
	}

	const samples = 500
	latencies := make([]time.Duration, samples)
	for i := range samples {
		start := time.Now()
		_, _, heads := book.Facts(key)
		latencies[i] = time.Since(start)
		if len(heads) == 0 {
			t.Fatal("expected non-empty reviewedHeads from Facts")
		}
	}

	stop.Store(true)
	<-writerDone
	if writeErr != nil {
		t.Fatalf("SetRequest failed: %v", writeErr)
	}

	slices.Sort(latencies)
	p50 := latencies[samples/2]
	p99 := latencies[(samples*99)/100]
	t.Logf("Book.Facts under %d concurrent SetRequest writes: p50=%v p99=%v max=%v", writes.Load(), p50, p99, latencies[samples-1])

	if p50 > 5*time.Millisecond {
		t.Fatalf("Book.Facts p50 too high under concurrent SetRequest: %v", p50)
	}
	if p99 > 50*time.Millisecond {
		t.Fatalf("Book.Facts p99 too high under concurrent SetRequest: %v", p99)
	}
}

func BenchmarkBookSetRequest(b *testing.B) {
	st, err := Open(filepath.Join(b.TempDir(), "state"))
	if err != nil {
		b.Fatal(err)
	}
	book, err := OpenBook(st, nil)
	if err != nil {
		b.Fatal(err)
	}
	key := NewPRKey("o", "r", 7)
	seedHeavyPR(b, book, key, 15, 150)

	req := Request{
		ID:          "bench-req",
		Head:        strings.Repeat("a", 40),
		RequestedAt: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		Via:         "manual",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		req.ID = fmt.Sprintf("bench-req-%d", i)
		if err := book.SetRequest(key, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBookFactsConcurrentSetRequest(b *testing.B) {
	st, err := Open(filepath.Join(b.TempDir(), "state"))
	if err != nil {
		b.Fatal(err)
	}
	book, err := OpenBook(st, nil)
	if err != nil {
		b.Fatal(err)
	}
	key := NewPRKey("o", "r", 7)
	seedHeavyPR(b, book, key, 15, 150)

	var stop atomic.Bool
	firstWrite := make(chan struct{})
	writerDone := make(chan struct{})
	var writeErr error
	go func() {
		defer close(writerDone)
		var firstOnce sync.Once
		for i := 0; !stop.Load(); i++ {
			req := Request{
				ID:          fmt.Sprintf("bench-req-%d", i),
				Head:        fmt.Sprintf("%040x", i+1),
				RequestedAt: time.Now().UTC(),
				Via:         "manual",
			}
			if err := book.SetRequest(key, req); err != nil {
				writeErr = err
				return
			}
			firstOnce.Do(func() { close(firstWrite) })
		}
	}()
	defer func() {
		stop.Store(true)
		<-writerDone
	}()

	select {
	case <-firstWrite:
	case <-writerDone:
		b.Fatalf("SetRequest failed before benchmark start: %v", writeErr)
	case <-time.After(10 * time.Second):
		b.Fatal("timed out waiting for first SetRequest write")
	}

	latencies := make([]time.Duration, 0, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		book.Facts(key)
		latencies = append(latencies, time.Since(start))
	}
	b.StopTimer()
	stop.Store(true)
	<-writerDone
	if writeErr != nil {
		b.Fatalf("SetRequest failed during benchmark: %v", writeErr)
	}
	if len(latencies) > 0 {
		slices.Sort(latencies)
		p50 := latencies[len(latencies)/2]
		p99 := latencies[(len(latencies)*99)/100]
		b.ReportMetric(float64(p50.Nanoseconds())/1000.0, "p50_us")
		b.ReportMetric(float64(p99.Nanoseconds())/1000.0, "p99_us")
	}
}
