package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestValidatePRRequest(t *testing.T) {
	t.Setenv("MARGO_ALLOW_LOCAL_MAGPIE", "")
	if err := ValidatePRRequest(store.Config{}, PRRequest{Model: "magpie/model"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("unauthorized local Magpie selection: %v, want ErrUsage", err)
	}
	local := store.Config{AllowLocalMagpie: true}
	if err := ValidatePRRequest(local, PRRequest{Model: "magpie/model"}); err != nil {
		t.Fatalf("local Magpie selection: %v", err)
	}
	if err := ValidatePRRequest(local, PRRequest{Model: "typo/model"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("unknown local provider error = %v, want ErrUsage", err)
	}
	t.Setenv("MARGO_ALLOW_LOCAL_MAGPIE", "yes")
	if err := ValidatePRRequest(store.Config{}, PRRequest{Model: "magpie/model"}); err != nil {
		t.Fatalf("environment-authorized local Magpie selection: %v", err)
	}
	for _, req := range []PRRequest{
		{Plan: "missing"},
		{Intensity: "extreme"},
		{FSBackend: "invalid"},
		{FSBackend: "auto"},
		{FSBackend: "worktree"},
		{Timeout: "not-a-duration"},
		{Timeout: "-1s"},
		{Model: "provider/"},
	} {
		if err := ValidatePRRequest(store.Config{}, req); !errors.Is(err, ErrUsage) {
			t.Fatalf("ValidatePRRequest(%#v) error %v", req, err)
		}
	}
	for _, backend := range []string{"local", "git-tree", "layerfs", "layerfs-strict"} {
		if err := ValidatePRRequest(store.Config{}, PRRequest{FSBackend: backend}); err != nil {
			t.Fatalf("ValidatePRRequest(%q) error %v", backend, err)
		}
	}
	if err := ValidatePRRequest(store.Config{}, PRRequest{Intensity: store.IntensityHeavy}); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePRRequest(store.Config{Plan: "groups"}, PRRequest{}); err != nil {
		t.Fatal(err)
	}
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "known"}}}
	if err := ValidatePRRequest(cfg, PRRequest{Model: "typo/model"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("unknown provider error = %v, want ErrUsage", err)
	}
	for _, model := range []string{"known/model", "//vendor/model", "bare"} {
		if err := ValidatePRRequest(cfg, PRRequest{Model: model}); err != nil {
			t.Errorf("valid selection %q: %v", model, err)
		}
	}
}

func TestValidatePRRequestSavedModel(t *testing.T) {
	req := PRRequest{Owner: "o", Repo: "r"}
	cfg := store.Config{Model: "typo/global", AllowLocalMagpie: true}
	if err := ValidatePRRequest(cfg, req); !errors.Is(err, ErrUsage) {
		t.Fatalf("invalid global model: %v", err)
	}
	cfg.People = []store.PersonConfig{{Login: "alice", Model: "magpie/model"}}
	if err := ValidatePRRequest(cfg, req); err != nil {
		t.Fatalf("global model may be overridden after fetching the author: %v", err)
	}
	cfg.Repos = []store.RepoConfig{{Name: "o/r", Model: "typo/repo"}}
	if err := ValidatePRRequest(cfg, req); !errors.Is(err, ErrUsage) {
		t.Fatalf("invalid repo model: %v", err)
	}
	req.Model = "magpie/model"
	if err := ValidatePRRequest(cfg, req); err != nil {
		t.Fatalf("valid flag overrides repo model: %v", err)
	}
}

func withMarkPostedHooks(t *testing.T, hook func(l Ledger, id, token string, record store.PostRecord, entries []store.PRFinding, missingComments bool) error) {
	t.Helper()
	oldHook := finishPublish
	oldDelay := markPostedRetryDelay
	finishPublish = hook
	markPostedRetryDelay = time.Millisecond
	t.Cleanup(func() {
		finishPublish = oldHook
		markPostedRetryDelay = oldDelay
	})
}

type failCancelOnceLedger struct {
	testLedger
	failed bool
}

func (l *failCancelOnceLedger) CancelPublish(id, token, publishID string) error {
	if !l.failed {
		l.failed = true
		return errors.New("injected cancel failure")
	}
	return l.testLedger.CancelPublish(id, token, publishID)
}

func TestPostMarkDraftPostedRetriesThenSucceeds(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostMarkDraftPostedRetriesThenSucceedsBody(t, lf)
		})
	}
}

func testPostMarkDraftPostedRetriesThenSucceedsBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	attempts := 0
	withMarkPostedHooks(t, func(l Ledger, id, token string, record store.PostRecord, entries []store.PRFinding, missingComments bool) error {
		attempts++
		if attempts < 3 {
			return errors.New("injected mark failure")
		}
		return l.FinishPublish(id, token, record, entries, missingComments)
	})
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if result.ReviewID != 123 || attempts != 3 {
		t.Fatalf("result %#v attempts %d", result, attempts)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted {
		t.Fatalf("status %q", loaded.Status)
	}
}

func TestPostMarkDraftPostedFailureAllowsImmediateReconciliation(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostMarkDraftPostedFailureAllowsImmediateReconciliationBody(t, lf)
		})
	}
}

func testPostMarkDraftPostedFailureAllowsImmediateReconciliationBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	attempts := 0
	withMarkPostedHooks(t, func(Ledger, string, string, store.PostRecord, []store.PRFinding, bool) error {
		attempts++
		return errors.New("injected mark failure")
	})
	_, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err == nil || !strings.Contains(err.Error(), "review was posted at https://example.test/review/123") {
		t.Fatalf("error %v", err)
	}
	if attempts != 4 {
		t.Fatalf("attempts %d, want initial try plus 3 retries", attempts)
	}
	finishPublish = func(l Ledger, id, token string, record store.PostRecord, entries []store.PRFinding, keepIntent bool) error {
		return l.FinishPublish(id, token, record, entries, keepIntent)
	}
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, nil)
	if err != nil || result.ReviewID != 123 {
		t.Fatalf("immediate recovery: %#v, %v", result, err)
	}
	_, posts := ts.counts()
	if posts != 1 {
		t.Fatalf("posts %d", posts)
	}
}

func TestPostLostResponseReconcilesOnlyAfterRemoteMatch(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostLostResponseReconcilesOnlyAfterRemoteMatchBody(t, lf)
		})
	}
}

