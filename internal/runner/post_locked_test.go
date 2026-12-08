package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
)

func TestPostRefusesLockedPullWithoutWriteAccess(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostRefusesLockedPullWithoutWriteAccessBody(t, lf)
		})
	}
}

func testPostRefusesLockedPullWithoutWriteAccessBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.setLocked(true)
	db := lf.open(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	deps := postDeps(db, ts)
	deps.WriteReviewAvailable = func(owner, repo string) bool { return false }
	_, err := Post(context.Background(), deps, d.ID, nil, confirmYes)
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "conversation locked; the review account is not a collaborator") {
		t.Fatalf("err %v", err)
	}
	_, posts := ts.counts()
	if posts != 0 {
		t.Fatalf("reviews api was called for a locked pull")
	}
	deps.WriteReviewAvailable = func(owner, repo string) bool { return true }
	if _, err := Post(context.Background(), deps, d.ID, nil, confirmYes); err != nil {
		t.Fatal(err)
	}
}
