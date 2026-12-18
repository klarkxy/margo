package api

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func inlineSeverityDraft(id string) store.Draft {
	return store.Draft{
		ID: id, Owner: "o", Repo: "r", Number: 7, HeadSHA: "abcdef1234567890", Language: "en",
		Findings: []finding.Finding{
			{ID: "fhigh", Kind: finding.KindBug, Severity: finding.SeverityHigh, Path: "x.go", StartLine: 10, EndLine: 10, Title: "high bug", Scenario: "high scenario", Inline: true},
			{ID: "flow", Kind: finding.KindBug, Severity: finding.SeverityLow, Path: "y.go", StartLine: 20, EndLine: 20, Title: "low bug", Scenario: "low scenario", Inline: true},
			{ID: "finfo", Kind: finding.KindBug, Severity: finding.SeverityInfo, Path: "z.go", StartLine: 30, EndLine: 30, Title: "info nit", Scenario: "info scenario", Inline: true},
		},
	}
}

func TestDraftPreviewFollowsLiveInlineMinSeverity(t *testing.T) {
	f := newAPIFixture(t)
	draft := inlineSeverityDraft("inline-live")
	if err := f.harness.Book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, preview, err := client.DraftPreview(ctx, draft.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview, "1 minor findings") || strings.Contains(preview, "\nz.go:30\n<!-- margo") {
		t.Fatalf("default threshold preview:\n%s", preview)
	}
	review, err := client.DraftReview(ctx, draft.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(review.Comments) != 2 {
		t.Fatalf("default threshold inline comments = %d, want 2", len(review.Comments))
	}
	f.harness.Cfg.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityInfo}}
	_, preview, err = client.DraftPreview(ctx, draft.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(preview, "minor findings") || !strings.Contains(preview, "\nz.go:30\n<!-- margo") {
		t.Fatalf("info override preview:\n%s", preview)
	}
	review, err = client.DraftReview(ctx, draft.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(review.Comments) != 3 {
		t.Fatalf("info override inline comments = %d, want 3", len(review.Comments))
	}
	f.harness.Cfg.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityMedium}}
	_, preview, err = client.DraftPreview(ctx, draft.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview, "2 minor findings") || !strings.Contains(preview, "low bug") {
		t.Fatalf("medium override preview:\n%s", preview)
	}
	review, err = client.DraftReview(ctx, draft.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(review.Comments) != 1 {
		t.Fatalf("medium override inline comments = %d, want 1", len(review.Comments))
	}
}

func TestDraftPreviewKeepsPublishedInlineMinSeveritySnapshot(t *testing.T) {
	f := newAPIFixture(t)
	f.harness.Cfg.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityMedium}}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	posted := inlineSeverityDraft("inline-posted")
	posted.Posted = &store.PostRecord{ReviewID: 1, HTMLURL: "https://example.invalid/review/1", InlineMinSeverity: store.InlineMinSeverityInfo}
	if err := f.harness.Book.SaveDraft(&posted); err != nil {
		t.Fatal(err)
	}
	_, preview, err := client.DraftPreview(ctx, posted.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(preview, "minor findings") {
		t.Fatalf("published snapshot overridden by live config:\n%s", preview)
	}
	legacy := inlineSeverityDraft("inline-legacy")
	legacy.Posted = &store.PostRecord{ReviewID: 2, HTMLURL: "https://example.invalid/review/2"}
	if err := f.harness.Book.SaveDraft(&legacy); err != nil {
		t.Fatal(err)
	}
	_, preview, err = client.DraftPreview(ctx, legacy.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(preview, "minor findings") {
		t.Fatalf("legacy published record without snapshot should render as info:\n%s", preview)
	}
	pending := inlineSeverityDraft("inline-pending")
	pending.PublishIntent = &store.PublishIntent{ID: "intent"}
	if err := f.harness.Book.SaveDraft(&pending); err != nil {
		t.Fatal(err)
	}
	_, preview, err = client.DraftPreview(ctx, pending.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(preview, "minor findings") {
		t.Fatalf("legacy pending intent without snapshot should render as info:\n%s", preview)
	}
}