func testPostLostResponseReconcilesOnlyAfterRemoteMatchBody(t *testing.T, lf ledgerFactory) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.loseReviewResponse = true
	ts.hideSubmittedReview = true
	db := lf.open(t)
	dropped := postTestFinding()
	dropped.ID = "drop-me"
	draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding(), dropped})
	deps := postDeps(db, ts)
	_, err := Post(context.Background(), deps, draft.ID, []string{dropped.ID}, confirmYes)
	if !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("lost response: %v", err)
	}
	pending, err := db.LoadDraft(draft.ID)
	if err != nil || pending.PublishIntent == nil || pending.Posted != nil {
		t.Fatalf("pending draft: %#v, %v", pending, err)
	}
	if err := db.DiscardDraft(draft.ID); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("discard pending intent: %v", err)
	}
	savePostTestDraft(t, db, nil)
	_, err = Post(context.Background(), deps, draft.ID, nil, nil)
	if !errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "no matching submitted review") {
		t.Fatalf("missing review: %v", err)
	}
	ts.mu.Lock()
	ts.hideSubmittedReview = false
	ts.mu.Unlock()
	if _, err := Post(context.Background(), deps, draft.ID, []string{}, confirmYes); !errors.Is(err, store.ErrPublishPending) ||
		!strings.Contains(err.Error(), "cannot change exclusions") {
		t.Fatalf("explicit drops on a pending intent: %v", err)
	}
	result, err := Post(context.Background(), deps, draft.ID, nil, nil)
	if err != nil || result.ReviewID != 123 || !result.Reconciled {
		t.Fatalf("reconciliation result %#v, %v", result, err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.Posted == nil || loaded.PublishIntent != nil ||
		loaded.Posted.PublishID != pending.PublishIntent.ID || len(loaded.Posted.Dropped) != 1 || loaded.Posted.Dropped[0] != dropped.ID {
		t.Fatalf("recovered receipt: %#v, %v", loaded, err)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil || len(rows) != 2 || rows[0].Status != store.PRFindingDismissed || rows[1].CommentID != 501 {
		t.Fatalf("recovered ledger: %#v, %v", rows, err)
	}
	if gets, posts := ts.counts(); gets != 1 || posts != 1 {
		t.Fatalf("got %d PR lookups and %d review submissions", gets, posts)
	}
}

func TestReconcileKeepsPublishedRecheckSnapshot(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testReconcileKeepsPublishedRecheckSnapshotBody(t, lf)
		})
	}
}

func testReconcileKeepsPublishedRecheckSnapshotBody(t *testing.T, lf ledgerFactory) {
	ctx := context.Background()
	db := lf.open(t)
	draft := savePostTestDraft(t, db, nil)
	prior := postTestFinding()
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: prior, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	ts := newPostTestServer(t, draft.HeadSHA, "open")
	ts.loseReviewResponse = true
	deps := postDeps(db, ts)
	if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("lost response: %v", err)
	}
	pending, err := db.LoadDraft(draft.ID)
	if err != nil || pending.PublishIntent == nil {
		t.Fatalf("load intent: %#v, %v", pending.PublishIntent, err)
	}
	if err := db.SetPRFindingStatus("o/r", 7, prior.ID, finding.RecheckResolved, draft.HeadSHA); err != nil {
		t.Fatal(err)
	}
	var payload gh.ReviewRequest
	if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	body, marked := strings.CutSuffix(payload.Body, "\n\n"+publishMarker(pending.PublishIntent.ID))
	if !marked || !strings.Contains(body, "#discussion_r42") {
		t.Fatalf("original body missing blocker link or marker: %s", payload.Body)
	}
	if result, err := Reconcile(ctx, deps, draft.ID, pending.PublishIntent.ID); err != nil || !result.Reconciled {
		t.Fatalf("reconcile: %#v, %v", result, err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.Posted == nil || loaded.Posted.RecheckCommentIDs[prior.ID] != 42 {
		t.Fatalf("reconciled receipt missing recheck snapshot: %#v, %v", loaded.Posted, err)
	}
	preview, err := PreviewDraftReview(db, loaded, nil)
	if err != nil || strings.TrimSpace(preview.Body) != body {
		t.Fatalf("reconciled review differs from original: %#v, %v", preview, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("review POSTs: %d", posts)
	}
}

func TestReconcileKeepsForeignMarkerPendingAfterAccountSwitch(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testReconcileKeepsForeignMarkerPendingAfterAccountSwitchBody(t, lf)
		})
	}
}

func testReconcileKeepsForeignMarkerPendingAfterAccountSwitchBody(t *testing.T, lf ledgerFactory) {
	for _, flag := range []string{"unknown", "rejected 422", "rejected without review"} {
		t.Run(flag, func(t *testing.T) {
			ctx := context.Background()
			db := lf.open(t)
			draft := savePostTestDraft(t, db, nil)
			ts := newPostTestServer(t, draft.HeadSHA, "open")
			ts.loseReviewResponse = true
			deps := postDeps(db, ts)
			if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("lost response: %v", err)
			}
			pending, token, err := db.ClaimDraft(draft.ID)
			if err != nil || pending.PublishIntent == nil {
				t.Fatalf("claim pending draft: %#v, %v", pending.PublishIntent, err)
			}
			id := pending.PublishIntent.ID
			switch flag {
			case "rejected 422":
				err = db.MarkPublishRejected422(draft.ID, token, id)
			case "rejected without review":
				err = db.MarkPublishRejectedWithoutReview(draft.ID, token, id)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := db.ReleaseDraft(draft.ID, token); err != nil {
				t.Fatal(err)
			}
			ts.mu.Lock()
			ts.currentLogin = "another-account"
			ts.mu.Unlock()
			if result, err := Reconcile(ctx, deps, draft.ID, id); !errors.Is(err, store.ErrPublishPending) || result.ReviewID != 0 ||
				!strings.Contains(err.Error(), "original publishing account") {
				t.Fatalf("foreign marker: %#v, %v", result, err)
			}
			ts.mu.Lock()
			ts.currentLogin = ""
			ts.mu.Unlock()
			if result, err := Reconcile(ctx, deps, draft.ID, id); err != nil || result.ReviewID != 123 || !result.Reconciled {
				t.Fatalf("original account did not recover receipt: %#v, %v", result, err)
			}
			if _, posts := ts.counts(); posts != 1 {
				t.Fatalf("review POSTs: %d", posts)
			}
		})
	}
}

func TestPostLostResponseAcceptsSameDropSet(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostLostResponseAcceptsSameDropSetBody(t, lf)
		})
	}
}

