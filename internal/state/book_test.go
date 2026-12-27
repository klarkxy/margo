package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func openTestBook(t *testing.T) *Book {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	book, err := OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return book
}

func bookTestDraft() store.Draft {
	return store.Draft{
		Owner: "o", Repo: "r", Number: 7, Title: "t",
		HeadSHA:   strings.Repeat("a", 40),
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Findings:  []finding.Finding{{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError}},
	}
}

func TestBookDraftIDGenerationAndCollisions(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if d.ID != "r-7-aaaaaaa-1" {
		t.Fatalf("id %q", d.ID)
	}
	second := bookTestDraft()
	if err := book.SaveDraft(&second); err != nil {
		t.Fatal(err)
	}
	if second.ID != "r-7-aaaaaaa-2" {
		t.Fatalf("id %q", second.ID)
	}
	other := bookTestDraft()
	other.Number = 8
	if err := book.SaveDraft(&other); err != nil {
		t.Fatal(err)
	}
	if other.ID != "r-8-aaaaaaa-1" {
		t.Fatalf("id %q", other.ID)
	}
	if err := book.DiscardDraft(d.ID); err != nil {
		t.Fatal(err)
	}
	third := bookTestDraft()
	if err := book.SaveDraft(&third); err != nil {
		t.Fatal(err)
	}
	if third.ID != "r-7-aaaaaaa-3" {
		t.Fatalf("id %q", third.ID)
	}
}

