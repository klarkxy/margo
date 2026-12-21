package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

type replySaveFailureLedger struct {
	Ledger
	failed bool
}

func (l *replySaveFailureLedger) SavePublishEffects(id, token, publishID string, labelsSynced bool, pending map[string]int64, replies map[int64]int64, complete bool) error {
	if replies[88] == 42 {
		l.failed = true
		return errors.New("failed to save reply receipt")
	}
	return l.Ledger.SavePublishEffects(id, token, publishID, labelsSynced, pending, replies, complete)
}

func TestReplySaveFailureRecovery(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			head := strings.Repeat("a", 40)
			ts := newPostTestServer(t, head, "open")
			db := lf.open(t)
			old := postTestFinding()
			old.ID = "old"
			d := store.Draft{
				Owner: "o", Repo: "r", Number: 7, Title: "title", HTMLURL: "https://example.test/o/r/pull/7",
				HeadSHA: head, BaseSHA: strings.Repeat("c", 40), Model: "model", Language: "en", CreatedAt: time.Now(),
				Findings: []finding.Finding{},
				Rechecks: []finding.Recheck{{ID: old.ID, Status: finding.RecheckResolved, Title: "old", Path: "x.go", Note: "fixed"}},
			}
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
				t.Fatal(err)
			}

			deps := postDeps(db, ts)
			fault := &replySaveFailureLedger{Ledger: db}
			deps.Ledger = fault
			result, err := Post(context.Background(), deps, d.ID, nil, confirmYes)
			if !fault.failed || !errors.Is(err, store.ErrPublishPending) || result.ReviewID != 123 {
				t.Fatalf("reply save failure injected=%v: %#v, %v", fault.failed, result, err)
			}
			loaded, err := db.LoadDraft(d.ID)
			if err != nil || loaded.PublishIntent == nil || loaded.PublishIntent.ResolutionCommentIDs[old.ID] != 42 || loaded.Posted == nil || len(loaded.Posted.ReplyIDs) != 0 {
				t.Fatalf("expected pending root 42 and no reply receipt: %#v, %#v, %v", loaded.PublishIntent, loaded.Posted, err)
			}

			if result, err := Reconcile(context.Background(), postDeps(db, ts), d.ID, loaded.PublishIntent.ID); err != nil || !result.Reconciled {
				t.Fatalf("reply recovery: %#v, %v", result, err)
			}
			loaded, err = db.LoadDraft(d.ID)
			if err != nil || loaded.PublishIntent != nil || loaded.Posted == nil || loaded.Posted.ReplyIDs[88] != 42 {
				t.Fatalf("expected recovered reply and no pending intent: %#v, %#v, %v", loaded.PublishIntent, loaded.Posted, err)
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			if ts.posts != 1 || ts.replyPosts != 1 {
				t.Fatalf("got %d review posts and %d submitted replies", ts.posts, ts.replyPosts)
			}
		})
	}
}