func testPostLostResponseAcceptsSameDropSetBody(t *testing.T, lf ledgerFactory) {
	ctx := context.Background()
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.loseReviewResponse = true
	db := lf.open(t)
	first, second := postTestFinding(), postTestFinding()
	first.ID, second.ID = "first-drop", "second-drop"
	draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding(), first, second})
	deps := postDeps(db, ts)
	drops := []string{first.ID, second.ID}
	if _, err := Post(ctx, deps, draft.ID, drops, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("lost response: %v", err)
	}
	if _, err := Post(ctx, deps, draft.ID, []string{first.ID, first.ID}, confirmYes); !errors.Is(err, store.ErrPublishPending) ||
		!strings.Contains(err.Error(), "cannot change exclusions") {
		t.Fatalf("different drop set: %v", err)
	}
	result, err := Post(ctx, deps, draft.ID, []string{second.ID, first.ID, second.ID}, func(store.Draft, string) bool {
		t.Error("reconciliation unexpectedly requested confirmation for a new review")
		return false
	})
	if err != nil || result.ReviewID != 123 || !result.Reconciled {
		t.Fatalf("same drop set should recover the original review: %#v, %v", result, err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.Posted == nil || !slices.Equal(loaded.Posted.Dropped, drops) || loaded.PublishIntent != nil {
		t.Fatalf("recovered receipt should preserve the original exclusions: %#v, %v", loaded, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("got %d review submissions, want 1", posts)
	}
}

func TestPostPendingDraftBlocksReplacementForSameHead(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostPendingDraftBlocksReplacementForSameHeadBody(t, lf)
		})
	}
}

func testPostPendingDraftBlocksReplacementForSameHeadBody(t *testing.T, lf ledgerFactory) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.loseReviewResponse = true
	db := lf.open(t)
	original := savePostTestDraft(t, db, nil)
	deps := postDeps(db, ts)
	if _, err := Post(context.Background(), deps, original.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("lost response: %v", err)
	}
	replacement := savePostTestDraft(t, db, nil)
	loaded, err := db.LoadDraft(original.ID)
	if err != nil || loaded.Status != store.DraftOpen {
		t.Errorf("the known pending draft should not be superseded: %q, %v", loaded.Status, err)
	}
	if _, err := Post(context.Background(), deps, replacement.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), original.ID) {
		t.Errorf("replacement did not direct recovery to original draft: %v", err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Errorf("expected one submission, got %d", posts)
	}
	if err := db.MarkPRDraftsStale(original.Owner, original.Repo, original.Number); err != nil {
		t.Fatal(err)
	}
	loaded, err = db.LoadDraft(original.ID)
	if err != nil || loaded.Status != store.DraftOpen {
		t.Errorf("closing the PR should not hide its pending review: %q, %v", loaded.Status, err)
	}
}

func TestPostReconciliationPreservesSentVerdict(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostReconciliationPreservesSentVerdictBody(t, lf)
		})
	}
}

func testPostReconciliationPreservesSentVerdictBody(t *testing.T, lf ledgerFactory) {
	ctx := context.Background()
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.loseReviewResponse = true
	db := lf.open(t)
	draft := savePostTestDraft(t, db, nil)
	prior := postTestFinding()
	prior.Severity = finding.SeverityError
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: prior, Status: store.PRFindingOpen}}); err != nil {
		t.Fatal(err)
	}
	deps := postDeps(db, ts)
	if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("lost response: %v", err)
	}
	var sent struct{ Body string }
	if err := json.Unmarshal(ts.requestPayload(), &sent); err != nil || !strings.Contains(sent.Body, "\nReview: changes-requested\n") {
		t.Fatalf("review did not carry the expected verdict: %q, %v", sent.Body, err)
	}
	if err := db.SetPRFindingStatus("o/r", 7, prior.ID, store.PRFindingResolved, draft.HeadSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := Post(ctx, deps, draft.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.Posted == nil || loaded.Posted.Verdict != "changes-requested" {
		t.Fatalf("receipt lost the published verdict: %#v, %v", loaded.Posted, err)
	}
}

func TestPostDefinitiveRejectionAllowsFreshSubmission(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostDefinitiveRejectionAllowsFreshSubmissionBody(t, lf)
		})
	}
}

func testPostDefinitiveRejectionAllowsFreshSubmissionBody(t *testing.T, lf ledgerFactory) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusForbidden, http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.rejectReviewStatus = status
			db := lf.open(t)
			draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			deps := postDeps(db, ts)
			initial, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
			if status == http.StatusUnprocessableEntity {
				if !errors.Is(err, ErrRefused) || initial.ReviewID != 0 || !strings.Contains(err.Error(), "no review was sent") {
					t.Fatalf("422 cleanup should report rejection without posting: %#v, %v", initial, err)
				}
			} else if err == nil || errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("definitive rejection should not be ambiguous: %v", err)
			}
			ts.mu.Lock()
			lookups := ts.reviewLookups
			ts.mu.Unlock()
			if status == http.StatusUnprocessableEntity && lookups != 2 {
				t.Fatalf("422 should check both pages for a leftover review, got %d requests", lookups)
			}
			loaded, err := db.LoadDraft(draft.ID)
			if err != nil || loaded.PublishIntent != nil || loaded.Posted != nil || loaded.Status != store.DraftOpen {
				t.Fatalf("rejected draft: %#v, %v", loaded, err)
			}
			ts.mu.Lock()
			ts.rejectReviewStatus = 0
			ts.mu.Unlock()
			result, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
			if err != nil || result.ReviewID != 123 {
				t.Fatalf("fresh submission result %#v, %v", result, err)
			}
			if _, posts := ts.counts(); posts != 2 {
				t.Fatalf("posts %d", posts)
			}
		})
	}
}

func TestPostRateLimitKeepsIntentForMarkerRecovery(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostRateLimitKeepsIntentForMarkerRecoveryBody(t, lf)
		})
	}
}

func testPostRateLimitKeepsIntentForMarkerRecoveryBody(t *testing.T, lf ledgerFactory) {
	for _, tc := range []struct {
		name   string
		status int
		abuse  bool
	}{{"429", http.StatusTooManyRequests, false}, {"403 with retry header", http.StatusForbidden, false}, {"403 abuse detection", http.StatusForbidden, true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.rejectReviewStatus, ts.rateLimitReview, ts.abuseLimitReview = tc.status, true, tc.abuse
			ts.overlapReviewPages = true
			db := lf.open(t)
			draft := savePostTestDraft(t, db, nil)
			deps := postDeps(db, ts)
			if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("rate limit should leave intent pending: %v", err)
			}
			ts.mu.Lock()
			ts.currentLogin = "another-account"
			ts.mu.Unlock()
			if result, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) ||
				result.ReviewID != 0 || !strings.Contains(err.Error(), "original publishing account") {
				t.Fatalf("account switch should not clear or adopt the receipt: %#v, %v", result, err)
			}
			ts.mu.Lock()
			ts.currentLogin = ""
			ts.mu.Unlock()
			if result, err := Post(ctx, deps, draft.ID, nil, confirmYes); err != nil || result.ReviewID != 123 || !result.Reconciled {
				t.Fatalf("own receipt should win over foreign marker copies on overlapping pages: %#v, %v", result, err)
			}
			if _, posts := ts.counts(); posts != 1 {
				t.Fatalf("review POSTs: %d", posts)
			}
		})
	}
}

func TestPostIdentityRateLimitClearsUnsentIntent(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostIdentityRateLimitClearsUnsentIntentBody(t, lf)
		})
	}
}

