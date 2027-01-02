package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func inlineSeverityFindings() []finding.Finding {
	high := postTestFinding()
	info := finding.Finding{ID: "finfo", Kind: finding.KindBug, Severity: finding.SeverityInfo, Path: "z.go", StartLine: 20, EndLine: 20, Title: "info nit", Scenario: "info scenario", Inline: true}
	return []finding.Finding{high, info}
}

func reviewPayload(t *testing.T, ts *postTestServer) (string, []gh.ReviewComment) {
	t.Helper()
	var payload struct {
		Body     string             `json:"body"`
		Comments []gh.ReviewComment `json:"comments"`
	}
	if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	return payload.Body, payload.Comments
}

func TestPostSnapshotsInlineMinSeverity(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			ctx := context.Background()
			db := lf.open(t)
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			d := savePostTestDraft(t, db, inlineSeverityFindings())
			deps := postDeps(db, ts)
			deps.Config.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityWarning}}
			if _, err := Post(ctx, deps, d.ID, nil, confirmYes); err != nil {
				t.Fatal(err)
			}
			body, comments := reviewPayload(t, ts)
			if len(comments) != 1 || !strings.Contains(body, "Finding details (1)") {
				t.Fatalf("comments=%d body:\n%s", len(comments), body)
			}
			loaded, err := db.LoadDraft(d.ID)
			if err != nil || loaded.Posted == nil {
				t.Fatalf("loaded %#v, %v", loaded, err)
			}
			if loaded.Posted.InlineMinSeverity != store.InlineMinSeverityWarning {
				t.Fatalf("posted snapshot = %q, want warning", loaded.Posted.InlineMinSeverity)
			}
			deps.Config.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityInfo}}
			if got := store.DraftInlineMinSeverity(loaded, deps.Config); got != store.InlineMinSeverityWarning {
				t.Fatalf("published draft followed live config: %q", got)
			}
			preview, err := PreviewDraft(db, loaded, nil)
			if err != nil || !strings.Contains(preview, "Finding details (1)") {
				t.Fatalf("published preview changed after config edit: %v\n%s", err, preview)
			}
		})
	}
}

func TestPendingIntentKeepsInlineMinSeveritySnapshotAcrossReconcile(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			ctx := context.Background()
			db := lf.open(t)
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.loseReviewResponse = true
			findings := inlineSeverityFindings()
			low := finding.Finding{ID: "flow", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "y.go", StartLine: 15, EndLine: 15, Title: "low nit", Scenario: "low scenario", Inline: true}
			findings = append(findings, low)
			d := savePostTestDraft(t, db, findings)
			deps := postDeps(db, ts)
			deps.Config.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityError}}
			if _, err := Post(ctx, deps, d.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("lost response: %v", err)
			}
			pending, err := db.LoadDraft(d.ID)
			if err != nil || pending.PublishIntent == nil {
				t.Fatalf("pending draft: %#v, %v", pending, err)
			}
			if pending.PublishIntent.InlineMinSeverity != store.InlineMinSeverityError {
				t.Fatalf("intent snapshot = %q, want error", pending.PublishIntent.InlineMinSeverity)
			}
			deps.Config.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityInfo}}
			preview, err := PreviewDraft(db, pending, nil)
			if err != nil || !strings.Contains(preview, "Finding details (2)") {
				t.Fatalf("pending preview did not keep snapshot: %v\n%s", err, preview)
			}
			result, err := Reconcile(ctx, deps, d.ID, pending.PublishIntent.ID)
			if err != nil || !result.Reconciled {
				t.Fatalf("reconcile: %#v, %v", result, err)
			}
			loaded, err := db.LoadDraft(d.ID)
			if err != nil || loaded.Posted == nil {
				t.Fatalf("reconciled draft: %#v, %v", loaded, err)
			}
			if loaded.Posted.InlineMinSeverity != store.InlineMinSeverityError {
				t.Fatalf("reconciled snapshot = %q, want error", loaded.Posted.InlineMinSeverity)
			}
			review, err := PreviewDraftReview(db, loaded, nil)
			if err != nil || !strings.Contains(review.Body, "Finding details (2)") || len(review.Comments) != 1 {
				t.Fatalf("reconciled review: %#v, %v", review, err)
			}
			if _, posts := ts.counts(); posts != 1 {
				t.Fatalf("review POSTs: %d", posts)
			}
		})
	}
}

