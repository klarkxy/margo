package state

import (
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func BenchmarkListDraftSummaries(b *testing.B) {
	const limit = 50
	for _, n := range []int{1_000, 25_000} {
		book := &Book{docs: make(map[PRKey]*PRDoc), now: time.Now}
		for i := 0; i < n; i++ {
			key := NewPRKey("owner", "repo", 1+i/100)
			doc := book.docs[key]
			if doc == nil {
				doc = &PRDoc{Key: key}
				book.docs[key] = doc
			}
			doc.Drafts = append(doc.Drafts, store.Draft{
				ID: fmt.Sprintf("draft-%08d", i), CreatedAt: time.UnixMilli(int64(i + 1000)),
				Status: store.DraftDiscarded,
			})
		}
		book.rebuildDraftIndex()
		b.Run(fmt.Sprintf("first-page/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if page, err := book.ListDraftSummaries(limit, 0, ""); err != nil || len(page) != limit {
					b.Fatalf("page size = %d, err = %v", len(page), err)
				}
			}
		})
		b.Run(fmt.Sprintf("deep-page/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				if page, err := book.ListDraftSummaries(limit, 1100, "draft-00000100"); err != nil || len(page) != limit {
					b.Fatalf("page size = %d, err = %v", len(page), err)
				}
			}
		})
	}
}