func testPostIdentityRateLimitClearsUnsentIntentBody(t *testing.T, lf ledgerFactory) {
	ctx := context.Background()
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.rateLimitIdentity = true
	db := lf.open(t)
	draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	deps := postDeps(db, ts)
	deps.GitHub.User = "Margo"
	drops := []string{draft.Findings[0].ID}
	result, err := Post(ctx, deps, draft.ID, drops, confirmYes)
	var notSent *gh.ReviewNotSentError
	if errors.Is(err, store.ErrPublishPending) || !errors.As(err, &notSent) || result.ReviewAttempted {
		t.Fatalf("preflight rate limit should be known unsent: %#v, %v", result, err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent != nil || !slices.Equal(loaded.RetryDrops, drops) {
		t.Fatalf("unsent intent not cleared or drops lost: %#v, %v", loaded, err)
	}
	if _, posts := ts.counts(); posts != 0 {
		t.Fatalf("post reached GitHub during preflight: %d", posts)
	}
	ts.mu.Lock()
	ts.rateLimitIdentity = false
	ts.mu.Unlock()
	result, err = Post(ctx, deps, draft.ID, nil, confirmYes)
	if err != nil || result.ReviewID != 123 || result.Reconciled {
		t.Fatalf("fresh retry after preflight rate limit: %#v, %v", result, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("review POSTs: %d", posts)
	}
}

func TestReconcileRateLimitRequiresCompleteMarkerSearchBeforeClearing(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testReconcileRateLimitRequiresCompleteMarkerSearchBeforeClearingBody(t, lf)
		})
	}
}

func testReconcileRateLimitRequiresCompleteMarkerSearchBeforeClearingBody(t *testing.T, lf ledgerFactory) {
	original := markPublishRateLimited
	t.Cleanup(func() { markPublishRateLimited = original })
	attempts := 0
	markPublishRateLimited = func(l Ledger, id, token, publishID string) error {
		attempts++
		if attempts == 1 {
			return errors.New("injected rate-limit write failure")
		}
		return original(l, id, token, publishID)
	}
	ctx := context.Background()
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.rejectReviewStatus, ts.rateLimitReview = http.StatusTooManyRequests, true
	ts.hideSubmittedReview = true
	ts.reviewListError = true
	db := lf.open(t)
	draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	deps := postDeps(db, ts)
	drops := []string{draft.Findings[0].ID}
	if _, err := Post(ctx, deps, draft.ID, drops, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("rate-limited post: %v", err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent == nil || !loaded.PublishIntent.RateLimited {
		t.Fatalf("rate limit not persisted: %#v, %v", loaded.PublishIntent, err)
	}
	if attempts != 2 {
		t.Fatalf("rate-limit write attempts = %d, want 2", attempts)
	}
	intentID := loaded.PublishIntent.ID
	if _, err := Reconcile(ctx, deps, draft.ID, intentID); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("failed listing must keep intent: %v", err)
	}
	ts.mu.Lock()
	ts.reviewListError = false
	ts.pendingReview = ts.payload
	ts.pendingWithoutHead = true
	ts.mu.Unlock()
	if _, err := Reconcile(ctx, deps, draft.ID, intentID); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("pending marker without a commit must keep intent: %v", err)
	}
	ts.mu.Lock()
	if len(ts.pendingReview) == 0 {
		t.Error("rate-limited recovery deleted the pending review")
	}
	ts.pendingReview = nil
	ts.mu.Unlock()
	result, err := Reconcile(ctx, deps, draft.ID, intentID)
	if err != nil || result.ReviewID != 0 || result.Reconciled || len(result.Warnings) != 1 ||
		!strings.Contains(result.Warnings[0], "no matching review found after rate limiting") {
		t.Fatalf("completed no-match reconciliation: %#v, %v", result, err)
	}
	loaded, err = db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent != nil || !slices.Equal(loaded.RetryDrops, drops) {
		t.Fatalf("cleanup did not preserve drops: intent=%#v drops=%v err=%v", loaded.PublishIntent, loaded.RetryDrops, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("review POSTs: %d", posts)
	}
}

type postTestTransport func(*http.Request) (*http.Response, error)

func (t postTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return t(req) }

func TestPostIncompleteRejectionPreservesStatus(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostIncompleteRejectionPreservesStatusBody(t, lf)
		})
	}
}

func testPostIncompleteRejectionPreservesStatusBody(t *testing.T, lf ledgerFactory) {
	for _, tc := range []struct {
		status int
		large  bool
	}{{http.StatusMovedPermanently, false}, {http.StatusForbidden, true}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.rejectReviewStatus = tc.status
			ts.truncateReviewBody, ts.oversizeReviewBody = !tc.large, tc.large
			db := lf.open(t)
			draft := savePostTestDraft(t, db, nil)
			deps := postDeps(db, ts)
			deps.GitHub.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			_, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
			var apiErr *gh.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != tc.status || errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("expected definitive HTTP %d rejection: %v", tc.status, err)
			}
			if err := db.DiscardDraft(draft.ID); err != nil {
				t.Fatalf("rejected draft should be discardable: %v", err)
			}
		})
	}
}

func TestReconcileRetriesFailedDefinitiveRejectionCleanup(t *testing.T) {
	ctx := context.Background()
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.rejectReviewStatus = http.StatusForbidden
	db := &failCancelOnceLedger{testLedger: openPostTestDB(t)}
	draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	drops := []string{draft.Findings[0].ID}
	deps := postDeps(db, ts)
	if _, err := Post(ctx, deps, draft.ID, drops, confirmYes); !errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "injected cancel failure") {
		t.Fatalf("failed cleanup: %v", err)
	}
	pending, err := db.LoadDraft(draft.ID)
	if err != nil || pending.PublishIntent == nil || !pending.PublishIntent.RejectedWithoutReview {
		t.Fatalf("rejection not saved before cancellation: %#v, %v", pending.PublishIntent, err)
	}
	result, err := Reconcile(ctx, deps, draft.ID, pending.PublishIntent.ID)
	if err != nil || result.ReviewID != 0 || len(result.Warnings) != 1 {
		t.Fatalf("recovery should clear the intent without posting: %#v, %v", result, err)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent != nil || loaded.Posted != nil {
		t.Fatalf("rejected draft should have neither intent nor receipt: %#v, %v", loaded, err)
	}
	if !slices.Equal(loaded.RetryDrops, drops) {
		t.Fatalf("cleanup lost the exclusions: got %v, want %v", loaded.RetryDrops, drops)
	}
	if !strings.Contains(result.Warnings[0], "with the saved exclusions") {
		t.Fatalf("cleanup did not explain that exclusions were saved: %q", result.Warnings[0])
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("got %d review submissions, want 1", posts)
	}
	ts.mu.Lock()
	ts.rejectReviewStatus = 0
	ts.mu.Unlock()
	if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); err != nil {
		t.Fatalf("fresh confirmed publish: %v", err)
	}
	loaded, err = db.LoadDraft(draft.ID)
	if err != nil || loaded.Posted == nil || !slices.Equal(loaded.Posted.Dropped, drops) {
		t.Fatalf("fresh publish did not use saved exclusions: %#v, %v", loaded.Posted, err)
	}
}

