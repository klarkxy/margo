package api

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func inlineSeverityDraft(id, repo string) store.Draft {
	return store.Draft{
		ID: id, Owner: "o", Repo: repo, Number: 7, HeadSHA: "abcdef1234567890", Language: "en",
		Findings: []finding.Finding{
			{ID: "fhigh", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "x.go", StartLine: 10, EndLine: 10, Title: "high bug", Scenario: "high scenario", Inline: true},
			{ID: "flow", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "y.go", StartLine: 20, EndLine: 20, Title: "low bug", Scenario: "low scenario", Inline: true},
			{ID: "finfo", Kind: finding.KindBug, Severity: finding.SeverityInfo, Path: "z.go", StartLine: 30, EndLine: 30, Title: "info nit", Scenario: "info scenario", Inline: true},
		},
	}
}

func TestDraftPreviewFollowsLiveInlineMinSeverity(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{Config: func(cfg *store.Config) {
		cfg.InlineMinSeverity = store.InlineMinSeverityWarning
		cfg.Repos = []store.RepoConfig{
			{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityError},
			{Name: "o/info", InlineMinSeverity: store.InlineMinSeverityInfo},
			{Name: "o/global"},
		}
	}}, stubRepoInfo{})
	drafts := map[string]store.Draft{
		"inline-global": inlineSeverityDraft("inline-global", "global"),
		"inline-repo":   inlineSeverityDraft("inline-repo", "r"),
		"inline-info":   inlineSeverityDraft("inline-info", "info"),
	}
	for _, d := range drafts {
		copy := d
		if err := f.harness.Book.SaveDraft(&copy); err != nil {
			t.Fatal(err)
		}
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, globalPreview, err := client.DraftPreview(ctx, drafts["inline-global"].ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(globalPreview, "Finding details (1)") || strings.Contains(globalPreview, "\nz.go:30\n<!-- margo") {
		t.Fatalf("global default preview:\n%s", globalPreview)
	}
	globalReview, err := client.DraftReview(ctx, drafts["inline-global"].ID, nil)
	if err != nil || len(globalReview.Comments) != 2 {
		t.Fatalf("global default inline comments = %d, %v", len(globalReview.Comments), err)
	}
	_, repoPreview, err := client.DraftPreview(ctx, drafts["inline-repo"].ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(repoPreview, "Finding details (2)") || !strings.Contains(repoPreview, "low bug") {
		t.Fatalf("repo medium preview:\n%s", repoPreview)
	}
	repoReview, err := client.DraftReview(ctx, drafts["inline-repo"].ID, nil)
	if err != nil || len(repoReview.Comments) != 1 {
		t.Fatalf("repo medium inline comments = %d, %v", len(repoReview.Comments), err)
	}
	_, infoPreview, err := client.DraftPreview(ctx, drafts["inline-info"].ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(infoPreview, "Finding details") || !strings.Contains(infoPreview, "\nz.go:30\n<!-- margo") {
		t.Fatalf("repo info preview:\n%s", infoPreview)
	}
	infoReview, err := client.DraftReview(ctx, drafts["inline-info"].ID, nil)
	if err != nil || len(infoReview.Comments) != 3 {
		t.Fatalf("repo info inline comments = %d, %v", len(infoReview.Comments), err)
	}
}

func TestDraftPreviewKeepsPublishedInlineMinSeveritySnapshot(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{Config: func(cfg *store.Config) {
		cfg.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityInfo}}
	}}, stubRepoInfo{})
	posted := inlineSeverityDraft("inline-posted", "r")
	posted.Posted = &store.PostRecord{ReviewID: 1, HTMLURL: "https://example.invalid/review/1", InlineMinSeverity: store.InlineMinSeverityError}
	legacy := inlineSeverityDraft("inline-legacy", "r")
	legacy.Posted = &store.PostRecord{ReviewID: 2, HTMLURL: "https://example.invalid/review/2"}
	pending := inlineSeverityDraft("inline-pending", "r")
	pending.PublishIntent = &store.PublishIntent{ID: "intent"}
	pendingSnapshot := inlineSeverityDraft("inline-pending-snapshot", "r")
	pendingSnapshot.PublishIntent = &store.PublishIntent{ID: "intent-2", InlineMinSeverity: store.InlineMinSeverityError}
	for _, d := range []*store.Draft{&posted, &legacy, &pending, &pendingSnapshot} {
		if err := f.harness.Book.SaveDraft(d); err != nil {
			t.Fatal(err)
		}
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, preview, err := client.DraftPreview(ctx, posted.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview, "Finding details (2)") {
		t.Fatalf("published snapshot overridden by live config:\n%s", preview)
	}
	_, preview, err = client.DraftPreview(ctx, legacy.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(preview, "Finding details") {
		t.Fatalf("legacy published record without snapshot should render as info:\n%s", preview)
	}
	_, preview, err = client.DraftPreview(ctx, pending.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(preview, "Finding details") {
		t.Fatalf("legacy pending intent without snapshot should render as info:\n%s", preview)
	}
	_, preview, err = client.DraftPreview(ctx, pendingSnapshot.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview, "Finding details (2)") {
		t.Fatalf("pending intent snapshot overridden by live config:\n%s", preview)
	}
}