func TestLegacyMediumPublishIntentReconcilesLegacyLowFindingWithoutInlineComment(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			ctx := context.Background()
			db := lf.open(t)
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.loseReviewResponse = true
			med := finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.Severity("medium"), Path: "x.go", StartLine: 10, EndLine: 10, Title: "legacy med", Scenario: "med scenario", Inline: true}
			low := finding.Finding{ID: "flow", Kind: finding.KindBug, Severity: finding.Severity("low"), Path: "y.go", StartLine: 15, EndLine: 15, Title: "legacy low", Scenario: "low scenario", Inline: true}
			d := savePostTestDraft(t, db, []finding.Finding{med, low})
			d.PublishIntent = &store.PublishIntent{ID: "legacy-intent", InlineMinSeverity: "medium"}
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			// Simulate the review already submitted on GitHub under the old
			// five-level threshold where "low" was folded and only "medium"
			// received an inline comment.
			deps := postDeps(db, ts)
			review, err := PreviewDraftReview(db, d, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(review.Comments) != 1 || !strings.Contains(review.Comments[0].Body, "legacy med") {
				t.Fatalf("legacy medium intent preview comments = %#v", review.Comments)
			}
			review.Body = strings.TrimSpace(review.Body) + "\n\n" + publishMarker(d.PublishIntent.ID)
			if _, err := deps.GitHub.CreateReview(ctx, "o", "r", 7, review); err != nil && !errors.Is(err, store.ErrPublishPending) {
				// loseReviewResponse causes CreateReview to return EOF after recording the review on ts.
			}
			result, err := Reconcile(ctx, deps, d.ID, d.PublishIntent.ID)
			if err != nil || !result.Reconciled {
				t.Fatalf("reconcile legacy medium intent: %#v, %v", result, err)
			}
			loaded, err := db.LoadDraft(d.ID)
			if err != nil || loaded.Posted == nil || loaded.PublishIntent != nil {
				t.Fatalf("reconciled draft still pending or unposted: %#v, %v", loaded, err)
			}
			if loaded.Posted.InlineMinSeverity != "medium" {
				t.Fatalf("reconciled snapshot = %q, want medium", loaded.Posted.InlineMinSeverity)
			}
		})
	}
}