func TestPost422KeepsIntentForReviewOnDifferentHead(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPost422KeepsIntentForReviewOnDifferentHeadBody(t, lf)
		})
	}
}

func testPost422KeepsIntentForReviewOnDifferentHeadBody(t *testing.T, lf ledgerFactory) {
	for _, state := range []string{"pending", "submitted"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.rejectReviewStatus = http.StatusUnprocessableEntity
			ts.leavePendingReview = true
			ts.listedReviewCommit = strings.Repeat("b", 40)
			db := lf.open(t)
			draft := savePostTestDraft(t, db, nil)
			deps := postDeps(db, ts)
			if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "missing or different commit") {
				t.Fatalf("wrong-head pending review should keep the intent: %v", err)
			}
			pending, err := db.LoadDraft(draft.ID)
			if err != nil || pending.PublishIntent == nil {
				t.Fatalf("lost the intent: %#v, %v", pending.PublishIntent, err)
			}
			ts.mu.Lock()
			wrongReview := "GitHub review 125"
			if state == "submitted" {
				ts.payload, ts.pendingReview = ts.pendingReview, nil
				ts.omitPendingListItem = true
				wrongReview = "GitHub review 123"
			}
			ts.mu.Unlock()
			if _, err := Reconcile(ctx, deps, draft.ID, pending.PublishIntent.ID); !errors.Is(err, store.ErrPublishPending) ||
				!strings.Contains(err.Error(), wrongReview) || !strings.Contains(err.Error(), "missing or different commit") {
				t.Fatalf("wrong-head %s review should keep the intent: %v", state, err)
			}
			loaded, err := db.LoadDraft(draft.ID)
			if err != nil || loaded.PublishIntent == nil || loaded.Posted != nil {
				t.Fatalf("conflicting review was adopted or the intent cleared: %#v, %v", loaded, err)
			}
			ts.mu.Lock()
			leftover := len(ts.pendingReview) > 0
			ts.mu.Unlock()
			if _, posts := ts.counts(); posts != 1 || (state == "pending" && !leftover) {
				t.Fatalf("unexpected remote mutation: posts=%d pending=%v", posts, leftover)
			}
		})
	}
}

func TestPostDialFailureClearsUnsentIntent(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostDialFailureClearsUnsentIntentBody(t, lf)
		})
	}
}

func testPostDialFailureClearsUnsentIntentBody(t *testing.T, lf ledgerFactory) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	db := lf.open(t)
	draft := savePostTestDraft(t, db, nil)
	deps := postDeps(db, ts)
	transport := ts.server.Client().Transport
	deps.GitHub.HTTP = &http.Client{Transport: postTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("test connection refused")}
		}
		return transport.RoundTrip(req)
	})}
	result, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
	var notSent *gh.ReviewNotSentError
	if !errors.As(err, &notSent) || errors.Is(err, store.ErrPublishPending) || result.ReviewAttempted {
		t.Fatalf("dial failure: %#v, %v", result, err)
	}
	if err := db.DiscardDraft(draft.ID); err != nil {
		t.Fatalf("unsent draft should be discardable: %v", err)
	}
}

func TestPostTruncatedSuccessStaysPending(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostTruncatedSuccessStaysPendingBody(t, lf)
		})
	}
}

func testPostTruncatedSuccessStaysPendingBody(t *testing.T, lf ledgerFactory) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.truncateReviewBody = true
	db := lf.open(t)
	draft := savePostTestDraft(t, db, nil)
	deps := postDeps(db, ts)
	if _, err := Post(context.Background(), deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("truncated success should require reconciliation: %v", err)
	}
	if result, err := Post(context.Background(), deps, draft.ID, nil, confirmYes); err != nil || result.ReviewID != 123 {
		t.Fatalf("reconciliation: %#v, %v", result, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("got %d review requests, want 1", posts)
	}
}

func TestPost422WithLeftoverPendingReview(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPost422WithLeftoverPendingReviewBody(t, lf)
		})
	}
}