func TestDraftHistoryIndexTracksUpdatesAndReopen(t *testing.T) {
	book := openTestBook(t)
	created := time.Date(2025, 7, 2, 3, 0, 0, 0, time.UTC)
	for i, id := range []string{"middle", "first", "last"} {
		d := bookTestDraft()
		d.ID, d.Number, d.CreatedAt = id, i+1, created
		d.RetryDrops = []string{"keep"}
		if err := book.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
	}
	assertOrder := func(book *Book, before int64, cursor string, wanted ...string) {
		t.Helper()
		page, err := book.ListDraftSummaries(0, before, cursor)
		if err != nil || len(page) != len(wanted) {
			t.Fatalf("page size=%d, want %d, err=%v", len(page), len(wanted), err)
		}
		for i := range wanted {
			if page[i].ID != wanted[i] {
				t.Fatalf("at %d got=%s want=%s", i, page[i].ID, wanted[i])
			}
		}
	}
	assertOrder(book, 0, "", "first", "last", "middle")
	assertOrder(book, created.UnixMilli(), "first", "last", "middle")
	assertOrder(book, created.UnixMilli(), "between-cursor", "first", "last", "middle")
	assertOrder(book, created.UnixMilli(), "m-after-last", "middle") // Missing cursor is also a valid boundary.

	d, err := book.LoadDraft("middle")
	if err != nil {
		t.Fatal(err)
	}
	d.CreatedAt = created.Add(time.Second)
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	assertOrder(book, 0, "", "middle", "first", "last")
	if err := book.DiscardDraft("first"); err != nil {
		t.Fatal(err)
	}
	_, tok, err := book.ClaimDraft("middle")
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish("middle", tok, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	assertState := func(book *Book, posting bool) {
		t.Helper()
		page, err := book.ListDraftSummaries(2, 0, "")
		if err != nil || len(page) != 2 || page[0].Posting != posting ||
			page[0].PublishIntentID != intent.ID || page[1].Status != store.DraftDiscarded {
			t.Fatalf("summary not in sync with mutation: %+v, err=%v", page, err)
		}
		page[0].RetryDrops[0] = "mutated"
		next, err := book.ListDraftSummaries(1, 0, "")
		if err != nil || len(next) != 1 || next[0].RetryDrops[0] != "keep" {
			t.Fatalf("caller mutation reached the immutable index: %+v, err=%v", next, err)
		}
	}
	assertState(book, true)
	reopened, err := OpenBook(book.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertOrder(reopened, 0, "", "middle", "first", "last")
	assertState(reopened, false)
}

func BenchmarkListPendingDraftSummaries(b *testing.B) {
	const pending, limit = 75, 50
	for _, finalized := range []int{1_000, 25_000, 100_000} {
		b.Run(fmt.Sprintf("finalized/%d", finalized), func(b *testing.B) {
			book := &Book{docs: make(map[PRKey]*PRDoc), now: time.Now}
			for i := range finalized + pending {
				key := NewPRKey("owner", "repo", 1+i/100)
				doc := book.docs[key]
				if doc == nil {
					doc = &PRDoc{Key: key}
					book.docs[key] = doc
				}
				status := store.DraftDiscarded
				if i < pending {
					status = store.DraftOpen
				}
				doc.Drafts = append(doc.Drafts, store.Draft{
					ID: fmt.Sprintf("draft-%08d", i), CreatedAt: time.UnixMilli(int64(i + 1000)),
					Status: status,
				})
			}
			book.rebuildDraftIndex()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				page, total, next := book.ListPendingDraftSummaries(limit, 0, "")
				if len(page) != limit || total != pending || next == "" {
					b.Fatalf("page=%d total=%d next=%q", len(page), total, next)
				}
			}
		})
	}
}

func TestPendingDraftIndexPreservesPaginationAndTransitions(t *testing.T) {
	book := openTestBook(t)
	save := func(id string, pr int, ms int64) store.Draft {
		t.Helper()
		d := bookTestDraft()
		d.ID, d.Number, d.CreatedAt = id, pr, time.UnixMilli(ms)
		d.RetryDrops = []string{"keep"}
		if err := book.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	wantPage := func(book *Book, limit int, before int64, cursor string, total int, next string, ids ...string) []store.DraftSummary {
		t.Helper()
		page, gotTotal, gotNext := book.ListPendingDraftSummaries(limit, before, cursor)
		if len(page) != len(ids) || gotTotal != total || gotNext != next {
			t.Fatalf("page=%v total=%d next=%q; want IDs=%v total=%d next=%q", page, gotTotal, gotNext, ids, total, next)
		}
		for i, id := range ids {
			if page[i].ID != id {
				t.Fatalf("page[%d]=%q, want %q", i, page[i].ID, id)
			}
		}
		return page
	}
	a := save("first", 1, 0)
	z := save("last", 2, 0)
	save("older", 3, -1)
	page := wantPage(book, 1, 0, "", 3, "0:first", "first")
	page[0].RetryDrops[0] = "mutated"
	if got := wantPage(book, 1, 0, "", 3, "0:first", "first")[0].RetryDrops[0]; got != "keep" {
		t.Fatalf("caller modified persistent retry drops: %q", got)
	}
	wantPage(book, 1, 0, a.ID, 3, "0:last", "last")
	wantPage(book, 1, 0, "ghost", 3, "0:last", "last")
	wantPage(book, 1, 0, z.ID, 3, "", "older")
	wantPage(book, 1, -1, "older", 3, "")
	if err := book.MarkDraftStale(z.ID); err != nil {
		t.Fatal(err)
	}
	wantPage(book, 1, 0, z.ID, 2, "", "older") // A stale cursor remains a valid boundary.

	a.CreatedAt = time.UnixMilli(-2)
	if err := book.SaveDraft(&a); err != nil {
		t.Fatal(err)
	}
	wantPage(book, 0, 0, "", 2, "", "older", "first")
	save("newer", 3, 1) // A new open draft for a PR supersedes its older open draft.
	wantPage(book, 0, 0, "", 2, "", "newer", "first")
	if err := book.DiscardDraft("newer"); err != nil {
		t.Fatal(err)
	}

	_, token, err := book.ClaimDraft(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(a.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	rec := store.PostRecord{PublishID: intent.ID, ReviewID: 42, PostedAt: time.Now()}
	if err := book.FinishPublish(a.ID, token, rec, nil, true); err != nil {
		t.Fatal(err)
	}
	assertReceipt := func(book *Book, posting bool) {
		row := wantPage(book, 0, 0, "", 1, "", "first")[0]
		if row.Posting != posting || row.PublishIntentID != intent.ID ||
			row.Status != store.DraftPosted || row.PostedReviewID != rec.ReviewID {
			t.Fatalf("unresolved posted receipt was not preserved: %+v", row)
		}
	}
	assertReceipt(book, true)
	reopened, err := OpenBook(book.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertReceipt(reopened, false)
	if err := book.SavePublishEffects(a.ID, token, intent.ID, true, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	wantPage(book, 0, 0, "", 0, "")

	// Add an unresolved intent to an existing terminal draft without changing
	// its key; the row must join pending even though its status stays posted.
	d, err := book.LoadDraft(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.PublishIntent = &store.PublishIntent{ID: "reconcile-receipt"}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if got := wantPage(book, 0, 0, "", 1, "", "first")[0].PublishIntentID; got != d.PublishIntent.ID {
		t.Fatalf("new pending intent not indexed: %q", got)
	}
}
