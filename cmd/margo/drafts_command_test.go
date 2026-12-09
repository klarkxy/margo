package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestDraftPreviewMatchesPostAndRejectsUnknownDropIDs(t *testing.T) {
	ghStub := &cliGitHubStub{}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, nil)

	var code int
	previewOut, _ := captureOutput(t, func() { code = runDrafts([]string{"preview", d.ID, "--json"}) })
	if code != 0 || !strings.Contains(previewOut, `"comments"`) || !strings.Contains(previewOut, "high") {
		t.Fatalf("preview exit=%d out=%q", code, previewOut)
	}
	text, _ := captureOutput(t, func() { code = runDrafts([]string{"preview", d.ID}) })
	if code != 0 || !strings.Contains(text, "Review body:") || !strings.Contains(text, "Inline comments:") {
		t.Fatalf("text preview exit=%d out=%q", code, text)
	}

	postCode, postOut, postErr := runPostCapture([]string{d.ID, "--yes", "--json"})
	if postCode != 0 || ghStub.posts.Load() != 1 || !strings.Contains(postOut, `"review_id":42`) {
		t.Fatalf("post exit=%d posts=%d out=%q err=%q", postCode, ghStub.posts.Load(), postOut, postErr)
	}
	if !strings.Contains(ghStub.review.Body, "Margo review of head") || len(ghStub.review.Comments) != 2 {
		t.Fatalf("posted review does not match preview payload: %+v", ghStub.review)
	}

	_, stderr := captureOutput(t, func() { code = runDrafts([]string{"preview", d.ID, "--drop", "missing"}) })
	if code != 2 || !strings.Contains(stderr, "unknown drop ids") {
		t.Fatalf("unknown drop exit=%d stderr=%q", code, stderr)
	}
}

func TestPostUsesSavedPublicationInputsWhenDropsOmitted(t *testing.T) {
	ghStub := &cliGitHubStub{}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, func(d *store.Draft) { d.RetryDrops = []string{"low"} })
	if _, err := fixture.client.PostDraft(context.Background(), d.ID, nil); err != nil {
		t.Fatalf("service post with saved drops: %v", err)
	}
	if ghStub.posts.Load() != 1 || len(ghStub.review.Comments) != 1 || !strings.Contains(ghStub.review.Comments[0].Body, `"id":"high"`) {
		t.Fatalf("saved retry drops were not used: posts=%d comments=%+v", ghStub.posts.Load(), ghStub.review.Comments)
	}
}

func TestDraftsListShowAndDiscardThroughService(t *testing.T) {
	fixture := newCLIServiceFixture(t, nil, nil)
	d := seedPostDraft(t, fixture, nil)
	var code int
	out, _ := captureOutput(t, func() { code = runDrafts(nil) })
	if code != 0 || !strings.Contains(out, d.ID) {
		t.Fatalf("list exit=%d out=%q", code, out)
	}
	out, _ = captureOutput(t, func() { code = runDrafts([]string{d.ID}) })
	if code != 0 || !strings.Contains(out, "high") {
		t.Fatalf("show exit=%d out=%q", code, out)
	}
	out, _ = captureOutput(t, func() { code = runDiscard([]string{d.ID}) })
	if code != 0 || !strings.Contains(out, "Discarded draft") {
		t.Fatalf("discard exit=%d out=%q", code, out)
	}
	loaded, err := fixture.harness.Book.LoadDraft(d.ID)
	if err != nil || loaded.Status != store.DraftDiscarded {
		t.Fatalf("discarded draft status=%q err=%v", loaded.Status, err)
	}
}

func TestDropEmptyClearsRetryDropsInPreviewAndPost(t *testing.T) {
	ghStub := &cliGitHubStub{}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, func(d *store.Draft) { d.RetryDrops = []string{"low"} })

	var code int
	var preview struct {
		Comments []gh.ReviewComment `json:"comments"`
	}
	// Default preview omits RetryDrops ("low").
	defaultOut, _ := captureOutput(t, func() { code = runDrafts([]string{"preview", d.ID, "--json"}) })
	if code != 0 || json.Unmarshal([]byte(defaultOut), &preview) != nil || len(preview.Comments) != 1 || !strings.Contains(preview.Comments[0].Body, `"id":"high"`) {
		t.Fatalf("default preview should honor RetryDrops: exit=%d comments=%+v out=%q", code, preview.Comments, defaultOut)
	}

	// `margo drafts preview <id> --drop ""` clears RetryDrops so both findings appear.
	preview.Comments = nil
	clearedOut, stderr := captureOutput(t, func() { code = runDrafts([]string{"preview", d.ID, "--drop", "", "--json"}) })
	if code != 0 || json.Unmarshal([]byte(clearedOut), &preview) != nil || len(preview.Comments) != 2 {
		t.Fatalf("preview --drop '' exit=%d comments=%+v out=%q stderr=%q", code, preview.Comments, clearedOut, stderr)
	}

	// `margo post <id> --drop "" --yes` previews AND posts both findings consistently.
	postCode, postOut, postErr := runPostCapture([]string{d.ID, "--drop", "", "--yes"})
	if postCode != 0 || ghStub.posts.Load() != 1 {
		t.Fatalf("post --drop '' exit=%d posts=%d out=%q err=%q", postCode, ghStub.posts.Load(), postOut, postErr)
	}
	if !strings.Contains(postOut, `<!-- margo {"id":"low",`) {
		t.Fatalf("post --drop '' preview omitted previously dropped finding:\n%s", postOut)
	}
	if len(ghStub.review.Comments) != 2 {
		t.Fatalf("post --drop '' posted %d comments, want 2: %+v", len(ghStub.review.Comments), ghStub.review.Comments)
	}
}