func testPost422WithLeftoverPendingReviewBody(t *testing.T, lf ledgerFactory) {
	for _, tc := range []struct {
		name            string
		listError       bool
		deleteError     bool
		deletedByHand   bool
		submittedByHand bool
		reconcileOnly   bool
		overrideDrops   bool
		pendingNoHead   bool
		truncated       bool
		overlapPages    bool
	}{
		{name: "deleted before retry"},
		{name: "truncated 422 response", truncated: true},
		{name: "null pending commit", pendingNoHead: true},
		{name: "same pending review on both pages", overlapPages: true},
		{name: "null pending commit with failed deletion", pendingNoHead: true, deleteError: true},
		{name: "listing failed", listError: true},
		{name: "deletion failed", deleteError: true},
		{name: "deleted by hand", deleteError: true, deletedByHand: true},
		{name: "submitted by hand", listError: true, submittedByHand: true},
		{name: "reconcile-only cleanup", deleteError: true, reconcileOnly: true},
		{name: "fresh publish overrides saved drops", overrideDrops: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.rejectReviewStatus = http.StatusUnprocessableEntity
			ts.truncateReviewBody = tc.truncated
			ts.leavePendingReview = true
			ts.pendingWithoutHead = tc.pendingNoHead
			ts.overlapReviewPages = tc.overlapPages
			ts.reviewListError = tc.listError
			ts.reviewDeleteError = tc.deleteError
			db := lf.open(t)
			draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			deps := postDeps(db, ts)
			wantPending := tc.listError || tc.deleteError
			var drops []string
			if !tc.submittedByHand {
				drops = []string{draft.Findings[0].ID}
			}
			initial, err := Post(context.Background(), deps, draft.ID, drops, confirmYes)
			if wantPending && (!errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "422") || !strings.Contains(err.Error(), " --reconcile ")) {
				t.Fatalf("422 result: %v", err)
			}
			if !wantPending && (!errors.Is(err, ErrRefused) || initial.ReviewID != 0 || !strings.Contains(err.Error(), "no review was sent")) {
				t.Fatalf("422 cleanup result: %#v, %v", initial, err)
			}
			loaded, err := db.LoadDraft(draft.ID)
			if err != nil || (loaded.PublishIntent != nil) != wantPending || loaded.Posted != nil {
				t.Fatalf("draft after rejection: %#v, %v", loaded, err)
			}
			if wantPending && !loaded.PublishIntent.Rejected422 {
				t.Fatal("pending intent did not retain the 422 rejection")
			}
			ts.mu.Lock()
			leftover := len(ts.pendingReview) != 0
			ts.rejectReviewStatus = 0
			ts.truncateReviewBody = false
			ts.reviewListError = false
			ts.reviewDeleteError = false
			if tc.submittedByHand {
				ts.payload = ts.pendingReview
			}
			if tc.deletedByHand || tc.submittedByHand {
				ts.pendingReview = nil
			}
			ts.mu.Unlock()
			if leftover != wantPending {
				t.Errorf("leftover pending review = %v, want %v", leftover, wantPending)
			}
			var result PostResult
			var override []string
			if tc.overrideDrops {
				override = []string{}
			}
			if tc.reconcileOnly {
				result, err = Reconcile(context.Background(), deps, draft.ID, loaded.PublishIntent.ID)
			} else {
				result, err = Post(context.Background(), deps, draft.ID, override, confirmYes)
			}
			_, posts := ts.counts()
			if wantPending {
				if tc.submittedByHand {
					if err != nil || result.ReviewID != 123 || posts != 1 {
						t.Fatalf("retry should reconcile a submitted review: %#v, %d posts, %v", result, posts, err)
					}
				} else {
					if err != nil || result.ReviewID != 0 || posts != 1 || len(result.Warnings) != 1 {
						t.Errorf("cleanup should succeed without posting: %#v, %d posts, %v", result, posts, err)
					} else if !strings.Contains(result.Warnings[0], "margo post "+draft.ID+" to preview and confirm") || strings.Contains(result.Warnings[0], "--yes") {
						t.Errorf("retry hint should ask for confirmation: %q", result.Warnings[0])
					}
				}
				loaded, err = db.LoadDraft(draft.ID)
				if err != nil || loaded.PublishIntent != nil || (loaded.Posted != nil) != tc.submittedByHand {
					t.Errorf("intent not resolved after retry: %#v, %v", loaded.PublishIntent, err)
				}
				ts.mu.Lock()
				leftover = len(ts.pendingReview) != 0
				ts.mu.Unlock()
				if leftover {
					t.Error("retry left the pending GitHub review behind")
				}
				if !tc.submittedByHand {
					if !slices.Equal(loaded.RetryDrops, drops) {
						t.Fatalf("cleanup lost the original drops: %v", loaded.RetryDrops)
					}
					result, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
					if err != nil || result.ReviewID != 123 {
						t.Fatalf("fresh submission after retry cleanup: %#v, %v", result, err)
					}
					loaded, err := db.LoadDraft(draft.ID)
					if err != nil || loaded.Posted == nil || !slices.Equal(loaded.Posted.Dropped, drops) {
						t.Fatalf("fresh submission lost the original drops: %#v, %v", loaded.Posted, err)
					}
				}
			} else if err != nil || result.ReviewID != 123 || posts != 2 {
				t.Fatalf("fresh submission after cleanup: %#v, %d posts, %v", result, posts, err)
			} else {
				loaded, err := db.LoadDraft(draft.ID)
				if tc.overrideDrops {
					drops = override
				}
				if err != nil || loaded.Posted == nil || !slices.Equal(loaded.Posted.Dropped, drops) {
					t.Fatalf("fresh submission lost the original drops: %#v, %v", loaded.Posted, err)
				}
			}
		})
	}
}

func TestPostIdentityRejectionBeforeSubmissionClearsIntent(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostIdentityRejectionBeforeSubmissionClearsIntentBody(t, lf)
		})
	}
}

func testPostIdentityRejectionBeforeSubmissionClearsIntentBody(t *testing.T, lf ledgerFactory) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	db := lf.open(t)
	draft := savePostTestDraft(t, db, nil)
	deps := postDeps(db, ts)
	deps.GitHub.User = "wrong-account"
	_, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
	if err == nil || errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "refusing to write as the wrong account") {
		t.Fatalf("preflight error: %v", err)
	}
	if _, posts := ts.counts(); posts != 0 {
		t.Fatalf("preflight must not send the review: %d", posts)
	}
	loaded, err := db.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent != nil {
		t.Fatalf("intent persisted after preflight rejection: %#v, %v", loaded.PublishIntent, err)
	}
	if err := db.DiscardDraft(draft.ID); err != nil {
		t.Fatal(err)
	}
}

func TestPostReconcilesWithGitHubAppInstallationAuth(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostReconcilesWithGitHubAppInstallationAuthBody(t, lf)
		})
	}
}

func testPostReconcilesWithGitHubAppInstallationAuthBody(t *testing.T, lf ledgerFactory) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.installationAuth = true
	ts.loseReviewResponse = true
	db := lf.open(t)
	draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	deps := postDeps(db, ts)
	if _, err := Post(context.Background(), deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("lost response: %v", err)
	}
	if result, err := Post(context.Background(), deps, draft.ID, nil, nil); err != nil || result.ReviewID != 123 {
		t.Fatalf("installation reconciliation result %#v, %v", result, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("posts %d", posts)
	}
}

func TestPostRecoveryOrdersFindingUpdatesByGitHubSubmissionTime(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostRecoveryOrdersFindingUpdatesByGitHubSubmissionTimeBody(t, lf)
		})
	}
}

func testPostRecoveryOrdersFindingUpdatesByGitHubSubmissionTimeBody(t *testing.T, lf ledgerFactory) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.submittedAt = time.Unix(1_700_000_000, 0)
	db := lf.open(t)
	f := postTestFinding()
	older := savePostTestDraft(t, db, []finding.Finding{f})
	deps := postDeps(db, ts)
	if _, err := Post(context.Background(), deps, older.ID, nil, confirmYes); err != nil {
		t.Fatal(err)
	}
	ts.mu.Lock()
	ts.submittedAt = ts.submittedAt.Add(time.Minute)
	ts.loseReviewResponse = true
	ts.mu.Unlock()
	newer := savePostTestDraft(t, db, nil)
	newer.Rechecks = []finding.Recheck{{ID: f.ID, Status: finding.RecheckResolved}}
	if err := db.SaveDraft(&newer); err != nil {
		t.Fatal(err)
	}
	if _, err := Post(context.Background(), deps, newer.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("lost response: %v", err)
	}
	if _, err := Post(context.Background(), deps, newer.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil || len(rows) != 1 || rows[0].Status != store.PRFindingResolved {
		t.Fatalf("newer GitHub review failed to update status: %#v, %v", rows, err)
	}
}