func TestFoldedFindingsRecheckAndResolution(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			ctx := context.Background()
			db := lf.open(t)
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			deps := postDeps(db, ts)
			deps.Config.Repos = []store.RepoConfig{{Name: "o/r", InlineMinSeverity: store.InlineMinSeverityCritical}}
			if _, err := Post(ctx, deps, d.ID, nil, confirmYes); err != nil {
				t.Fatal(err)
			}
			body, comments := reviewPayload(t, ts)
			if len(comments) != 0 || !strings.Contains(body, "Finding details (1)") || !strings.Contains(body, "[error] **bug title**") {
				t.Fatalf("comments=%d body:\n%s", len(comments), body)
			}
			rows, err := db.PRFindings("o/r", 7)
			if err != nil || len(rows) != 1 || rows[0].CommentID != 0 || rows[0].Status != store.PRFindingOpen {
				t.Fatalf("folded ledger rows: %#v, %v", rows, err)
			}
			// The next round carries the folded finding as a recheck without
			// an original inline comment link.
			second := savePostTestDraft(t, db, nil)
			preview, err := PreviewDraft(db, second, nil)
			if err != nil || !strings.Contains(preview, "**Open:** bug title (`x.go:10`)") || strings.Contains(preview, "#discussion_r") {
				t.Fatalf("folded recheck preview: %v\n%s", err, preview)
			}
			if _, err := Post(ctx, deps, second.ID, nil, confirmYes); err != nil {
				t.Fatal(err)
			}
			body, comments = reviewPayload(t, ts)
			if len(comments) != 0 || !strings.Contains(body, "**Open:** bug title (`x.go:10`)") || strings.Contains(body, "#discussion_r") {
				t.Fatalf("folded recheck posted: comments=%d body:\n%s", len(comments), body)
			}
			// A resolved folded finding goes into the body and touches no thread.
			if err := db.SetPRFindingStatus("o/r", 7, "f1", finding.RecheckResolved, second.HeadSHA); err != nil {
				t.Fatal(err)
			}
			third := second
			third.ID = ""
			third.Rechecks = []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved, Severity: finding.SeverityError, Title: "bug title", Path: "x.go", StartLine: 10, EndLine: 12, Note: "fixed"}}
			if err := db.SaveDraft(&third); err != nil {
				t.Fatal(err)
			}
			if _, err := Post(ctx, deps, third.ID, nil, confirmYes); err != nil {
				t.Fatal(err)
			}
			body, comments = reviewPayload(t, ts)
			if len(comments) != 0 || !strings.Contains(body, "<summary>Resolved (") || !strings.Contains(body, "bug title") || strings.Contains(body, "#discussion_r") {
				t.Fatalf("resolved folded finding posted: comments=%d body:\n%s", len(comments), body)
			}
			ts.mu.Lock()
			replies := ts.replyPosts
			ts.mu.Unlock()
			if replies != 0 {
				t.Fatalf("folded finding created %d thread replies", replies)
			}
			rows, err = db.PRFindings("o/r", 7)
			if err != nil || len(rows) != 1 || rows[0].Status != finding.RecheckResolved || rows[0].CommentID != 0 {
				t.Fatalf("resolved ledger rows: %#v, %v", rows, err)
			}
		})
	}
}

func TestSummaryOnlyPreservesPriorRoot(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			db := lf.open(t)
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			deps := postDeps(db, ts)
			var original string
			for _, setting := range []string{"warning", "none"} {
				deps.Config.InlineMinSeverity = setting
				d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
				if _, err := Post(t.Context(), deps, d.ID, nil, confirmYes); err != nil {
					t.Fatal(err)
				}
				rows, err := db.PRFindings("o/r", 7)
				if err != nil || len(rows) != 1 || rows[0].CommentID == 0 {
					t.Fatalf("%s ledger %+v %v", setting, rows, err)
				}
				if setting == "warning" {
					original = d.ID
				}
				if rows[0].PostedDraftID != original {
					t.Fatalf("root transferred to %s", rows[0].PostedDraftID)
				}
				if setting == "none" {
					body, comments := reviewPayload(t, ts)
					if len(comments) != 0 || !strings.Contains(body, "bug title") {
						t.Fatal(body)
					}
				}
			}
		})
	}
}

func TestSummaryOverflowReleasesIntent(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			db := lf.open(t)
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			deps := postDeps(db, ts)
			deps.Config.InlineMinSeverity = "none"
			var findings []finding.Finding
			for i := range 500 {
				f := postTestFinding()
				f.ID = fmt.Sprintf("f%d", i)
				f.Title = strings.Repeat("a", 180)
				findings = append(findings, f)
			}
			d := savePostTestDraft(t, db, findings)
			if _, err := Post(t.Context(), deps, d.ID, nil, confirmYes); err == nil || !strings.Contains(err.Error(), "summary exceeds") {
				t.Fatalf("expected preflight failure, got %v", err)
			}
			got, err := db.LoadDraft(d.ID)
			if err != nil || got.PublishIntent != nil || got.Posted != nil || len(ts.requestPayload()) != 0 {
				t.Fatalf("preflight left a pending or published draft: %v", err)
			}
		})
	}
}
