package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type batchReviewServer struct {
	server             *httptest.Server
	mu                 sync.Mutex
	headSHA            string
	prState            string
	prDraft            bool
	failReviewAttempt  int
	failReview422Msg   string
	leavePendingOn422  bool
	failListComments   bool
	failListReviews    bool
	loseReviewResponse bool
	hiddenPrimaryReads int
	reviewSnapshots    [][]storedReview
	reviewLookupStatus int
	reviewLookups      int
	addedLabels        []string
	quarantineLine     int
	reviewAttempts     int
	deletedReviewIDs   []int64
	failDeleteID       int64
	nextReviewID       int64
	nextCommentID      int64
	reviews            []storedReview
	commentsByReviewID map[int64][]gh.PullComment
}

type storedReview struct {
	ID          int64
	Author      string
	Body        string
	CommitID    string
	State       string
	SubmittedAt time.Time
}

func newBatchReviewServer(t *testing.T, headSHA string) *batchReviewServer {
	t.Helper()
	s := &batchReviewServer{
		headSHA:            headSHA,
		prState:            "open",
		nextReviewID:       100,
		nextCommentID:      1000,
		commentsByReviewID: map[int64][]gh.PullComment{},
	}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels":
			_, _ = w.Write([]byte(`[{"name":"approved"},{"name":"needs-decision"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/7/labels":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/labels":
			var in struct {
				Labels []string `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			s.mu.Lock()
			s.addedLabels = append(s.addedLabels, in.Labels...)
			s.mu.Unlock()
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			viewer := gh.Identity{Login: "Margo", ID: 77}
			if r.Header.Get("Authorization") == "Bearer other-account" {
				viewer.ID = 88
			}
			_ = json.NewEncoder(w).Encode(viewer)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			s.mu.Lock()
			head := s.headSHA
			state := s.prState
			isDraft := s.prDraft
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"title":    "batch PR",
				"body":     "body",
				"state":    state,
				"draft":    isDraft,
				"locked":   false,
				"html_url": "https://github.com/o/r/pull/7",
				"user":     map[string]any{"login": "alice"},
				"head":     map[string]any{"sha": head},
				"base":     map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			var req struct {
				CommitID string             `json:"commit_id"`
				Body     string             `json:"body"`
				Comments []gh.ReviewComment `json:"comments"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.reviewAttempts++
			attempt := s.reviewAttempts
			failAttempt := s.failReviewAttempt
			fail422Msg := s.failReview422Msg
			leavePending := s.leavePendingOn422
			badLine := s.quarantineLine
			s.mu.Unlock()

			if failAttempt > 0 && attempt == failAttempt {
				if fail422Msg != "" {
					if leavePending {
						s.mu.Lock()
						pid := s.nextReviewID
						s.nextReviewID++
						s.reviews = append(s.reviews, storedReview{ID: pid, Body: req.Body, CommitID: req.CommitID, State: "PENDING"})
						s.mu.Unlock()
					}
					w.WriteHeader(http.StatusUnprocessableEntity)
					_ = json.NewEncoder(w).Encode(map[string]any{"message": "Validation Failed", "errors": []string{fail422Msg}})
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "transient batch failure"})
				return
			}
			if badLine > 0 {
				for i, c := range req.Comments {
					if c.Line == badLine {
						w.WriteHeader(http.StatusUnprocessableEntity)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"message": "Validation Failed",
							"errors": []map[string]any{{
								"resource": "PullRequestReviewComment",
								"field":    fmt.Sprintf("comments[%d].line", i),
								"message":  "must be part of the diff",
							}},
						})
						return
					}
				}
			}

			s.mu.Lock()
			id := s.nextReviewID
			s.nextReviewID++
			submitted := time.Date(2026, 1, 2, 3, 4, int(id-100), 0, time.UTC)
			s.reviews = append(s.reviews, storedReview{ID: id, Body: req.Body, CommitID: req.CommitID, State: "COMMENTED", SubmittedAt: submitted})
			for _, c := range req.Comments {
				cid := s.nextCommentID
				s.nextCommentID++
				s.commentsByReviewID[id] = append(s.commentsByReviewID[id], gh.PullComment{
					ID:       cid,
					ReviewID: id,
					Path:     c.Path,
					Body:     c.Body,
					AuthorID: 77,
				})
			}
			lose := s.loseReviewResponse
			s.mu.Unlock()
			if lose {
				http.Error(w, "lost response", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           id,
				"user":         gh.Identity{Login: "Margo", ID: 77},
				"html_url":     fmt.Sprintf("https://github.com/o/r/pull/7#pullrequestreview-%d", id),
				"submitted_at": submitted,
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/7/reviews/"):
			var reviewID int64
			_, _ = fmt.Sscanf(r.URL.Path, "/repos/o/r/pulls/7/reviews/%d", &reviewID)
			s.mu.Lock()
			s.deletedReviewIDs = append(s.deletedReviewIDs, reviewID)
			if reviewID == s.failDeleteID {
				s.mu.Unlock()
				http.Error(w, "cleanup failure", http.StatusForbidden)
				return
			}
			kept := s.reviews[:0]
			for _, rev := range s.reviews {
				if rev.ID != reviewID {
					kept = append(kept, rev)
				}
			}
			s.reviews = kept
			s.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/101":
			s.mu.Lock()
			s.reviewLookups++
			status := s.reviewLookupStatus
			s.mu.Unlock()
			if status != http.StatusOK {
				http.Error(w, "unavailable", status)
				return
			}
			// A detail lookup alone must not authorize deletion.
			_, _ = fmt.Fprint(w, `{"id":101,"state":"PENDING"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			s.mu.Lock()
			if s.failListReviews {
				s.mu.Unlock()
				http.Error(w, "review list unavailable", http.StatusServiceUnavailable)
				return
			}
			reviews := append([]storedReview(nil), s.reviews...)
			if len(s.reviewSnapshots) > 0 {
				reviews = s.reviewSnapshots[0]
				s.reviewSnapshots = s.reviewSnapshots[1:]
			}
			if s.hiddenPrimaryReads > 0 && len(reviews) > 0 {
				reviews = reviews[:1] // Only the first submitted part is visible.
				s.hiddenPrimaryReads--
			}
			s.mu.Unlock()
			out := make([]map[string]any, 0, len(reviews))
			for _, rev := range reviews {
				state := rev.State
				if state == "" {
					state = "COMMENTED"
				}
				login := rev.Author
				if login == "" {
					login = "Margo"
				}
				author := gh.Identity{Login: login}
				if strings.EqualFold(login, "Margo") {
					author.ID = 77
				}
				item := map[string]any{
					"id":        rev.ID,
					"html_url":  fmt.Sprintf("https://github.com/o/r/pull/7#pullrequestreview-%d", rev.ID),
					"body":      rev.Body,
					"commit_id": rev.CommitID,
					"state":     state,
					"user":      author,
				}
				if !rev.SubmittedAt.IsZero() {
					item["submitted_at"] = rev.SubmittedAt
				}
				out = append(out, item)
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/7/reviews/") && strings.HasSuffix(r.URL.Path, "/comments"):
			s.mu.Lock()
			failList := s.failListComments
			s.mu.Unlock()
			if failList {
				http.Error(w, "comments temporarily unavailable", http.StatusInternalServerError)
				return
			}
			var reviewID int64
			_, _ = fmt.Sscanf(r.URL.Path, "/repos/o/r/pulls/7/reviews/%d/comments", &reviewID)
			s.mu.Lock()
			comments := append([]gh.PullComment(nil), s.commentsByReviewID[reviewID]...)
			s.mu.Unlock()
			out := make([]map[string]any, 0, len(comments))
			for _, c := range comments {
				out = append(out, map[string]any{
					"id":                     c.ID,
					"pull_request_review_id": c.ReviewID,
					"path":                   c.Path,
					"body":                   c.Body,
					"user":                   map[string]any{"id": c.AuthorID, "login": "Margo"},
				})
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func makeRunnerBatchFindings(n int) []finding.Finding {
	out := make([]finding.Finding, n)
	for i := 0; i < n; i++ {
		out[i] = finding.Finding{
			ID:        fmt.Sprintf("f%03d", i+1),
			Kind:      finding.KindBug,
			Severity:  finding.SeverityError,
			Path:      "pkg/file.go",
			StartLine: i + 1,
			EndLine:   i + 1,
			Title:     fmt.Sprintf("Bug %03d", i+1),
			Scenario:  fmt.Sprintf("Scenario %03d", i+1),
			Inline:    true,
		}
	}
	return out
}

func TestReviewPlanExcludesFailedResolutionButKeepsRecordedTargets(t *testing.T) {
	d := store.Draft{Rechecks: []finding.Recheck{
		{ID: "failed", Status: finding.RecheckResolved, ExecutionFailed: true},
		{ID: "checked", Status: finding.RecheckResolved},
	}}
	roots := map[string]int64{"failed": 42, "checked": 43}
	if got := reviewPlan(d, "", nil, roots).ResolutionCommentIDs; len(got) != 1 || got["checked"] != 43 {
		t.Fatalf("fresh resolution targets = %v", got)
	}
	d.PublishIntent = &store.PublishIntent{ID: "existing", ResolutionCommentIDs: map[string]int64{"checked": 99}}
	if got := reviewPlan(d, "", nil, roots).ResolutionCommentIDs; len(got) != 1 || got["checked"] != 99 {
		t.Fatalf("reconciliation changed the confirmed target: %v", got)
	}
}

func TestPublicationDraftKeepsKnownBlockerWhenRecheckFailed(t *testing.T) {
	db := openBookLedger(t)
	f := finding.Finding{ID: "prior", Title: "Previously confirmed", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 5}
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: f, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, Language: "en",
		Rechecks: []finding.Recheck{{ID: f.ID, ExecutionFailed: true, Status: finding.RecheckUnclear}}}
	pub, ids, err := publicationDraft(db, d)
	if err != nil || ids[f.ID] != 42 || len(pub.Rechecks) != 1 || pub.Rechecks[0].Status != finding.RecheckOpen ||
		!pub.Rechecks[0].ExecutionFailed || sink.Verdict(pub, nil) != sink.VerdictChangesRequested || !pub.BlocksAutoPost() {
		t.Fatalf("lost open blocker: %+v IDs=%v err=%v", pub, ids, err)
	}
	if d.Rechecks[0].Status != finding.RecheckUnclear {
		t.Fatal("mutated the saved draft")
	}
	d.Rechecks[0].ExecutionFailed = false
	pub, _, err = publicationDraft(db, d)
	if err != nil || len(pub.Rechecks) != 1 || pub.Rechecks[0].Status != finding.RecheckUnclear {
		t.Fatalf("overwrote explicit decision: %+v, %v", pub, err)
	}
}

// Simulate interruption after the pin is durable, before sending a new primary.
type interruptAfterVerdictPin struct{ Ledger }

func (l interruptAfterVerdictPin) SetUnconfirmedVerdict(id, token, publishID, verdict string) error {
	if err := l.Ledger.SetUnconfirmedVerdict(id, token, publishID, verdict); err != nil {
		return err
	}
	return errors.New("interrupted after verdict pin")
}

func TestReconcileLegacyPartialVerdictMatchesPrimaryAndLabels(t *testing.T) {
	for _, mode := range []string{"resume", "lost-response", "already-submitted", "visible-during-cleanup", "visible-after-interruption"} {
		t.Run(mode, func(t *testing.T) {
			head := strings.Repeat("a", 40)
			ts := newBatchReviewServer(t, head)
			db := openBookLedger(t)
			d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Language: "en",
				Coverage: &store.CoverageSummary{Status: store.CoveragePartial, FailedDirections: 1}}
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			_, claim, err := db.ClaimDraft(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := db.BeginPublish(d.ID, claim, store.PublishIntent{Verdict: sink.VerdictApproved})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.ReleaseDraft(d.ID, claim); err != nil {
				t.Fatal(err)
			}
			ts.reviews = []storedReview{{ID: 98, CommitID: head, Body: publishPartMarker(intent.ID), SubmittedAt: time.Now().UTC()}}
			want := sink.VerdictNeedsDecision
			wantPosts := 1
			if mode == "already-submitted" || mode == "visible-during-cleanup" || mode == "visible-after-interruption" {
				body := "Review: approved\n"
				switch mode {
				case "visible-during-cleanup":
					ts.hiddenPrimaryReads = 1
				case "visible-after-interruption":
					ts.hiddenPrimaryReads = 2
					body = "<!-- margo {\"head\":\"" + head + "\"} -->\r\nReview: approved\r\nReviewer: Margo\r\n\r\nReview: changes-requested\r\n"
				}
				want, wantPosts = sink.VerdictApproved, 0
				ts.reviews = append(ts.reviews, storedReview{ID: 99, CommitID: head, Body: body + publishMarker(intent.ID), SubmittedAt: time.Now().UTC()})
			}
			deps := Deps{Ledger: db, GitHub: &gh.Client{BaseURL: ts.server.URL, HTTP: ts.server.Client(), Token: "test"}}
			deps.Config.Labels = store.LabelsConfig{Approved: "approved", NeedsDecision: "needs-decision"}
			if mode == "visible-after-interruption" {
				interrupted := deps
				interrupted.Ledger = interruptAfterVerdictPin{db}
				if _, err := Reconcile(t.Context(), interrupted, d.ID, intent.ID); !errors.Is(err, store.ErrPublishPending) {
					t.Fatalf("expected interrupted publish, got %v", err)
				}
				pending, err := db.LoadDraft(d.ID)
				if err != nil || pending.Posted != nil || pending.PublishIntent == nil || pending.PublishIntent.Verdict != sink.VerdictNeedsDecision {
					t.Fatalf("failed to simulate durable pin: %+v, %v", pending, err)
				}
			}
			if mode == "lost-response" {
				ts.loseReviewResponse = true
				if _, err := Reconcile(t.Context(), deps, d.ID, intent.ID); err == nil {
					t.Fatal("expected an interrupted primary response")
				}
				pending, err := db.LoadDraft(d.ID)
				if err != nil || pending.PublishIntent == nil || pending.PublishIntent.Verdict != want || pending.Posted != nil {
					t.Fatalf("lost verdict pin: %+v, %v", pending, err)
				}
				ts.mu.Lock()
				ts.loseReviewResponse = false
				ts.mu.Unlock()
			}
			if _, err := Reconcile(t.Context(), deps, d.ID, intent.ID); err != nil {
				t.Fatal(err)
			}
			saved, err := db.LoadDraft(d.ID)
			if err != nil || saved.Posted == nil || saved.Posted.Verdict != want || sink.Verdict(saved, nil) != want || saved.PublishIntent != nil {
				t.Fatalf("invalid receipt: %+v, %v", saved, err)
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			if ts.reviewAttempts != wantPosts || len(ts.reviews) != 2 || !strings.Contains(ts.reviews[1].Body, "Review: "+want) || len(ts.addedLabels) != 1 || ts.addedLabels[0] != want {
				t.Fatalf("posts=%d reviews=%+v labels=%v want=%s", ts.reviewAttempts, ts.reviews, ts.addedLabels, want)
			}
		})
	}
}

func TestPostMultiBatchFailureKeepsPendingIntentAndResumesWithoutDuplicates(t *testing.T) {
	ctx := context.Background()
	head := strings.Repeat("a", 40)
	ts := newBatchReviewServer(t, head)
	ts.failReviewAttempt = 2 // Batch 1 (50 comments) succeeds; Batch 2 fails with 500.

	db := openBookLedger(t)
	draft := savePostTestDraft(t, db, makeRunnerBatchFindings(60))
	deps := Deps{
		Ledger: db,
		GitHub: &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: ts.server.Client()},
	}

	_, err := Post(ctx, deps, draft.ID, nil, confirmYes)
	if !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("subsequent batch failure must keep publish intent pending, got %v", err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.Status != store.DraftOpen || loaded.Posted != nil || loaded.PublishIntent == nil {
		t.Fatalf("draft should remain open with pending intent after mid-batch failure: status=%q posted=%#v intent=%#v err=%v",
			loaded.Status, loaded.Posted, loaded.PublishIntent, err)
	}

	// A confirmed POST also outranks an old PENDING list result, even
	// after the normal grace period for an ambiguous request has expired.
	if !slices.Equal(loaded.PublishIntent.PartReviewIDs, []int64{100}) {
		t.Fatalf("lost submitted review: %+v", loaded.PublishIntent)
	}
	deps.Now = func() time.Time { return loaded.PublishIntent.StartedAt.Add(2 * AmbiguousPublishGrace) }
	ts.mu.Lock()
	ts.reviewSnapshots = [][]storedReview{{{ID: 100, CommitID: head, Body: publishPartMarker(loaded.PublishIntent.ID), State: "PENDING"}}}
	ts.mu.Unlock()
	if _, err := Reconcile(ctx, deps, draft.ID, loaded.PublishIntent.ID); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("stale page cleared confirmed submission: %v", err)
	}
	ts.mu.Lock()
	if len(ts.deletedReviewIDs) != 0 || ts.reviewAttempts != 2 {
		t.Errorf("unsafe retry: deletes=%v posts=%d", ts.deletedReviewIDs, ts.reviewAttempts)
	}
	ts.mu.Unlock()

	// Reconcile resumes only the unsent batch (10 comments) + primary review.
	ts.mu.Lock()
	ts.failReviewAttempt = 0
	ts.mu.Unlock()

	res, err := Post(ctx, deps, draft.ID, nil, nil)
	if err != nil {
		t.Fatalf("reconcile after partial batch failed: %v", err)
	}
	if !res.Reconciled || res.ReviewID != 101 {
		t.Fatalf("unexpected reconcile result: %#v", res)
	}
	loaded, err = db.LoadDraft(draft.ID)
	if err != nil || loaded.Status != store.DraftPosted || loaded.PublishIntent != nil || loaded.Posted == nil {
		t.Fatalf("draft not finalized after reconcile: %#v, %v", loaded, err)
	}
	if len(loaded.Posted.ReviewIDs) != 2 || loaded.Posted.ReviewIDs[0] != 100 || loaded.Posted.ReviewIDs[1] != 101 {
		t.Fatalf("PostRecord.ReviewIDs = %v, want [100 101]", loaded.Posted.ReviewIDs)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil || len(rows) != 60 {
		t.Fatalf("PRFindings count=%d err=%v, want 60", len(rows), err)
	}
	for _, row := range rows {
		if row.CommentID == 0 {
			t.Fatalf("finding %s missing persisted CommentID after multi-batch reconcile", row.Finding.ID)
		}
	}
	// Ensure no duplicate inline comments were posted across the two reviews.
	ts.mu.Lock()
	totalComments := len(ts.commentsByReviewID[100]) + len(ts.commentsByReviewID[101])
	ts.mu.Unlock()
	if totalComments != 60 {
		t.Fatalf("posted %d total inline comments across reviews, want 60 (no duplicates)", totalComments)
	}
}

func TestPostMultiBatchReconcileReadsCommentsAcrossAllReviewIDsAndPersistsQuarantine(t *testing.T) {
	ctx := context.Background()
	head := strings.Repeat("a", 40)
	ts := newBatchReviewServer(t, head)
	ts.quarantineLine = 55     // Comment 55 in batch 2 triggers 422 quarantine.
	ts.failListComments = true // Force pending intent after both reviews land so reconcile must span ReviewIDs.

	db := openBookLedger(t)
	draft := savePostTestDraft(t, db, makeRunnerBatchFindings(60))
	deps := Deps{
		Ledger: db,
		GitHub: &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: ts.server.Client()},
	}

	_, err := Post(ctx, deps, draft.ID, nil, confirmYes)
	if !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("expected pending intent when ListReviewComments fails, got %v", err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.Posted == nil || loaded.Posted.PublisherID != 77 || !loaded.Posted.ReviewIDsComplete || !slices.Equal(loaded.Posted.ReviewIDs, []int64{100, 101}) {
		t.Fatalf("expected complete receipt with both ReviewIDs, got %#v, %v", loaded.Posted, err)
	}
	if len(loaded.Posted.Quarantined) != 1 || loaded.Posted.Quarantined[0] != "f055" {
		t.Fatalf("expected persisted Quarantined=[f055], got %v", loaded.Posted.Quarantined)
	}
	// Preview of posted draft must treat f055 as non-inline.
	if sink.InlineFinding(loaded, loaded.Findings[54]) {
		t.Fatal("quarantined finding f055 still treated as inline")
	}

	// A complete receipt can repair both batches without the review list.
	ts.mu.Lock()
	ts.failListReviews = true
	ts.failListComments = false
	ts.mu.Unlock()

	res, err := Post(ctx, deps, draft.ID, nil, nil)
	if err != nil {
		t.Fatalf("reconcile across multiple review IDs failed: %v", err)
	}
	if !res.Reconciled {
		t.Fatalf("expected Reconciled=true: %#v", res)
	}
	loaded, err = db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent != nil {
		t.Fatalf("pending intent was not cleared: %#v, %v", loaded.PublishIntent, err)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil || len(rows) != 60 {
		t.Fatalf("PRFindings count=%d err=%v, want 60", len(rows), err)
	}
	for _, row := range rows {
		if row.Finding.ID == "f055" {
			if row.CommentID != 0 || row.Finding.Inline {
				t.Fatalf("quarantined finding f055 should have CommentID=0 and Inline=false: %#v", row)
			}
			continue
		}
		if row.CommentID == 0 {
			t.Fatalf("valid finding %s missing CommentID after multi-review reconcile", row.Finding.ID)
		}
	}
}

func TestPartialBatchRecoveryRevalidatesPRAndAbandonsOnStaleOrClosedPR(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*batchReviewServer)
	}{
		{"head moved", func(s *batchReviewServer) { s.headSHA = strings.Repeat("b", 40) }},
		{"PR closed", func(s *batchReviewServer) { s.prState = "closed" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			head := strings.Repeat("a", 40)
			ts := newBatchReviewServer(t, head)
			ts.failReviewAttempt = 2 // Batch 1 lands; Batch 2 fails with 500.

			db := openBookLedger(t)
			draft := savePostTestDraft(t, db, makeRunnerBatchFindings(60))
			deps := Deps{
				Ledger: db,
				GitHub: &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: ts.server.Client()},
			}
			if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("expected pending intent after mid-batch 500, got %v", err)
			}

			ts.mu.Lock()
			ts.failReviewAttempt = 0
			attemptsBefore := ts.reviewAttempts
			tc.mutate(ts)
			ts.mu.Unlock()

			res, err := Post(ctx, deps, draft.ID, nil, nil)
			if !errors.Is(err, ErrPartialAbandon) {
				t.Fatalf("expected ErrPartialAbandon abandoning stale/closed partial recovery, got %v", err)
			}
			if errors.Is(err, ErrRefused) {
				t.Fatalf("partial abandon should not reuse pre-publish ErrRefused: %v", err)
			}
			if res.ReviewID != 100 {
				t.Fatalf("expected partial receipt ReviewID=100, got %#v", res)
			}
			ts.mu.Lock()
			attemptsAfter := ts.reviewAttempts
			ts.mu.Unlock()
			if attemptsAfter != attemptsBefore {
				t.Fatalf("reconcile must not POST new reviews to stale/closed PR: attempts %d -> %d", attemptsBefore, attemptsAfter)
			}
			loaded, err := db.LoadDraft(draft.ID)
			if err != nil || loaded.PublishIntent != nil || loaded.Posted == nil || !loaded.Posted.Partial || len(loaded.Posted.ReviewIDs) != 1 || loaded.Posted.ReviewIDs[0] != 100 {
				t.Fatalf("expected finalized partial receipt with cleared intent, got %#v, %v", loaded, err)
			}
		})
	}

	t.Run("SkipDraft refuses automatic recovery when PR became draft without sending review", func(t *testing.T) {
		ctx := context.Background()
		head := strings.Repeat("a", 40)
		ts := newBatchReviewServer(t, head)
		ts.failReviewAttempt = 2

		db := openBookLedger(t)
		draft := savePostTestDraft(t, db, makeRunnerBatchFindings(60))
		deps := Deps{
			Ledger:        db,
			GitHub:        &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: ts.server.Client()},
			SkipDraft:     true,
			AllowAutoPost: func(gh.PR) bool { return true },
		}
		if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
			t.Fatalf("expected pending intent, got %v", err)
		}
		ts.mu.Lock()
		ts.failReviewAttempt = 0
		ts.prDraft = true
		attemptsBefore := ts.reviewAttempts
		ts.mu.Unlock()

		if _, err := Post(ctx, deps, draft.ID, nil, nil); !errors.Is(err, ErrDraftPR) {
			t.Fatalf("expected ErrDraftPR on draft PR auto-recovery, got %v", err)
		}
		ts.mu.Lock()
		attemptsAfter := ts.reviewAttempts
		ts.mu.Unlock()
		if attemptsAfter != attemptsBefore {
			t.Fatalf("must not POST review to draft PR: attempts %d -> %d", attemptsBefore, attemptsAfter)
		}
	})
}

func TestPostPartsNonComment422CleansPendingReviewAndFinalizesPartialReceipt(t *testing.T) {
	ctx := context.Background()
	head := strings.Repeat("a", 40)
	ts := newBatchReviewServer(t, head)
	ts.failReviewAttempt = 2
	ts.failReview422Msg = "Commit sha is not part of the pull request"
	ts.leavePendingOn422 = true

	db := openBookLedger(t)
	draft := savePostTestDraft(t, db, makeRunnerBatchFindings(60))
	deps := Deps{
		Ledger: db,
		GitHub: &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: ts.server.Client()},
	}

	// Also verify Partial receipt does NOT advance Rechecks status locally when
	// GitHub resolution replies were never sent.
	priorFinding := finding.Finding{ID: "prior-1", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "old.go", StartLine: 1, EndLine: 1, Title: "prior"}
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: priorFinding, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	draft.Rechecks = []finding.Recheck{{ID: "prior-1", Status: finding.RecheckResolved, Title: "prior"}}
	if err := db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}

	res, err := Post(ctx, deps, draft.ID, nil, confirmYes)
	if !errors.Is(err, ErrPartialAbandon) {
		t.Fatalf("expected ErrPartialAbandon after post-parts non-comment 422, got %v", err)
	}
	if res.ReviewID != 100 {
		t.Fatalf("expected landed part review ID 100, got %#v", res)
	}
	ts.mu.Lock()
	deleted := append([]int64(nil), ts.deletedReviewIDs...)
	ts.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != 101 {
		t.Fatalf("expected leftover PENDING review 101 to be deleted, got deleted=%v", deleted)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent != nil || loaded.Posted == nil || !loaded.Posted.Partial || len(loaded.Posted.ReviewIDs) != 1 || loaded.Posted.ReviewIDs[0] != 100 {
		t.Fatalf("draft should have partial receipt and cleared intent (not wedged): %#v, %v", loaded, err)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil || len(rows) != 51 {
		t.Fatalf("expected 50 landed PRFindings + 1 prior finding, got %d err=%v", len(rows), err)
	}
	for _, row := range rows {
		if row.Finding.ID == "prior-1" && row.Status != store.PRFindingOpen {
			t.Fatalf("partial receipt must not advance unsent recheck status: %#v", row)
		}
	}
}

func TestPartialReceiptPersistFailureReturnsPublishPendingError(t *testing.T) {
	ctx := context.Background()
	head := strings.Repeat("a", 40)
	ts := newBatchReviewServer(t, head)
	ts.failReviewAttempt = 2 // Batch 1 lands; Batch 2 fails with 500.

	db := openBookLedger(t)
	draft := savePostTestDraft(t, db, makeRunnerBatchFindings(60))
	deps := Deps{
		Ledger: db,
		GitHub: &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: ts.server.Client()},
	}
	if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("expected pending intent, got %v", err)
	}

	// Now PR closes, AND ListReviewComments fails when trying to persist the partial receipt.
	ts.mu.Lock()
	ts.failReviewAttempt = 0
	ts.prState = "closed"
	ts.failListComments = true
	ts.mu.Unlock()

	_, err := Post(ctx, deps, draft.ID, nil, nil)
	if !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("failed partial receipt persistence while intent remains attached must return ErrPublishPending, got %v", err)
	}
}