func TestPostReconcilesAfterLedgerFailureAndLeaseExpiry(t *testing.T) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	st, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	db := bookLedger{book}
	draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	inject := true
	withMarkPostedHooks(t, func(l Ledger, id, token string, record store.PostRecord, entries []store.PRFinding, keepIntent bool) error {
		if inject {
			return errors.New("injected ledger failure")
		}
		return l.FinishPublish(id, token, record, entries, keepIntent)
	})
	if _, err := Post(context.Background(), postDeps(db, ts), draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "injected ledger failure") {
		t.Fatalf("failed ledger write: %v", err)
	}
	inject = false
	pending, err := db.LoadDraft(draft.ID)
	if err != nil || pending.Posted != nil || pending.PublishIntent == nil {
		t.Fatalf("receipt committed without ledger: %#v, %v", pending, err)
	}
	if _, _, err := db.ClaimDraft(draft.ID); err != nil {
		t.Fatalf("claim before simulating an interrupted process: %v", err)
	}
	if _, err := Post(context.Background(), postDeps(db, ts), draft.ID, nil, nil); !errors.Is(err, ErrRefused) {
		t.Fatalf("an active lease should still be busy: %v", err)
	}
	now = now.Add(6 * time.Minute)
	result, err := Post(context.Background(), postDeps(db, ts), draft.ID, nil, nil)
	if err != nil || result.ReviewID != 123 {
		t.Fatalf("recovery result %#v, %v", result, err)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil || len(rows) != 1 || rows[0].CommentID != 501 || rows[0].PostedDraftID != draft.ID {
		t.Fatalf("backfilled ledger: %#v, %v", rows, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("posts %d", posts)
	}
}

func TestReconcileCancelsWedgedAmbiguousIntentAfterGraceWindow(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.rejectReviewStatus = http.StatusBadGateway
			db := lf.open(t)
			draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			deps := postDeps(db, ts)
			deps.Now = func() time.Time { return now }

			// Initial 502 with dropped finding leaves an ambiguous PublishIntent with StartedAt set.
			f1 := postTestFinding()
			f2 := postTestFinding()
			f2.ID = "f2"
			f2.StartLine = 2
			f2.EndLine = 2
			draft = savePostTestDraft(t, db, []finding.Finding{f1, f2})
			if _, err := Post(context.Background(), deps, draft.ID, []string{f2.ID}, confirmYes); !errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("502 should leave publish pending: %v", err)
			}
			pending, err := db.LoadDraft(draft.ID)
			if err != nil || pending.PublishIntent == nil || pending.PublishIntent.StartedAt.IsZero() {
				t.Fatalf("expected pending intent with StartedAt: %#v, %v", pending, err)
			}

			// Within the 2-minute grace window, Reconcile keeps the intent pending.
			now = now.Add(time.Minute)
			if _, err := Reconcile(context.Background(), deps, draft.ID, pending.PublishIntent.ID); !errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "no matching submitted review") {
				t.Fatalf("within grace window expected ErrPublishPending, got %v", err)
			}

			// Past the 2-minute grace window with confirmed absence on GitHub,
			// Reconcile cancels the wedged intent cleanly and preserves dropped findings in RetryDrops.
			now = now.Add(time.Minute)
			res, err := Reconcile(context.Background(), deps, draft.ID, pending.PublishIntent.ID)
			if err != nil || res.ReviewID != 0 || len(res.Warnings) == 0 {
				t.Fatalf("past grace window expected clean cancel, got %#v err=%v", res, err)
			}
			cleared, err := db.LoadDraft(draft.ID)
			if err != nil || cleared.PublishIntent != nil || cleared.Posted != nil || cleared.Status != store.DraftOpen {
				t.Fatalf("draft should be unwedged: %#v, %v", cleared, err)
			}
			if !slices.Equal(cleared.RetryDrops, []string{f2.ID}) {
				t.Fatalf("expected RetryDrops=%v preserved after unwedge, got %v", []string{f2.ID}, cleared.RetryDrops)
			}

			// Fresh Post now succeeds cleanly.
			ts.mu.Lock()
			ts.rejectReviewStatus = 0
			ts.mu.Unlock()
			posted, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
			if err != nil || posted.ReviewID != 123 {
				t.Fatalf("fresh post after unwedge: %#v, %v", posted, err)
			}
		})
	}

	t.Run("deletes_leftover_pending_review_on_ambiguous_expiry", func(t *testing.T) {
		head := strings.Repeat("a", 40)
		now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
		var pendingBody string
		var deleted []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/user":
				_ = json.NewEncoder(w).Encode(map[string]string{"login": "Margo"})
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"number": 7, "title": "t", "state": "open", "html_url": "https://example.test/o/r/pull/7",
					"user": map[string]any{"login": "alice"},
					"head": map[string]any{"sha": head},
					"base": map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
				var req gh.ReviewRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				pendingBody = req.Body
				http.Error(w, "bad gateway", http.StatusBadGateway)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
				if pendingBody != "" {
					_ = json.NewEncoder(w).Encode([]map[string]any{{
						"id": 909, "state": "PENDING", "body": pendingBody, "commit_id": head,
						"user": map[string]any{"login": "Margo"},
					}})
					return
				}
				_, _ = w.Write([]byte("[]"))
			case r.Method == http.MethodDelete && r.URL.Path == "/repos/o/r/pulls/7/reviews/909":
				deleted = append(deleted, r.URL.Path)
				pendingBody = ""
				w.WriteHeader(http.StatusOK)
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		db := ledgerFactories[0].open(t)
		draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
		deps := Deps{Ledger: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, Now: func() time.Time { return now }}
		if _, err := Post(context.Background(), deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
			t.Fatalf("expected ErrPublishPending, got %v", err)
		}
		pending, err := db.LoadDraft(draft.ID)
		if err != nil || pending.PublishIntent == nil {
			t.Fatalf("expected pending intent: %#v, %v", pending, err)
		}
		now = now.Add(AmbiguousPublishGrace)
		if _, err := Reconcile(context.Background(), deps, draft.ID, pending.PublishIntent.ID); err != nil {
			t.Fatalf("Reconcile past grace failed: %v", err)
		}
		if len(deleted) != 1 || deleted[0] != "/repos/o/r/pulls/7/reviews/909" {
			t.Fatalf("expected leftover PENDING review deleted before cancel, got %v", deleted)
		}
	})
}

