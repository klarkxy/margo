package state

import (
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestSortDocDraftsTieBreakingAndStability(t *testing.T) {
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	t0Plus2 := t0.In(time.FixedZone("UTC+2", 2*3600))
	t1 := t0.Add(time.Minute)

	doc := &PRDoc{
		Drafts: []store.Draft{
			{ID: "d2", CreatedAt: t1, HeadSHA: "late"},
			{ID: "d1", CreatedAt: t0, HeadSHA: "first-d1"},
			{ID: "d0", CreatedAt: t0Plus2, HeadSHA: "same-instant-id0"},
			{ID: "d1", CreatedAt: t0Plus2, HeadSHA: "second-d1"},
		},
	}

	sortDocDrafts(doc)

	got := make([]string, len(doc.Drafts))
	for i, d := range doc.Drafts {
		got[i] = d.ID + ":" + d.HeadSHA
	}
	want := []string{
		"d0:same-instant-id0",
		"d1:first-d1",
		"d1:second-d1",
		"d2:late",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("sortDocDrafts order = %v, want %v", got, want)
	}
}