func TestReconcilePartsDeletesStalePendingReviewWithoutRejected422Flag(t *testing.T) {
	ctx := context.Background()
	head := strings.Repeat("a", 40)
	ts := newBatchReviewServer(t, head)
	ts.failReviewAttempt = 2 // Batch 1 lands; Batch 2 fails with 500 (so Rejected422 stays false).

	db := openBookLedger(t)
	draft := savePostTestDraft(t, db, makeRunnerBatchFindings(60))
	deps := Deps{
		Ledger: db,
		GitHub: &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: ts.server.Client()},
	}
	if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("expected pending intent, got %v", err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent == nil || loaded.PublishIntent.Rejected422 {
		t.Fatalf("expected non-Rejected422 pending intent, got %#v err=%v", loaded, err)
	}
	// Simulate a leftover PENDING review created on GitHub during the crashed batch 2.
	ts.mu.Lock()
	ts.failReviewAttempt = 0
	ts.reviews = append(ts.reviews, storedReview{
		ID:       199,
		Body:     sink.PublishMarker(loaded.PublishIntent.ID),
		CommitID: head,
		State:    "PENDING",
	})
	ts.mu.Unlock()

	res, err := Post(ctx, deps, draft.ID, nil, nil)
	if err != nil {
		t.Fatalf("reconcile resume after stale PENDING review without Rejected422 failed: %v", err)
	}
	ts.mu.Lock()
	deleted := append([]int64(nil), ts.deletedReviewIDs...)
	ts.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != 199 {
		t.Fatalf("expected stale PENDING review 199 to be deleted before resume, got deleted=%v", deleted)
	}
	if res.ReviewID == 0 {
		t.Fatalf("expected resumed primary review ID, got %#v", res)
	}
}