func TestPost422InlineFallbackToReviewBody(t *testing.T) {
	head := strings.Repeat("a", 40)

	t.Run("retries_once_without_inline_comments_and_succeeds", func(t *testing.T) {
		var postPayloads []gh.ReviewRequest
		var deletedPending []string
		var pendingBody string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/user":
				_ = json.NewEncoder(w).Encode(map[string]string{"login": "Margo"})
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"number": 7, "title": "t", "state": "open", "html_url": "https://example.test/o/r/pull/7",
					"user": map[string]any{"login": "alice"},
					"head": map[string]any{"sha": head},
					"base": map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
				var req gh.ReviewRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode review request: %v", err)
				}
				postPayloads = append(postPayloads, req)
				if len(req.Comments) > 0 {
					// Reject inline comments with HTTP 422 and leave a leftover pending review.
					pendingBody = req.Body
					http.Error(w, `{"message":"Validation Failed","errors":["pull_request_review_thread.line must be part of the diff"]}`, http.StatusUnprocessableEntity)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": 777, "html_url": "https://example.test/review/777", "submitted_at": time.Now().UTC(),
				})
			case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
				if pendingBody != "" {
					_ = json.NewEncoder(w).Encode([]map[string]any{{
						"id": 666, "state": "PENDING", "body": pendingBody, "commit_id": head,
						"user": map[string]any{"login": "Margo"},
					}})
					return
				}
				_, _ = w.Write([]byte("[]"))
			case r.Method == http.MethodDelete && r.URL.Path == "/repos/o/r/pulls/7/reviews/666":
				deletedPending = append(deletedPending, r.URL.Path)
				pendingBody = ""
				w.WriteHeader(http.StatusOK)
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		db := ledgerFactories[0].open(t)
		draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
		deps := Deps{Ledger: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}
		res, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
		if err != nil {
			t.Fatalf("Post with 422 inline fallback failed: %v", err)
		}
		if res.ReviewID != 777 {
			t.Fatalf("ReviewID = %d, want 777", res.ReviewID)
		}
		if len(postPayloads) != 2 {
			t.Fatalf("expected 2 POST attempts (inline + body-only), got %d", len(postPayloads))
		}
		if len(postPayloads[0].Comments) != 1 || len(postPayloads[1].Comments) != 0 {
			t.Fatalf("expected 1 inline comment then 0, got %d then %d", len(postPayloads[0].Comments), len(postPayloads[1].Comments))
		}
		if !strings.Contains(postPayloads[1].Body, "Findings not attachable to changed lines") || !strings.Contains(postPayloads[1].Body, draft.Findings[0].Title) {
			t.Fatalf("fallback body missing folded finding: %s", postPayloads[1].Body)
		}
		if len(deletedPending) != 1 {
			t.Fatalf("expected leftover pending review to be deleted before retry, got %v", deletedPending)
		}
		if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "422") }) {
			t.Fatalf("expected 422 fallback warning, got %v", res.Warnings)
		}
		loaded, err := db.LoadDraft(draft.ID)
		if err != nil || loaded.Status != store.DraftPosted || loaded.PublishIntent != nil || loaded.Posted == nil || loaded.Posted.ReviewID != 777 {
			t.Fatalf("unexpected draft state after fallback: %#v, %v", loaded, err)
		}
	})

	t.Run("does_not_retry_when_no_inline_comments", func(t *testing.T) {
		ts := newPostTestServer(t, head, "open")
		ts.rejectReviewStatus = http.StatusUnprocessableEntity
		db := ledgerFactories[0].open(t)
		nonInline := postTestFinding()
		nonInline.Inline = false
		draft := savePostTestDraft(t, db, []finding.Finding{nonInline})
		_, err := Post(context.Background(), postDeps(db, ts), draft.ID, nil, confirmYes)
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("expected ErrRefused, got %v", err)
		}
		if _, posts := ts.counts(); posts != 1 {
			t.Fatalf("posts = %d, want 1 (must not retry when there were no inline comments)", posts)
		}
	})

	t.Run("reconciles_cleanly_after_fallback_label_failure_and_lost_response", func(t *testing.T) {
		for _, mode := range []string{"label_failure", "lost_response"} {
			t.Run(mode, func(t *testing.T) {
				var submittedBody string
				var labelFails = mode == "label_failure"
				var lostResp = mode == "lost_response"
				var reviewCommentsLookups int
				submittedAt := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/user":
						_ = json.NewEncoder(w).Encode(map[string]string{"login": "Margo"})
					case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"number": 7, "title": "t", "state": "open", "html_url": "https://example.test/o/r/pull/7",
							"user": map[string]any{"login": "alice"},
							"head": map[string]any{"sha": head},
							"base": map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
						})
					case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
						var req gh.ReviewRequest
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							t.Errorf("decode review request: %v", err)
						}
						if len(req.Comments) > 0 {
							http.Error(w, `{"message":"Validation Failed","errors":["pull_request_review_thread.line must be part of the diff"]}`, http.StatusUnprocessableEntity)
							return
						}
						submittedBody = req.Body
						if lostResp {
							lostResp = false
							http.Error(w, "bad gateway", http.StatusBadGateway)
							return
						}
						_ = json.NewEncoder(w).Encode(map[string]any{
							"id": 888, "html_url": "https://example.test/review/888", "submitted_at": submittedAt,
						})
					case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
						if submittedBody != "" {
							_ = json.NewEncoder(w).Encode([]map[string]any{{
								"id": 888, "state": "COMMENTED", "body": submittedBody, "commit_id": head,
								"html_url": "https://example.test/review/888", "submitted_at": submittedAt,
								"user": map[string]any{"login": "Margo"},
							}})
							return
						}
						_, _ = w.Write([]byte("[]"))
					case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/888/comments":
						reviewCommentsLookups++
						_, _ = w.Write([]byte("[]"))
					case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels":
						if labelFails {
							http.Error(w, "temporary error", http.StatusBadGateway)
							return
						}
						_ = json.NewEncoder(w).Encode([]map[string]string{{"name": "review/changes-requested"}, {"name": "reviewed-by/other"}})
					case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/7/labels":
						if labelFails {
							http.Error(w, "temporary error", http.StatusBadGateway)
							return
						}
						_, _ = w.Write([]byte("[]"))
					case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/labels":
						if labelFails {
							http.Error(w, "temporary error", http.StatusBadGateway)
							return
						}
						_, _ = w.Write([]byte("[]"))
					default:
						t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				db := ledgerFactories[0].open(t)
				draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
				deps := Deps{
					Ledger: db,
					GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
				}
				if mode == "label_failure" {
					deps.Config.Labels = testLabelsConfig()
				}
				if _, err := Post(context.Background(), deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
					t.Fatalf("expected ErrPublishPending after %s, got %v", mode, err)
				}
				pending, err := db.LoadDraft(draft.ID)
				if err != nil || pending.PublishIntent == nil {
					t.Fatalf("expected PublishIntent pending: %#v, %v", pending, err)
				}

				labelFails = false
				res, err := Reconcile(context.Background(), deps, draft.ID, pending.PublishIntent.ID)
				if err != nil || res.ReviewID != 888 {
					t.Fatalf("Reconcile after %s failed: res=%#v err=%v", mode, res, err)
				}
				if reviewCommentsLookups != 0 {
					t.Fatalf("Reconcile should not demand inline comments for InlineFolded review, got %d lookups", reviewCommentsLookups)
				}
				loaded, err := db.LoadDraft(draft.ID)
				if err != nil || loaded.Status != store.DraftPosted || loaded.PublishIntent != nil || loaded.Posted == nil || loaded.Posted.ReviewID != 888 {
					t.Fatalf("unexpected draft state after reconcile: %#v, %v", loaded, err)
				}
			})
		}
	})
}