func TestBookNewOpenDraftMarksOthersStale(t *testing.T) {
	book := openTestBook(t)
	first := bookTestDraft()
	if err := book.SaveDraft(&first); err != nil {
		t.Fatal(err)
	}
	second := bookTestDraft()
	second.HeadSHA = strings.Repeat("b", 40)
	if err := book.SaveDraft(&second); err != nil {
		t.Fatal(err)
	}
	loaded, err := book.LoadDraft(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftStale {
		t.Fatalf("status %q", loaded.Status)
	}
	loaded, err = book.LoadDraft(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftOpen {
		t.Fatalf("status %q", loaded.Status)
	}
	third := bookTestDraft()
	third.HeadSHA = strings.Repeat("c", 40)
	if err := book.SaveDraft(&third); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(third.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.BeginPublish(third.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	fourth := bookTestDraft()
	fourth.HeadSHA = strings.Repeat("d", 40)
	if err := book.SaveDraft(&fourth); err != nil {
		t.Fatal(err)
	}
	loaded, err = book.LoadDraft(third.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftOpen {
		t.Fatalf("intent draft staled: %q", loaded.Status)
	}
}

func TestBookClaimLeaseExpiry(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &now
	book, err := OpenBook(st, func() time.Time { return *clock })
	if err != nil {
		t.Fatal(err)
	}
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := book.ClaimDraft(d.ID); !errors.Is(err, store.ErrDraftBusy) {
		t.Fatalf("second claim: %v", err)
	}
	*clock = now.Add(4 * time.Minute)
	if err := book.RenewClaim(d.ID, token); err != nil {
		t.Fatal(err)
	}
	if _, _, err := book.ClaimDraft(d.ID); !errors.Is(err, store.ErrDraftBusy) {
		t.Fatalf("claim after renew: %v", err)
	}
	*clock = now.Add(4*time.Minute + bookPostingLease + time.Millisecond)
	_, token2, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if token2 == token {
		t.Fatal("token not rotated")
	}
	if err := book.RenewClaim(d.ID, token); err == nil || !strings.Contains(err.Error(), "draft claim is not held") {
		t.Fatalf("old token renew: %v", err)
	}
	loaded, err := book.LoadDraft(d.ID)
	if err != nil || !loaded.Posting {
		t.Fatalf("posting %v err %v", loaded.Posting, err)
	}
	*clock = clock.Add(bookPostingLease + time.Millisecond)
	loaded, err = book.LoadDraft(d.ID)
	if err != nil || loaded.Posting {
		t.Fatalf("posting after expiry %v err %v", loaded.Posting, err)
	}
}

func TestBookDiscardDraftErrorOrder(t *testing.T) {
	book := openTestBook(t)
	if err := book.DiscardDraft("missing-1"); !errors.Is(err, store.ErrDraftNotFound) {
		t.Fatalf("missing: %v", err)
	}
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := book.DiscardDraft(d.ID); !errors.Is(err, store.ErrDraftBusy) {
		t.Fatalf("claimed: %v", err)
	}
	if err := book.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	if err := book.DiscardDraft(d.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err := book.LoadDraft(d.ID)
	if err != nil || loaded.Status != store.DraftDiscarded {
		t.Fatalf("status %q err %v", loaded.Status, err)
	}
	if err := book.DiscardDraft(d.ID); !errors.Is(err, store.ErrDraftNotOpen) {
		t.Fatalf("discarded again: %v", err)
	}
	posted := bookTestDraft()
	posted.Number = 9
	if err := book.SaveDraft(&posted); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(posted.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := book.DiscardDraft(posted.ID); !errors.Is(err, store.ErrDraftPosted) {
		t.Fatalf("posted: %v", err)
	}
	pending := bookTestDraft()
	pending.Number = 10
	if err := book.SaveDraft(&pending); err != nil {
		t.Fatal(err)
	}
	_, token, err = book.ClaimDraft(pending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.BeginPublish(pending.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := book.ReleaseDraft(pending.ID, token); err != nil {
		t.Fatal(err)
	}
	if err := book.DiscardDraft(pending.ID); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("pending: %v", err)
	}
}

func TestBookBeginPublishPendingOtherDraft(t *testing.T) {
	book := openTestBook(t)
	first := bookTestDraft()
	if err := book.SaveDraft(&first); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.BeginPublish(first.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := book.ReleaseDraft(first.ID, token); err != nil {
		t.Fatal(err)
	}
	second := bookTestDraft()
	second.ID = ""
	second.HeadSHA = strings.ToUpper(strings.Repeat("a", 40))
	second.CreatedAt = time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	if err := book.SaveDraft(&second); err != nil {
		t.Fatal(err)
	}
	_, token2, err := book.ClaimDraft(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = book.BeginPublish(second.ID, token2, store.PublishIntent{})
	var pending *store.PublishPendingError
	if !errors.As(err, &pending) || pending.DraftID != first.ID {
		t.Fatalf("pending err %v", err)
	}
	_, token, err = book.ClaimDraft(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = book.BeginPublish(first.ID, token, store.PublishIntent{})
	if !errors.As(err, &pending) || pending.DraftID != first.ID {
		t.Fatalf("self pending err %v", err)
	}
}

func TestBookCancelPublishRetryDrops(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(d.ID, token, store.PublishIntent{Dropped: []string{"f1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := book.CancelPublish(d.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err := book.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.PublishIntent != nil || len(loaded.RetryDrops) != 0 {
		t.Fatalf("cancel without rejection: intent %#v drops %#v", loaded.PublishIntent, loaded.RetryDrops)
	}
	intent, err = book.BeginPublish(d.ID, token, store.PublishIntent{Dropped: []string{"f1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := book.MarkPublishRejected422(d.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := book.CancelPublish(d.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err = book.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.RetryDrops) != 1 || loaded.RetryDrops[0] != "f1" {
		t.Fatalf("retry drops %#v", loaded.RetryDrops)
	}
	intent, err = book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := book.CancelPublish(d.ID, token, "wrong"); err == nil || !strings.Contains(err.Error(), "unconfirmed publish intent is not held: "+d.ID) {
		t.Fatalf("wrong id: %v", err)
	}
}

func TestBookReceiptRepairCannotReplaceIntentOrPublisher(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	old, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := book.CancelPublish(d.ID, token, old.ID); err != nil {
		t.Fatal(err)
	}
	current, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	rec := store.PostRecord{PublishID: current.ID, PublisherID: 11, ReviewID: 123}
	if err := book.FinishPublish(d.ID, token, rec, nil, true); err != nil {
		t.Fatal(err)
	}
	late := rec
	late.PublishID = old.ID
	if book.FinishPublish(d.ID, token, late, nil, false) == nil || book.SavePublishEffects(d.ID, token, old.ID, true, nil, nil, true) == nil {
		t.Fatal("late confirmation settled the replacement intent")
	}
	other := rec
	other.PublisherID = 22
	other.RootCommentIDs = map[string]int64{"f1": 42}
	if book.FinishPublish(d.ID, token, other, nil, false) == nil {
		t.Fatal("repair overwrote the recorded publisher")
	}
	rec.PublisherID = 0
	rec.RootCommentIDs = map[string]int64{"f1": 42}
	if err := book.FinishPublish(d.ID, token, rec, nil, true); err != nil {
		t.Fatal(err)
	}
	got, err := book.LoadDraft(d.ID)
	if err != nil || got.Posted == nil || got.Posted.PublisherID != 11 || got.Posted.PublishID != current.ID ||
		got.PublishIntent == nil || got.PublishIntent.ID != current.ID {
		t.Fatalf("receipt=%+v pending=%+v err=%v", got.Posted, got.PublishIntent, err)
	}
}

func TestBookFinishPublishUpsertTupleSemantics(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	postedAt := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	entry := store.PRFinding{Repo: "o/r", Number: 7, Finding: finding.Finding{ID: "f1"}, Status: store.PRFindingOpen, CommentID: 11, PostedDraftID: d.ID}
	record := store.PostRecord{ReviewID: 100, PostedAt: postedAt, PublishID: intent.ID}
	if err := book.FinishPublish(d.ID, token, record, []store.PRFinding{entry}, true); err != nil {
		t.Fatal(err)
	}
	loaded, err := book.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted || loaded.PublishIntent == nil || loaded.Posted == nil || loaded.Posted.ReviewID != 100 {
		t.Fatalf("posted %#v", loaded)
	}
	if err := book.FinishPublish(d.ID, token, store.PostRecord{ReviewID: 50, PostedAt: postedAt, PublishID: intent.ID}, nil, false); err == nil || !strings.Contains(err.Error(), "cannot repair findings for review 50") {
		t.Fatalf("repair mismatch: %v", err)
	}
	second := bookTestDraft()
	second.HeadSHA = strings.Repeat("b", 40)
	second.CreatedAt = d.CreatedAt.Add(time.Minute)
	if err := book.SaveDraft(&second); err != nil {
		t.Fatal(err)
	}
	_, token2, err := book.ClaimDraft(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent2, err := book.BeginPublish(second.ID, token2, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	staleEntry := store.PRFinding{Repo: "o/r", Number: 7, Finding: finding.Finding{ID: "f1"}, Status: store.PRFindingResolved}
	older := store.PostRecord{ReviewID: 50, PostedAt: postedAt.Add(-time.Hour), PublishID: intent2.ID}
	if err := book.FinishPublish(second.ID, token2, older, []store.PRFinding{staleEntry}, false); err != nil {
		t.Fatal(err)
	}
	rows, err := book.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != store.PRFindingOpen || rows[0].CommentID != 11 {
		t.Fatalf("rows %#v", rows)
	}
}

func TestBookFinishPublishRepairCommentFailure(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	record := store.PostRecord{ReviewID: 100, PostedAt: time.Now(), PublishID: intent.ID}
	if err := book.FinishPublish(d.ID, token, record, nil, true); err != nil {
		t.Fatal(err)
	}
	entry := store.PRFinding{Repo: "o/r", Number: 7, Finding: finding.Finding{ID: "ghost"}, Status: store.PRFindingOpen, CommentID: 42, PostedDraftID: "other"}
	err = book.FinishPublish(d.ID, token, record, []store.PRFinding{entry}, false)
	if err == nil || !strings.Contains(err.Error(), "cannot save comment 42 for finding ghost") {
		t.Fatalf("repair err %v", err)
	}
}

func TestBookFailedSaveLeavesMemoryUnchanged(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	v0 := book.DraftsVersion()
	prs := filepath.Join(dir, "prs")

	if err := os.Mkdir(filepath.Join(prs, "o~r~8.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	other := bookTestDraft()
	other.Number = 8
	if err := book.SaveDraft(&other); err == nil {
		t.Fatal("expected SaveDraft for obstructed PR #8 to fail")
	}
	if other.ID != "" {
		t.Fatalf("failed save populated caller ID: %q", other.ID)
	}
	if _, err := book.LoadDraft("r-8-aaaaaaa-1"); !errors.Is(err, store.ErrDraftNotFound) {
		t.Fatalf("memory mutated after failed PR #8 save: %v", err)
	}
	if got := book.DraftsVersion(); got != v0 {
		t.Fatalf("version bumped after failed PR #8 save: %s -> %s", v0, got)
	}

	pr7Path := filepath.Join(prs, "o~r~7.json")
	if err := os.Remove(pr7Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(pr7Path, 0o700); err != nil {
		t.Fatal(err)
	}
	second := bookTestDraft()
	second.HeadSHA = strings.Repeat("b", 40)
	if err := book.SaveDraft(&second); err == nil {
		t.Fatal("expected SaveDraft for obstructed PR #7 to fail")
	}
	if second.ID != "" {
		t.Fatalf("failed same-PR save populated caller ID: %q", second.ID)
	}
	if _, err := book.LoadDraft("r-7-bbbbbbb-1"); !errors.Is(err, store.ErrDraftNotFound) {
		t.Fatalf("memory mutated after failed PR #7 save: %v", err)
	}
	if got := book.DraftsVersion(); got != v0 {
		t.Fatalf("version bumped after failed PR #7 save: %s -> %s", v0, got)
	}
	loaded, err := book.LoadDraft(d.ID)
	if err != nil || loaded.Status != store.DraftOpen {
		t.Fatalf("original draft mutated after failed save: %q %v", loaded.Status, err)
	}
	pending, total, next := book.ListPendingDraftSummaries(1, 0, "")
	if total != 1 || next != "" || len(pending) != 1 || pending[0].ID != d.ID {
		t.Fatalf("failed save mutated pending index: %+v, total=%d, next=%q", pending, total, next)
	}
}

func TestBookOpenBookDuplicateIDError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	one := PRDoc{
		Key: NewPRKey("o", "r", 1), Repo: "o/r", Number: 1,
		Drafts:   []store.Draft{{ID: "dup-1", Owner: "o", Repo: "r", Number: 1}},
		Findings: []FindingEntry{},
	}
	two := PRDoc{
		Key: NewPRKey("o", "r", 2), Repo: "o/r", Number: 2,
		Drafts:   []store.Draft{{ID: "dup-1", Owner: "o", Repo: "r", Number: 2}},
		Findings: []FindingEntry{},
	}
	if err := st.SavePR(one); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePR(two); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBook(st, nil); err == nil || !strings.Contains(err.Error(), "dup-1") {
		t.Fatalf("duplicate err %v", err)
	}
}

func TestBookPersistenceAcrossReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	entry := store.PRFinding{Repo: "o/r", Number: 7, Finding: finding.Finding{ID: "f1"}, Status: store.PRFindingOpen, CommentID: 5, PostedDraftID: d.ID}
	record := store.PostRecord{ReviewID: 77, PostedAt: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), PublishID: intent.ID}
	if err := book.FinishPublish(d.ID, token, record, []store.PRFinding{entry}, false); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	book2, err := OpenBook(st2, nil)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := book2.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted || loaded.Posted == nil || loaded.Posted.ReviewID != 77 {
		t.Fatalf("loaded %#v", loaded)
	}
	if loaded.Posting {
		t.Fatal("claim persisted across reopen")
	}
	rows, err := book2.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].CommentID != 5 {
		t.Fatalf("rows %#v", rows)
	}
	latest, ok, err := book2.LatestPostedDraft("o", "r", 7)
	if err != nil || !ok || latest.ID != d.ID {
		t.Fatalf("latest %v %#v", ok, latest)
	}
}

func TestBookListDraftSummariesOrderAndCursor(t *testing.T) {
	book := openTestBook(t)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var ids []string
	for i := 0; i < 3; i++ {
		d := bookTestDraft()
		d.Number = i + 1
		d.CreatedAt = base.Add(time.Duration(i) * time.Second)
		if err := book.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
	}
	out, err := book.ListDraftSummaries(0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 3 || out[0].ID != ids[2] || out[2].ID != ids[0] {
		t.Fatalf("order %#v", out)
	}
	page, err := book.ListDraftSummaries(1, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].ID != ids[2] {
		t.Fatalf("page %#v", page)
	}
	rest, err := book.ListDraftSummaries(0, page[0].CreatedAt.UnixMilli(), page[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 2 || rest[0].ID != ids[1] || rest[1].ID != ids[0] {
		t.Fatalf("rest %#v", rest)
	}
	_, _, err = book.ClaimDraft(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	out, err = book.ListDraftSummaries(0, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, sum := range out {
		if sum.ID == ids[0] && !sum.Posting {
			t.Fatal("posting flag missing")
		}
		if sum.ID != ids[0] && sum.Posting {
			t.Fatal("posting flag leaked")
		}
	}
}

func TestBookSaveDraftExistingKeepsStatusAndPosted(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(d.ID, store.PostRecord{ReviewID: 3, PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	update := bookTestDraft()
	update.ID = d.ID
	update.CreatedAt = d.CreatedAt
	update.Status = store.DraftOpen
	if err := book.SaveDraft(&update); err != nil {
		t.Fatal(err)
	}
	loaded, err := book.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted || loaded.Posted == nil || loaded.Posted.ReviewID != 3 {
		t.Fatalf("loaded %#v", loaded)
	}
	other := bookTestDraft()
	other.Number = 8
	if err := book.SaveDraft(&other); err != nil {
		t.Fatal(err)
	}
	move := bookTestDraft()
	move.ID = other.ID
	move.Number = 7
	if err := book.SaveDraft(&move); err == nil {
		t.Fatal("cross-PR move accepted")
	}
}

func TestBookDraftsVersionBumps(t *testing.T) {
	book := openTestBook(t)
	v0 := book.DraftsVersion()
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if book.DraftsVersion() == v0 {
		t.Fatal("no bump after save")
	}
	v1 := book.DraftsVersion()
	if _, _, err := book.ClaimDraft(d.ID); err != nil {
		t.Fatal(err)
	}
	if book.DraftsVersion() == v1 {
		t.Fatal("no bump after claim")
	}
}

func TestBookListDraftSummariesMillisecondOrdering(t *testing.T) {
	ms := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	setup := func(save func(*store.Draft) error) []string {
		var ids []string
		for i, ns := range []time.Duration{100, 200, 300} {
			d := bookTestDraft()
			d.CreatedAt = ms.Add(time.Duration(i+1)*time.Microsecond + ns)
			if err := save(&d); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, d.ID)
		}
		return ids
	}
	collect := func(list func(limit int, beforeMs int64, beforeID string) ([]store.DraftSummary, error)) []string {
		var out []string
		var beforeMs int64
		var beforeID string
		for {
			page, err := list(1, beforeMs, beforeID)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) == 0 {
				return out
			}
			out = append(out, page[0].ID)
			beforeMs, beforeID = page[0].CreatedAt.UnixMilli(), page[0].ID
		}
	}
	dedup := func(got []string) []string {
		seen := map[string]bool{}
		var out []string
		for _, id := range got {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		return out
	}

	t.Run("book", func(t *testing.T) {
		book := openTestBook(t)
		ids := setup(func(d *store.Draft) error { return book.SaveDraft(d) })
		got := dedup(collect(book.ListDraftSummaries))
		if len(got) != 3 || got[0] != ids[0] || got[1] != ids[1] || got[2] != ids[2] {
			t.Fatalf("book pages %v, want id asc %v", got, ids)
		}
	})
}

func TestBookFinishPublishRejectsForeignEntries(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	foreign := store.PRFinding{Repo: "o/other", Number: 7, Finding: finding.Finding{ID: "f9"}, Status: store.PRFindingOpen}
	record := store.PostRecord{ReviewID: 100, PostedAt: time.Now(), PublishID: intent.ID}
	err = book.FinishPublish(d.ID, token, record, []store.PRFinding{foreign}, false)
	if err == nil || !strings.Contains(err.Error(), "finding entry o/other#7 does not belong to draft "+d.ID) {
		t.Fatalf("foreign err %v", err)
	}
	loaded, err := book.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Posted != nil || loaded.Status != store.DraftOpen || loaded.PublishIntent == nil {
		t.Fatalf("mutated after rejection: %#v", loaded)
	}
	same := store.PRFinding{Repo: "O/R", Number: 7, Finding: finding.Finding{ID: "f1"}, Status: store.PRFindingOpen}
	if err := book.FinishPublish(d.ID, token, record, []store.PRFinding{same}, false); err != nil {
		t.Fatalf("case-insensitive same-PR entry rejected: %v", err)
	}
}

func TestBookDraftsVersionReflectsLeaseExpiry(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &now
	book, err := OpenBook(st, func() time.Time { return *clock })
	if err != nil {
		t.Fatal(err)
	}
	d := bookTestDraft()
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	beforeClaim := book.DraftsVersion()
	if !strings.HasSuffix(beforeClaim, "-0") {
		t.Fatalf("before claim version = %q, want -0 suffix", beforeClaim)
	}
	if _, _, err := book.ClaimDraft(d.ID); err != nil {
		t.Fatal(err)
	}
	whileActive := book.DraftsVersion()
	if !strings.HasSuffix(whileActive, "-1") {
		t.Fatalf("active claim version = %q, want -1 suffix", whileActive)
	}
	*clock = now.Add(bookPostingLease + time.Millisecond)
	afterExpiry := book.DraftsVersion()
	if afterExpiry == whileActive || !strings.HasSuffix(afterExpiry, "-0") {
		t.Fatalf("expired claim version = %q (was %q), want -0 suffix", afterExpiry, whileActive)
	}
}

func TestBookOpenBookNormalizesEmptyDraftStatus(t *testing.T) {
	st := openTestStore(t)
	key := NewPRKey("o", "r", 1)
	doc := PRDoc{
		Key: key, Repo: key.FullName(), Number: 1,
		Drafts: []store.Draft{
			{ID: "r-1-aaaaaaa-1", Owner: "o", Repo: "r", Number: 1, HeadSHA: "aaaaaaa"},
			{ID: "r-1-bbbbbbb-1", Owner: "o", Repo: "r", Number: 1, HeadSHA: "bbbbbbb", Posted: &store.PostRecord{ReviewID: 9}},
		},
		Findings: []FindingEntry{},
	}
	if err := st.SavePR(doc); err != nil {
		t.Fatal(err)
	}
	book, err := OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	d1, err := book.LoadDraft("r-1-aaaaaaa-1")
	if err != nil || d1.Status != store.DraftOpen {
		t.Fatalf("empty status draft = %q, %v", d1.Status, err)
	}
	d2, err := book.LoadDraft("r-1-bbbbbbb-1")
	if err != nil || d2.Status != store.DraftPosted {
		t.Fatalf("empty status posted draft = %q, %v", d2.Status, err)
	}
	if !book.HasOpenDraft(key) {
		t.Fatal("normalized open draft not seen by HasOpenDraft")
	}
}

func TestBookRejectsInvalidPRKeys(t *testing.T) {
	book := openTestBook(t)
	badDraft := bookTestDraft()
	badDraft.Owner = ".."
	if err := book.SaveDraft(&badDraft); err == nil {
		t.Error("SaveDraft accepted invalid owner")
	}
	badDraft = bookTestDraft()
	badDraft.Number = 0
	if err := book.SaveDraft(&badDraft); err == nil {
		t.Error("SaveDraft accepted non-positive number")
	}
	if err := book.SetRequest(PRKey{Owner: "o~x", Repo: "r", Number: 1}, Request{Via: "cli"}); err == nil {
		t.Error("SetRequest accepted invalid key")
	}
	if err := book.UpsertPRFindings([]store.PRFinding{{Repo: "o/r~1", Number: 1, Finding: finding.Finding{ID: "f1"}}}); err == nil {
		t.Error("UpsertPRFindings accepted invalid repo")
	}
	if err := book.UpsertPRFindings([]store.PRFinding{{Repo: "invalid", Number: 1, Finding: finding.Finding{ID: "f1"}}}); err == nil {
		t.Error("UpsertPRFindings accepted repo without slash")
	}
	if len(book.Keys()) != 0 {
		t.Fatalf("invalid writes left keys in book: %v", book.Keys())
	}
}

func TestBookListDraftSummariesCopiesRetryDrops(t *testing.T) {
	book := openTestBook(t)
	d := bookTestDraft()
	d.RetryDrops = []string{"f1"}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	summaries, err := book.ListDraftSummaries(0, 0, "")
	if err != nil || len(summaries) != 1 {
		t.Fatalf("summaries = %#v, %v", summaries, err)
	}
	summaries[0].RetryDrops[0] = "mutated"
	loaded, err := book.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.RetryDrops) != 1 || loaded.RetryDrops[0] != "f1" {
		t.Fatalf("mutating summary aliased stored RetryDrops: %#v", loaded.RetryDrops)
	}
}

func TestBookPendingRecheckPublication(t *testing.T) {
	for _, phase := range []string{"claim", "begin_after_claim"} {
		t.Run(phase, func(t *testing.T) {
			b := openTestBook(t)
			d := bookTestDraft()
			k := NewPRKey(d.Owner, d.Repo, d.Number)
			if err := b.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			var token string
			var err error
			if phase == "begin_after_claim" {
				_, token, err = b.ClaimDraft(d.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			d.PendingRechecks = []string{"f1"}
			if err := b.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			if phase == "claim" {
				b, err = OpenBook(b.store, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			raw := func() string {
				data, err := os.ReadFile(filepath.Join(b.store.Dir(), "prs", k.fileName()))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			bytes, version := raw(), b.DraftsVersion()
			if phase == "claim" {
				_, token, err = b.ClaimDraft(d.ID)
				if token != "" {
					t.Error("pending draft was claimed")
				}
			} else {
				_, err = b.BeginPublish(d.ID, token, store.PublishIntent{})
			}
			if !errors.Is(err, store.ErrRecheckPending) {
				t.Errorf("pending evidence refusal = %v", err)
			}
			if raw() != bytes || b.DraftsVersion() != version {
				t.Error("refusal mutated PR bytes or claims")
			}
		})
	}
}
