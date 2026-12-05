package runner

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestValidatePRRequest(t *testing.T) {
	for _, req := range []PRRequest{
		{Plan: "missing"},
		{Timeout: "not-a-duration"},
		{Timeout: "-1s"},
	} {
		if err := ValidatePRRequest(store.Config{}, req); !errors.Is(err, ErrUsage) {
			t.Fatalf("ValidatePRRequest(%#v) error %v", req, err)
		}
	}
	if err := ValidatePRRequest(store.Config{Plan: "groups"}, PRRequest{}); err != nil {
		t.Fatal(err)
	}
}

func withMarkPostedHooks(t *testing.T, hook func(db *store.DB, id, token string, record store.PostRecord, entries []store.PRFinding, missingComments bool) error) {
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

func TestPostMarkDraftPostedRetriesThenSucceeds(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	attempts := 0
	withMarkPostedHooks(t, func(db *store.DB, id, token string, record store.PostRecord, entries []store.PRFinding, missingComments bool) error {
		attempts++
		if attempts < 3 {
			return errors.New("injected mark failure")
		}
		return db.FinishPublish(id, token, record, entries, missingComments)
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

func TestPostMarkDraftPostedFailureKeepsClaim(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	attempts := 0
	withMarkPostedHooks(t, func(*store.DB, string, string, store.PostRecord, []store.PRFinding, bool) error {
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
	if _, _, claimErr := db.ClaimDraft(d.ID); !errors.Is(claimErr, store.ErrDraftBusy) {
		t.Fatalf("claim was released after mark failure: %v", claimErr)
	}
	_, posts := ts.counts()
	if posts != 1 {
		t.Fatalf("posts %d", posts)
	}
}

func TestPostLostResponseReconcilesOnlyAfterRemoteMatch(t *testing.T) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.loseReviewResponse = true
	ts.hideSubmittedReview = true
	db := openPostTestDB(t)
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
	result, err := Post(context.Background(), deps, draft.ID, nil, nil)
	if err != nil || result.ReviewID != 123 {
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

func TestPostDefinitiveRejectionAllowsFreshSubmission(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.rejectReviewStatus = status
			db := openPostTestDB(t)
			draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			deps := postDeps(db, ts)
			_, err := Post(context.Background(), deps, draft.ID, nil, confirmYes)
			if err == nil || errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("definitive rejection should not be ambiguous: %v", err)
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

func TestPostReconcilesWithGitHubAppInstallationAuth(t *testing.T) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.installationAuth = true
	ts.loseReviewResponse = true
	db := openPostTestDB(t)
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
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	ts.submittedAt = time.Unix(1_700_000_000, 0)
	db := openPostTestDB(t)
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

func TestPostReconcilesAfterLedgerFailureLeaseExpiryAndRestart(t *testing.T) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	db := openPostTestDB(t)
	draft := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	cache, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(cache, "state", "margo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER fail_ledger BEFORE INSERT ON pr_findings BEGIN SELECT RAISE(ABORT, 'injected ledger failure'); END;`); err != nil {
		t.Fatal(err)
	}
	withMarkPostedHooks(t, (*store.DB).FinishPublish)
	if _, err := Post(context.Background(), postDeps(db, ts), draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "injected ledger failure") {
		t.Fatalf("failed ledger write: %v", err)
	}
	pending, err := db.LoadDraft(draft.ID)
	if err != nil || pending.Posted != nil || pending.PublishIntent == nil {
		t.Fatalf("receipt committed without ledger: %#v, %v", pending, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TRIGGER fail_ledger`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE drafts SET posting_at = ? WHERE id = ?`, time.Now().Add(-6*time.Minute).UnixMilli(), draft.ID); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	result, err := Post(context.Background(), postDeps(reopened, ts), draft.ID, nil, nil)
	if err != nil || result.ReviewID != 123 {
		t.Fatalf("recovery result %#v, %v", result, err)
	}
	rows, err := reopened.PRFindings("o/r", 7)
	if err != nil || len(rows) != 1 || rows[0].CommentID != 501 || rows[0].PostedDraftID != draft.ID {
		t.Fatalf("backfilled ledger: %#v, %v", rows, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("posts %d", posts)
	}
}