type failSecondPostTransport struct {
	base  http.RoundTripper
	mu    sync.Mutex
	posts int
}

func (f *failSecondPostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/reviews") {
		f.mu.Lock()
		f.posts++
		n := f.posts
		f.mu.Unlock()
		if n == 2 {
			// Return a preflight ReviewNotSentError (request never reached GitHub).
			return nil, &gh.ReviewNotSentError{Err: errors.New("dial tcp: connection refused")}
		}
	}
	return f.base.RoundTrip(req)
}

func TestPostPartsPreflightReviewNotSentPreservesPendingIntent(t *testing.T) {
	ctx := context.Background()
	head := strings.Repeat("a", 40)
	ts := newBatchReviewServer(t, head)

	baseClient := ts.server.Client()
	httpClient := &http.Client{Transport: &failSecondPostTransport{base: baseClient.Transport}}

	db := openBookLedger(t)
	draft := savePostTestDraft(t, db, makeRunnerBatchFindings(60))
	deps := Deps{
		Ledger: db,
		GitHub: &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: httpClient},
	}

	_, err := Post(ctx, deps, draft.ID, nil, confirmYes)
	if !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("preflight ReviewNotSentError after part 1 should preserve pending intent, got %v", err)
	}
	if errors.Is(err, ErrPartialAbandon) {
		t.Fatalf("preflight ReviewNotSentError must NOT prematurely finalize partial receipt: %v", err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent == nil || loaded.Posted != nil {
		t.Fatalf("expected open pending intent (not partial receipt), got %#v err=%v", loaded, err)
	}

	// Reconcile with healthy client completes remaining batch + primary review.
	deps.GitHub = &gh.Client{BaseURL: ts.server.URL, Token: "token", HTTP: baseClient}
	res, err := Post(ctx, deps, draft.ID, nil, nil)
	if err != nil || res.ReviewID == 0 {
		t.Fatalf("subsequent reconcile after transient ReviewNotSentError failed: res=%#v err=%v", res, err)
	}
}

func TestReconcileConfirmedPrimaryCleansOnlyItsPendingReviews(t *testing.T) {
	for _, mode := range []string{"first read", "second read", "delete failure", "changed before retry", "temporarily hidden", "lookup denied", "already deleted"} {
		t.Run(mode, func(t *testing.T) {
			head := strings.Repeat("a", 40)
			ts := newBatchReviewServer(t, head)
			st, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			db, err := state.OpenBook(st, nil)
			if err != nil {
				t.Fatal(err)
			}
			d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Language: "en"}
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			_, claim, err := db.ClaimDraft(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := db.BeginPublish(d.ID, claim, store.PublishIntent{Verdict: sink.VerdictApproved})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.ReleaseDraft(d.ID, claim); err != nil {
				t.Fatal(err)
			}
			primary, part := publishMarker(intent.ID), publishPartMarker(intent.ID)
			at := time.Now().UTC()
			ts.reviews = []storedReview{
				{ID: 98, CommitID: head, Body: part, SubmittedAt: at},
				{ID: 99, CommitID: head, Body: "Review: approved\n" + primary, SubmittedAt: at},
				{ID: 100, CommitID: head, Body: primary, State: "PENDING"},
				{ID: 100, CommitID: head, Body: primary, State: "PENDING"}, // overlapping pages
				{ID: 101, CommitID: head, Body: part, State: "PENDING"},
				{ID: 102, CommitID: head, Body: primary, State: "PENDING", Author: "other"},
				{ID: 103, CommitID: head, Body: publishMarker("other"), State: "PENDING"},
				{ID: 104, CommitID: head, Body: primary + "\nquoted", State: "PENDING"},
				{ID: 98, CommitID: head, Body: part, State: "PENDING"}, // stale snapshots of submitted IDs
				{ID: 99, CommitID: head, Body: primary, State: "PENDING"},
			}
			if mode != "first read" {
				ts.hiddenPrimaryReads = 1
			}
			lookup := map[string]int{"temporarily hidden": http.StatusOK, "lookup denied": http.StatusForbidden, "already deleted": http.StatusNotFound}[mode]
			retry := mode == "delete failure" || mode == "changed before retry" || lookup != 0
			if retry {
				ts.failDeleteID = 101
			}
			deps := Deps{Ledger: db, GitHub: &gh.Client{BaseURL: ts.server.URL, HTTP: ts.server.Client(), Token: "test"}}
			if lookup == 0 {
				deps.Config.Labels = store.LabelsConfig{Approved: "approved"}
			}
			result, err := Reconcile(t.Context(), deps, d.ID, intent.ID)
			wantDeletes := []int64{100, 101}
			if retry {
				// Exercise the persisted receipt rather than the in-memory book.
				reopened, openErr := state.OpenBook(st, nil)
				if openErr != nil {
					t.Fatal(openErr)
				}
				db, deps.Ledger = reopened, reopened
				saved, loadErr := db.LoadDraft(d.ID)
				if !errors.Is(err, store.ErrPublishPending) || loadErr != nil || saved.Posted == nil || saved.Posted.ReviewID != 99 ||
					!slices.Equal(saved.Posted.PendingReviewIDs, []int64{101}) || saved.PublishIntent == nil || saved.PublishIntent.ID != intent.ID {
					t.Fatalf("cleanup failure lost primary or retry intent: posted=%+v intent=%+v err=%v load=%v", saved.Posted, saved.PublishIntent, err, loadErr)
				}
				if mode == "delete failure" {
					// A matching login on another numeric account must not
					// authorize cleanup, even with the correct saved IDs.
					foreign := deps
					foreign.GitHub = &gh.Client{BaseURL: ts.server.URL, HTTP: ts.server.Client(), Token: "other-account"}
					blocked, err := Reconcile(t.Context(), foreign, d.ID, intent.ID)
					held, readErr := db.LoadDraft(d.ID)
					ts.mu.Lock()
					deletes := slices.Clone(ts.deletedReviewIDs)
					ts.mu.Unlock()
					if !errors.Is(err, store.ErrPublishPending) || blocked.ReviewID != 99 || blocked.Reconciled || readErr != nil ||
						held.Posted == nil || held.Posted.PublisherID != 77 || !slices.Equal(held.Posted.PendingReviewIDs, []int64{101}) ||
						held.PublishIntent == nil || held.PublishIntent.ID != intent.ID || !slices.Equal(deletes, wantDeletes) {
						t.Fatalf("foreign cleanup changed receipt: result=%+v err=%v deletes=%v", blocked, err, deletes)
					}
				}
				ts.mu.Lock()
				ts.failDeleteID = 0
				// The primary becomes temporarily invisible again. Neither
				// submitted review may be deleted or posted a second time.
				ts.reviews = slices.DeleteFunc(ts.reviews, func(r storedReview) bool { return r.ID == 99 || (r.State == "PENDING" && r.ID == 98) })
				if lookup != 0 {
					ts.hiddenPrimaryReads = 1
					ts.reviewLookupStatus = lookup
				}
				if mode == "already deleted" {
					ts.reviews = slices.DeleteFunc(ts.reviews, func(r storedReview) bool { return r.ID == 101 })
				} else if mode == "changed before retry" {
					for i, r := range ts.reviews {
						if r.ID == 101 {
							ts.reviews[i].Body = publishPartMarker("different")
						}
					}
				} else {
					wantDeletes = append(wantDeletes, 101)
				}
				ts.reviews = append(ts.reviews,
					storedReview{ID: 100, CommitID: head, State: "PENDING", Body: primary}, // stale after successful delete
					storedReview{ID: 105, CommitID: head, State: "PENDING", Body: primary},
					storedReview{ID: 106, CommitID: strings.Repeat("b", 40), State: "PENDING", Body: primary})
				ts.mu.Unlock()
				result, err = Reconcile(t.Context(), deps, d.ID, intent.ID)
				if lookup != 0 && lookup != http.StatusNotFound {
					held, readErr := db.LoadDraft(d.ID)
					if !errors.Is(err, store.ErrPublishPending) || readErr != nil || held.PublishIntent == nil || held.PublishIntent.ID != intent.ID ||
						held.Posted == nil || held.Posted.ReviewID != 99 || !slices.Equal(held.Posted.PendingReviewIDs, []int64{101}) {
						t.Fatalf("lost temporarily hidden cleanup: receipt=%+v intent=%+v err=%v read=%v", held.Posted, held.PublishIntent, err, readErr)
					}
					ts.mu.Lock()
					deletes := slices.Clone(ts.deletedReviewIDs)
					ts.mu.Unlock()
					if !slices.Equal(deletes, []int64{100, 101}) {
						t.Fatalf("deleted without revalidation: %v", deletes)
					}
					result, err = Reconcile(t.Context(), deps, d.ID, intent.ID)
				}
			}
			saved, loadErr := db.LoadDraft(d.ID)
			if err != nil || loadErr != nil || !result.Reconciled || result.ReviewID != 99 || saved.Posted == nil ||
				!slices.Equal(saved.Posted.ReviewIDs, []int64{98, 99}) || len(saved.Posted.PendingReviewIDs) != 0 || saved.PublishIntent != nil {
				t.Fatalf("receipt=%+v result=%+v err=%v load=%v", saved.Posted, result, err, loadErr)
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			wantLabels, wantLookups := []string{"approved"}, 0
			if lookup != 0 {
				wantLabels, wantLookups = nil, 1
			}
			if !slices.Equal(ts.deletedReviewIDs, wantDeletes) || ts.reviewAttempts != 0 || !slices.Equal(ts.addedLabels, wantLabels) || ts.reviewLookups != wantLookups {
				t.Fatalf("deletes=%v want=%v posts=%d labels=%v lookups=%d", ts.deletedReviewIDs, wantDeletes, ts.reviewAttempts, ts.addedLabels, ts.reviewLookups)
			}
		})
	}
}

func TestMissingPendingReviewRequiresVisibleReceipt(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newBatchReviewServer(t, head)
	ts.reviewLookupStatus = http.StatusNotFound
	ts.reviews = []storedReview{{ID: 99, CommitID: head, Author: "other", SubmittedAt: time.Now(), Body: publishMarker("intent")}}
	draft := store.Draft{
		Owner: "o", Repo: "r", Number: 7, HeadSHA: head,
		Posted:        &store.PostRecord{ReviewID: 99, ReviewIDs: []int64{99}, PendingReviewIDs: []int64{101}},
		PublishIntent: &store.PublishIntent{ID: "intent"},
	}
	client := &gh.Client{BaseURL: ts.server.URL, HTTP: ts.server.Client(), Token: "test"}
	_, err := findIntentReviews(t.Context(), client, draft)
	if err == nil {
		t.Fatal("accepted a foreign review as proof of ownership")
	}
	ts.mu.Lock()
	ts.reviews = nil
	ts.mu.Unlock()
	found, err := findIntentReviews(t.Context(), client, draft)
	if err != nil {
		t.Fatal(err)
	}
	remaining, err := found.recheckPending(t.Context(), client, draft, nil)
	if !slices.Equal(remaining, []int64{101}) {
		t.Fatalf("missing receipt cleared cleanup: %v", remaining)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if err == nil || ts.reviewLookups != 0 || len(ts.deletedReviewIDs) > 0 || ts.reviewAttempts != 0 {
		t.Fatalf("unverified receipt: err=%v lookups=%d deletes=%v posts=%d", err, ts.reviewLookups, ts.deletedReviewIDs, ts.reviewAttempts)
	}
}
