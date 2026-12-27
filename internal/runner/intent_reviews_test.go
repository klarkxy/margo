package runner

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func interruptedBatch(t *testing.T, findings int) (*batchReviewServer, Deps, store.Draft, func() *state.Book) {
	t.Helper()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reopen := func() *state.Book {
		book, err := state.OpenBook(st, nil)
		if err != nil {
			t.Fatal(err)
		}
		return book
	}
	db := reopen()
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: strings.Repeat("a", 40), Language: "en", Findings: makeRunnerBatchFindings(findings)}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := db.BeginPublish(d.ID, token, store.PublishIntent{Verdict: sink.Verdict(d, nil)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	d.PublishIntent = &intent
	ts := newBatchReviewServer(t, d.HeadSHA)
	return ts, Deps{Ledger: db, GitHub: &gh.Client{BaseURL: ts.server.URL, HTTP: ts.server.Client(), Token: "test"}}, d, reopen
}

func TestReceiptRecoversLateBatchComments(t *testing.T) {
	ts, deps, d, reopen := interruptedBatch(t, 110)
	id := d.PublishIntent.ID
	// Simulate a crash after all three requests reached the server.
	pub, err := sink.PublishGitHubReview(t.Context(), deps.GitHub, sink.PublishOptions{
		Draft: d, BodySuffix: publishMarker(id), PartBodySuffix: publishPartMarker(id),
	})
	if err != nil || pub.Primary.ID != 102 || len(pub.PostedComments) != 110 {
		t.Fatalf("prepare batch: %d %v", pub.Primary.ID, err)
	}
	ts.mu.Lock()
	a, b, primary := ts.reviews[0], ts.reviews[1], ts.reviews[2]
	ts.reviewSnapshots = [][]storedReview{{a}, {a, primary}}
	ts.mu.Unlock()
	res, err := Reconcile(t.Context(), deps, d.ID, id)
	if !errors.Is(err, store.ErrPublishPending) || res.ReviewID != 102 {
		t.Fatalf("initial receipt: %+v %v", res, err)
	}
	deps.Ledger = reopen()
	held, err := deps.Ledger.LoadDraft(d.ID)
	if err != nil || held.Posted == nil || !slices.Equal(held.Posted.ReviewIDs, []int64{100, 102}) || held.PublishIntent == nil {
		t.Fatalf("lost initial receipt: %+v %v", held.Posted, err)
	}
	// A later lookup can fail before comment repair. Keep the verified
	// receipt visible and leave the intent intact for the next attempt.
	ts.mu.Lock()
	ts.failListReviews = true
	ts.mu.Unlock()
	again, err := Reconcile(t.Context(), deps, d.ID, id)
	if !errors.Is(err, store.ErrPublishPending) || again.ReviewID != 102 || again.HTMLURL == "" || again.HTMLURL != held.Posted.HTMLURL || len(again.Warnings) != 1 {
		t.Fatalf("lost known receipt after discovery failed: %+v err=%v", again, err)
	}
	deps.Ledger = reopen()
	stillHeld, err := deps.Ledger.LoadDraft(d.ID)
	if err != nil || stillHeld.PublishIntent == nil || stillHeld.PublishIntent.ID != id || stillHeld.Posted == nil ||
		!slices.Equal(stillHeld.Posted.ReviewIDs, held.Posted.ReviewIDs) {
		t.Fatalf("failed read changed the receipt: %v", err)
	}
	ts.mu.Lock()
	ts.failListReviews = false
	ts.mu.Unlock()
	// Only the new part is visible. Keep the primary and old part, ignore
	// duplicates, a foreign marker, an unrelated head and a new pending ID.
	foreign, wrongHead, pending := b, b, b
	foreign.ID, foreign.Author = 201, "other"
	wrongHead.ID, wrongHead.CommitID = 202, strings.Repeat("b", 40)
	pending.ID, pending.State, pending.SubmittedAt = 203, "PENDING", time.Time{}
	ts.mu.Lock()
	ts.reviewSnapshots = [][]storedReview{{b, b, foreign, wrongHead, pending}}
	ts.failListComments = true
	ts.mu.Unlock()
	if _, err := Reconcile(t.Context(), deps, d.ID, id); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("interrupted repair: %v", err)
	}
	deps.Ledger = reopen()
	repaired, err := deps.Ledger.LoadDraft(d.ID)
	if err != nil || repaired.Posted == nil || !slices.Equal(repaired.Posted.ReviewIDs, []int64{100, 101, 102}) || repaired.PublishIntent == nil {
		t.Fatalf("lost new batch on interrupted repair: %+v %v", repaired.Posted, err)
	}
	ts.mu.Lock()
	ts.failListComments = false
	ts.reviewSnapshots = [][]storedReview{{primary}}
	ts.mu.Unlock()
	res, err = Reconcile(t.Context(), deps, d.ID, id)
	if err != nil || !res.Reconciled || res.ReviewID != 102 {
		t.Fatalf("repair: %+v %v", res, err)
	}
	db := reopen()
	saved, err := db.LoadDraft(d.ID)
	if err != nil || saved.PublishIntent != nil || saved.Posted == nil || saved.Posted.Verdict != held.Posted.Verdict || saved.Posted.ReviewID != 102 ||
		len(saved.Posted.RootCommentIDs) != 110 || saved.Posted.PublisherID != 77 || !slices.Equal(saved.Posted.ReviewIDs, []int64{100, 101, 102}) {
		t.Fatalf("wrong final receipt: %+v %v", saved.Posted, err)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil || len(rows) != 110 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	for _, row := range rows {
		if row.CommentID == 0 || saved.Posted.RootCommentIDs[row.Finding.ID] != row.CommentID {
			t.Fatalf("missing comment: %+v", row)
		}
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.reviewAttempts != 3 || len(ts.deletedReviewIDs) != 0 {
		t.Fatalf("posts=%d deletes=%v", ts.reviewAttempts, ts.deletedReviewIDs)
	}
}

func TestSecondReadMissingPendingReview(t *testing.T) {
	for _, mode := range []string{"hidden", "submitted", "changed marker", "changed author", "changed head"} {
		t.Run(mode, func(t *testing.T) {
			ts, deps, d, reopen := interruptedBatch(t, 0)
			id := d.PublishIntent.ID
			part := storedReview{ID: 98, Body: publishPartMarker(id), CommitID: d.HeadSHA, SubmittedAt: time.Now().UTC()}
			primary := storedReview{ID: 99, Body: publishMarker(id), CommitID: d.HeadSHA, SubmittedAt: time.Now().UTC()}
			pending := storedReview{ID: 101, Body: publishPartMarker(id), CommitID: d.HeadSHA, State: "PENDING"}
			latest := []storedReview{part, primary}
			changed := pending
			switch mode {
			case "submitted":
				changed.State, changed.SubmittedAt = "COMMENTED", part.SubmittedAt
			case "changed marker":
				changed.Body = publishMarker("another")
			case "changed author":
				changed.Author = "other"
			case "changed head":
				changed.CommitID = strings.Repeat("b", 40)
			}
			if mode != "hidden" {
				latest = append(latest, changed)
			}
			ts.reviewSnapshots = [][]storedReview{{part, pending}, latest}
			ts.reviews = []storedReview{part, primary}
			ts.reviewLookupStatus = http.StatusOK
			res, err := Reconcile(t.Context(), deps, d.ID, id)
			if mode == "hidden" {
				deps.Ledger = reopen()
				held, loadErr := deps.Ledger.LoadDraft(d.ID)
				if !errors.Is(err, store.ErrPublishPending) || loadErr != nil || held.Posted == nil || held.Posted.ReviewID != 99 ||
					held.PublishIntent == nil || !slices.Equal(held.Posted.PendingReviewIDs, []int64{101}) {
					t.Fatalf("lost temporarily hidden review: %+v %v %v", held.Posted, err, loadErr)
				}
				// A detail lookup confirms existence but does not prove authorship.
				if _, err := Reconcile(t.Context(), deps, d.ID, id); !errors.Is(err, store.ErrPublishPending) {
					t.Fatalf("missing list entry: %v", err)
				}
				ts.mu.Lock()
				if ts.reviewLookups == 0 || len(ts.deletedReviewIDs) != 0 {
					t.Errorf("lookups=%d unsafe deletes=%v", ts.reviewLookups, ts.deletedReviewIDs)
				}
				ts.reviews = append(ts.reviews, pending)
				ts.mu.Unlock()
				res, err = Reconcile(t.Context(), deps, d.ID, id)
			}
			saved, loadErr := reopen().LoadDraft(d.ID)
			if err != nil || !res.Reconciled || res.ReviewID != 99 || loadErr != nil || saved.Posted == nil || saved.PublishIntent != nil || len(saved.Posted.PendingReviewIDs) != 0 {
				t.Fatalf("final receipt: %+v %v %v", saved.Posted, err, loadErr)
			}
			var want []int64
			if mode == "hidden" {
				want = []int64{101}
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			if ts.reviewAttempts != 0 || !slices.Equal(ts.deletedReviewIDs, want) {
				t.Fatalf("posts=%d deletes=%v", ts.reviewAttempts, ts.deletedReviewIDs)
			}
		})
	}
}

func TestPartsCleanupNeverDeletesSubmittedReview(t *testing.T) {
	for _, mode := range []string{"overlapping pages", "stale second read", "submitted second read", "422 cleanup"} {
		t.Run(mode, func(t *testing.T) {
			ts, deps, d, _ := interruptedBatch(t, 0)
			id := d.PublishIntent.ID
			part := storedReview{ID: 98, Body: publishPartMarker(id), CommitID: d.HeadSHA, SubmittedAt: time.Now().UTC()}
			stale := storedReview{ID: 98, Body: part.Body, CommitID: d.HeadSHA, State: "PENDING"}
			ts.reviews = []storedReview{part}
			first, second := []storedReview{part}, []storedReview{stale, part}
			switch mode {
			case "stale second read":
				second = []storedReview{stale}
			case "submitted second read":
				another := part
				another.ID = 97
				first, second = []storedReview{another, stale}, []storedReview{part}
			}
			wantPosts := 1
			if mode == "422 cleanup" {
				wantPosts = 0
				ts.reviewSnapshots = [][]storedReview{second}
				if err := cleanupPendingIntentReviews(t.Context(), deps.GitHub, d, *d.PublishIntent, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				ts.reviewSnapshots = [][]storedReview{first, second}
				if res, err := Reconcile(t.Context(), deps, d.ID, id); err != nil || !res.Reconciled || res.ReviewID == 0 {
					t.Fatalf("resume: %+v %v", res, err)
				}
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			if ts.reviewAttempts != wantPosts || len(ts.deletedReviewIDs) != 0 {
				t.Fatalf("posts=%d deletes=%v", ts.reviewAttempts, ts.deletedReviewIDs)
			}
		})
	}
}

func TestPendingLookupFailurePreservesNewlySubmittedPart(t *testing.T) {
	ts, deps, d, reopen := interruptedBatch(t, 0)
	id := d.PublishIntent.ID
	part := storedReview{ID: 98, CommitID: d.HeadSHA, Body: publishPartMarker(id), SubmittedAt: time.Now().UTC()}
	primary := storedReview{ID: 99, CommitID: d.HeadSHA, Body: publishMarker(id), SubmittedAt: part.SubmittedAt}
	stale := storedReview{ID: 100, CommitID: d.HeadSHA, Body: part.Body, State: "PENDING"}
	pending := stale
	pending.ID = 101
	landed := part
	landed.ID = 100
	ts.reviews = []storedReview{part, primary, stale, pending}
	ts.failDeleteID = 100
	if _, err := Reconcile(t.Context(), deps, d.ID, id); !errors.Is(err, store.ErrPublishPending) {
		t.Fatal(err)
	}
	ts.mu.Lock()
	ts.failDeleteID = 0
	ts.reviewSnapshots = [][]storedReview{{part, primary, landed}}
	ts.reviewLookupStatus = http.StatusOK
	ts.mu.Unlock()
	if _, err := Reconcile(t.Context(), deps, d.ID, id); !errors.Is(err, store.ErrPublishPending) {
		t.Fatal(err)
	}
	deps.Ledger = reopen()
	held, err := deps.Ledger.LoadDraft(d.ID)
	if err != nil || held.Posted == nil || !slices.Equal(held.Posted.ReviewIDs, []int64{98, 100, 99}) ||
		!slices.Equal(held.Posted.PendingReviewIDs, []int64{101}) {
		t.Fatalf("submitted part lost while checking another ID: %+v %v", held.Posted, err)
	}
	// The old PENDING snapshot of 100 must no longer authorize a DELETE.
	if _, err := Reconcile(t.Context(), deps, d.ID, id); err != nil {
		t.Fatal(err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if !slices.Equal(ts.deletedReviewIDs, []int64{100, 101}) || ts.reviewAttempts != 0 {
		t.Fatalf("deletes=%v posts=%d", ts.deletedReviewIDs, ts.reviewAttempts)
	}
}

func TestResumed422ProtectsPreviouslyAndNewlySubmittedParts(t *testing.T) {
	ts, deps, d, reopen := interruptedBatch(t, 60)
	id := d.PublishIntent.ID
	part := storedReview{ID: 98, CommitID: d.HeadSHA, Body: publishPartMarker(id), SubmittedAt: time.Now().UTC()}
	ts.reviews = []storedReview{part}
	ts.quarantineLine = 55
	// The two cleanup reads following an invalid line and its isolated
	// probe return only stale versions of a newly posted and an older part.
	ts.reviewSnapshots = [][]storedReview{{part}, {part},
		{{ID: 100, CommitID: d.HeadSHA, Body: part.Body, State: "PENDING"}},
		{{ID: 98, CommitID: d.HeadSHA, Body: part.Body, State: "PENDING"}},
	}
	res, err := Reconcile(t.Context(), deps, d.ID, id)
	if err != nil || !res.Reconciled {
		t.Fatalf("resume: %+v %v", res, err)
	}
	saved, err := reopen().LoadDraft(d.ID)
	if err != nil || saved.Posted == nil || !slices.Equal(saved.Posted.ReviewIDs, []int64{98, 100, 101}) ||
		!slices.Equal(saved.Posted.Quarantined, []string{"f055"}) || len(saved.Posted.RootCommentIDs) != 59 {
		t.Fatalf("wrong receipt: %+v %v", saved.Posted, err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.deletedReviewIDs) != 0 || len(ts.reviewSnapshots) != 0 {
		t.Fatalf("deletes=%v unused snapshots=%d", ts.deletedReviewIDs, len(ts.reviewSnapshots))
	}
}

func TestInterruptedPartRecoveryRetainsEvidenceWithoutPrimary(t *testing.T) {
	for _, mode := range []string{"primary later", "part temporarily hidden", "pending already gone"} {
		t.Run(mode, func(t *testing.T) {
			ts, deps, d, reopen := interruptedBatch(t, 0)
			id := d.PublishIntent.ID
			part := storedReview{ID: 98, CommitID: d.HeadSHA, Body: publishPartMarker(id), SubmittedAt: time.Now().UTC()}
			primary := storedReview{ID: 99, CommitID: d.HeadSHA, Body: publishMarker(id), SubmittedAt: part.SubmittedAt}
			pending := storedReview{ID: 101, CommitID: d.HeadSHA, Body: part.Body, State: "PENDING"}
			ts.reviewSnapshots = [][]storedReview{{part, pending}, {part}}
			ts.reviews = []storedReview{part}
			ts.reviewLookupStatus = http.StatusOK
			if _, err := Reconcile(t.Context(), deps, d.ID, id); !errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("missing ID did not hold publication: %v", err)
			}
			deps.Ledger = reopen()
			deps.Now = func() time.Time { return d.PublishIntent.StartedAt.Add(2 * AmbiguousPublishGrace) }
			held, err := deps.Ledger.LoadDraft(d.ID)
			if err != nil || held.Posted != nil || held.PublishIntent == nil || !slices.Equal(held.PublishIntent.PartReviewIDs, []int64{98}) || !slices.Equal(held.PublishIntent.PendingReviewIDs, []int64{101}) {
				t.Fatalf("lost partial evidence: %+v %v", held.PublishIntent, err)
			}
			ts.mu.Lock()
			switch mode {
			case "primary later":
				ts.reviews = []storedReview{part, primary}
			case "part temporarily hidden":
				stale := pending
				stale.ID = part.ID
				ts.reviews = []storedReview{stale}
			case "pending already gone":
				ts.reviewLookupStatus = http.StatusNotFound
			}
			ts.mu.Unlock()
			wantPosts := 1
			var wantDeletes []int64
			if mode != "pending already gone" {
				if _, err := Reconcile(t.Context(), deps, d.ID, id); !errors.Is(err, store.ErrPublishPending) {
					t.Fatalf("lost pending ID after restart: %v", err)
				}
				deps.Ledger = reopen()
				ts.mu.Lock()
				if len(ts.deletedReviewIDs) > 0 || ts.reviewAttempts != 0 {
					t.Errorf("unsafe cleanup or duplicate submit: %v %d", ts.deletedReviewIDs, ts.reviewAttempts)
				}
				ts.reviews = []storedReview{part, pending}
				if mode == "primary later" {
					ts.reviews = append(ts.reviews, primary)
					wantPosts = 0
				}
				ts.mu.Unlock()
				wantDeletes = []int64{101}
			}
			res, err := Reconcile(t.Context(), deps, d.ID, id)
			if err != nil || !res.Reconciled || res.ReviewID == 0 {
				t.Fatalf("resume: %+v %v", res, err)
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			if ts.reviewAttempts != wantPosts || !slices.Equal(ts.deletedReviewIDs, wantDeletes) {
				t.Fatalf("posts=%d deletes=%v", ts.reviewAttempts, ts.deletedReviewIDs)
			}
		})
	}
}
