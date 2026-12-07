package api

import (
	"context"
	"fmt"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestDraftsPagingCursorWalksAllPages(t *testing.T) {
	f := newAPIFixture(t)
	for i := 0; i < 5; i++ {
		d := store.Draft{ID: fmt.Sprintf("page-draft-%d", i), Owner: "o", Repo: "r", Number: i + 1}
		if err := f.db.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	seen := map[string]bool{}
	var before string
	for page := 0; page < 10; page++ {
		summaries, err := client.DraftsPaged(ctx, 2, before)
		if err != nil {
			t.Fatal(err)
		}
		if len(summaries) == 0 {
			break
		}
		for _, sum := range summaries {
			if seen[sum.ID] {
				t.Fatalf("draft %s returned twice", sum.ID)
			}
			seen[sum.ID] = true
		}
		last := summaries[len(summaries)-1]
		before = fmt.Sprintf("%d:%s", last.CreatedAt.UnixMilli(), last.ID)
	}
	if len(seen) != 5 {
		t.Fatalf("paging saw %d drafts, want 5", len(seen))
	}
}
