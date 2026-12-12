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
