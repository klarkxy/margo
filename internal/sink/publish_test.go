package sink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type recordedReviewRequest struct {
	CommitID string             `json:"commit_id"`
	Body     string             `json:"body"`
	Event    string             `json:"event"`
	Comments []gh.ReviewComment `json:"comments"`
}

func makeInlineDraft(n int) store.Draft {
	findings := make([]finding.Finding, n)
	for i := 0; i < n; i++ {
		findings[i] = finding.Finding{
			ID:        fmt.Sprintf("f%03d", i+1),
			Kind:      finding.KindBug,
			Severity:  finding.SeverityError,
			Path:      "pkg/file.go",
			StartLine: i + 1,
			EndLine:   i + 1,
			Title:     fmt.Sprintf("Finding %03d", i+1),
			Scenario:  fmt.Sprintf("Scenario %03d", i+1),
			Inline:    true,
		}
	}
	return store.Draft{
		ID:       "draft-batch",
		Owner:    "owner",
		Repo:     "repo",
		Number:   7,
		HeadSHA:  "abcdef1234567890",
		Language: "en",
		Findings: findings,
	}
}

func newOfflineGitHubMock(t *testing.T, handler func(req recordedReviewRequest, attempt int) (int, any)) (*gh.Client, *[]recordedReviewRequest) {
	t.Helper()
	var mu sync.Mutex
	var recorded []recordedReviewRequest
	nextID := int64(100)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/owner/repo/pulls/7/reviews" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		var req recordedReviewRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		recorded = append(recorded, req)
		attempt := len(recorded)
		mu.Unlock()

		status, resp := handler(req, attempt)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if resp == nil && status >= 200 && status < 300 {
			mu.Lock()
			id := nextID
			nextID++
			mu.Unlock()
			resp = map[string]any{
				"id":           id,
				"html_url":     fmt.Sprintf("https://github.com/owner/repo/pull/7#pullrequestreview-%d", id),
				"submitted_at": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(ts.Close)
	client := &gh.Client{
		BaseURL: ts.URL,
		Token:   "test-token",
		HTTP:    ts.Client(),
	}
	return client, &recorded
}

func TestPublishGitHubReviewBatchesBy50Comments(t *testing.T) {
	draft := makeInlineDraft(125)
	client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
		if len(req.Comments) > MaxGitHubReviewComments {
			return http.StatusUnprocessableEntity, map[string]any{"message": "too many comments"}
		}
		return http.StatusOK, nil
	})

	res, err := PublishGitHubReview(context.Background(), client, PublishOptions{
		Draft:          draft,
		BodySuffix:     PublishMarker("intent-1"),
		PartBodySuffix: PublishPartMarker("intent-1"),
	})
	if err != nil {
		t.Fatalf("PublishGitHubReview error: %v", err)
	}
	if len(*recorded) != 3 {
		t.Fatalf("got %d HTTP calls, want 3", len(*recorded))
	}
	wantSizes := []int{50, 50, 25}
	for i, want := range wantSizes {
		if got := len((*recorded)[i].Comments); got != want {
			t.Errorf("batch %d had %d comments, want %d", i, got, want)
		}
	}
	if (*recorded)[0].Body != PublishPartMarker("intent-1") || (*recorded)[1].Body != PublishPartMarker("intent-1") {
		t.Fatalf("intermediate batches missing part marker: %q and %q", (*recorded)[0].Body, (*recorded)[1].Body)
	}
	if !strings.Contains((*recorded)[2].Body, PublishMarker("intent-1")) ||
		!strings.Contains((*recorded)[2].Body, "**125 findings**") ||
		!strings.Contains((*recorded)[2].Body, "125 inline)") {
		t.Fatalf("final primary batch missing summary/marker:\n%s", (*recorded)[2].Body)
	}
	if res.Primary.ID != 102 || len(res.Reviews) != 3 || len(res.PostedComments) != 125 || len(res.Quarantined) != 0 {
		t.Fatalf("unexpected PublishResult: primary=%d reviews=%d postedComments=%d quarantined=%d",
			res.Primary.ID, len(res.Reviews), len(res.PostedComments), len(res.Quarantined))
	}
	for i, c := range res.PostedComments {
		if c.Line != i+1 {
			t.Fatalf("comment %d out of order: line=%d want %d", i, c.Line, i+1)
		}
	}
}

func TestPublishGitHubReviewQuarantinesSingle422AndKeepsExactPrimarySummary(t *testing.T) {
	t.Run("generic 422 on comment 1 preserves split boundaries and posts exact final primary summary", func(t *testing.T) {
		draft := makeInlineDraft(8)
		client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
			for _, c := range req.Comments {
				if c.Line == 1 {
					return http.StatusUnprocessableEntity, map[string]any{
						"message": "Unprocessable Entity",
						"errors":  []string{"Line could not be resolved"},
					}
				}
			}
			return http.StatusOK, nil
		})

		res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
		if err != nil {
			t.Fatalf("PublishGitHubReview error: %v", err)
		}
		if len(res.PostedComments) != 7 || len(res.Quarantined) != 1 || res.Quarantined[0].ID != "f001" {
			t.Fatalf("unexpected quarantine outcome: posted=%d quarantined=%#v", len(res.PostedComments), res.Quarantined)
		}
		lastReq := (*recorded)[len(*recorded)-1]
		if !strings.Contains(lastReq.Body, "## Findings not attachable to changed lines") || !strings.Contains(lastReq.Body, "Finding 001") {
			t.Fatalf("primary body missing degraded finding:\n%s", lastReq.Body)
		}
		if !strings.Contains(lastReq.Body, "**8 findings**") || !strings.Contains(lastReq.Body, "7 inline)") {
			t.Fatalf("primary body summary count not updated:\n%s", lastReq.Body)
		}
	})

	t.Run("late comment 37 in 60-comment draft yields exact primary summary 60 findings 59 inline", func(t *testing.T) {
		draft := makeInlineDraft(60)
		client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
			for _, c := range req.Comments {
				if c.Line == 37 {
					return http.StatusUnprocessableEntity, map[string]any{
						"message": "Validation Failed",
						"errors": []map[string]any{{
							"resource": "PullRequestReviewComment",
							"field":    "line",
							"code":     "invalid",
						}},
					}
				}
			}
			return http.StatusOK, nil
		})

		res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
		if err != nil {
			t.Fatalf("PublishGitHubReview error: %v", err)
		}
		if len(res.PostedComments) != 59 {
			t.Fatalf("got %d posted comments, want 59", len(res.PostedComments))
		}
		if len(res.Quarantined) != 1 || res.Quarantined[0].ID != "f037" {
			t.Fatalf("unexpected quarantined findings: %#v", res.Quarantined)
		}
		lastReq := (*recorded)[len(*recorded)-1]
		if !strings.Contains(lastReq.Body, "**60 findings**") || !strings.Contains(lastReq.Body, "59 inline)") {
			t.Fatalf("primary summary count inaccurate after late quarantine:\n%s", lastReq.Body)
		}
		if !strings.Contains(lastReq.Body, "Finding 037") {
			t.Fatalf("degraded finding 037 missing from primary body:\n%s", lastReq.Body)
		}
	})

	t.Run("two adjacent bad comments in 50-comment batch do not restart bisection from 50", func(t *testing.T) {
		draft := makeInlineDraft(50)
		fail422 := 0
		client, _ := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
			for _, c := range req.Comments {
				if c.Line == 1 || c.Line == 2 {
					fail422++
					return http.StatusUnprocessableEntity, map[string]any{
						"message": "Unprocessable Entity",
						"errors":  []string{"Line could not be resolved"},
					}
				}
			}
			return http.StatusOK, nil
		})

		res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
		if err != nil {
			t.Fatalf("PublishGitHubReview error: %v", err)
		}
		if len(res.PostedComments) != 48 || len(res.Quarantined) != 2 {
			t.Fatalf("posted=%d quarantined=%d", len(res.PostedComments), len(res.Quarantined))
		}
		// Preserving splitStack keeps 422 calls at ~8 instead of restarting from 50 (~12+).
		if fail422 > 9 {
			t.Fatalf("expected bounded 422 calls (<=9) preserving splitStack, got %d", fail422)
		}
	})

	t.Run("explicit comments[idx] 422 probes single comment before quarantining", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  func(i int) map[string]any
		}{
			{
				name: "comments[i].line",
				err: func(i int) map[string]any {
					return map[string]any{
						"message": "Validation Failed",
						"errors": []map[string]any{{
							"field":   fmt.Sprintf("comments[%d].line", i),
							"message": "must be part of the diff",
						}},
					}
				},
			},
			{
				name: "per-comment body too long",
				err: func(i int) map[string]any {
					return map[string]any{
						"message": "Validation Failed",
						"errors": []map[string]any{{
							"resource": "PullRequestReviewComment",
							"field":    fmt.Sprintf("comments[%d].body", i),
							"message":  "Body is too long",
						}},
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				draft := makeInlineDraft(6)
				client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
					for i, c := range req.Comments {
						if c.Line == 4 {
							return http.StatusUnprocessableEntity, tc.err(i)
						}
					}
					return http.StatusOK, nil
				})
				res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
				if err != nil {
					t.Fatalf("PublishGitHubReview error: %v", err)
				}
				// 1: initial batch fails 422; 2: single-comment probe confirms 422; 3: remaining 5 succeed.
				if len(*recorded) != 3 {
					t.Fatalf("expected 3 HTTP calls with verified indexed probe, got %d", len(*recorded))
				}
				if len(res.PostedComments) != 5 || len(res.Quarantined) != 1 || res.Quarantined[0].ID != "f004" {
					t.Fatalf("unexpected result: posted=%d quarantined=%#v", len(res.PostedComments), res.Quarantined)
				}
			})
		}
	})

	t.Run("shifted comments[idx] probe prevents mis-quarantining valid comment", func(t *testing.T) {
		draft := makeInlineDraft(4)
		client, _ := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
			for _, c := range req.Comments {
				if c.Line == 4 {
					// Deliberately report wrong index 0 when batch has >1 items.
					idx := 0
					return http.StatusUnprocessableEntity, map[string]any{
						"message": "Validation Failed",
						"errors": []map[string]any{{
							"field":   fmt.Sprintf("comments[%d].line", idx),
							"message": "must be part of the diff",
						}},
					}
				}
			}
			return http.StatusOK, nil
		})
		res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
		if err != nil {
			t.Fatalf("PublishGitHubReview error: %v", err)
		}
		if len(res.PostedComments) != 3 || len(res.Quarantined) != 1 || res.Quarantined[0].ID != "f004" {
			t.Fatalf("shifted index mis-quarantined valid comment: posted=%d quarantined=%#v", len(res.PostedComments), res.Quarantined)
		}
	})

	t.Run("422 error detail field and unscoped Body is too long isolate offending comment", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body any
		}{
			{
				name: "structured detail key",
				body: map[string]any{
					"message": "Validation Failed",
					"errors": []map[string]any{{
						"resource": "PullRequestReviewComment",
						"detail":   "Line could not be resolved",
					}},
				},
			},
			{
				name: "unscoped plain Body is too long",
				body: map[string]any{
					"message": "Validation Failed",
					"errors":  []string{"Body is too long"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				draft := makeInlineDraft(4)
				client, _ := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
					for _, c := range req.Comments {
						if c.Line == 3 {
							return http.StatusUnprocessableEntity, tc.body
						}
					}
					return http.StatusOK, nil
				})
				res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
				if err != nil {
					t.Fatalf("PublishGitHubReview error: %v", err)
				}
				if len(res.PostedComments) != 3 || len(res.Quarantined) != 1 || res.Quarantined[0].ID != "f003" {
					t.Fatalf("unexpected quarantine outcome: posted=%d quarantined=%#v", len(res.PostedComments), res.Quarantined)
				}
			})
		}
	})

	t.Run("CleanupPending runs before 422 retry and aborts cleanly on cleanup error", func(t *testing.T) {
		draft := makeInlineDraft(3)
		cleanups := 0
		client, _ := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
			for _, c := range req.Comments {
				if c.Line == 2 {
					return http.StatusUnprocessableEntity, map[string]any{
						"message": "Unprocessable Entity",
						"errors":  []string{"Line could not be resolved"},
					}
				}
			}
			return http.StatusOK, nil
		})
		res, err := PublishGitHubReview(context.Background(), client, PublishOptions{
			Draft: draft,
			CleanupPending: func(context.Context, []gh.ReviewResult) error {
				cleanups++
				return nil
			},
		})
		if err != nil || cleanups == 0 || len(res.PostedComments) != 2 || len(res.Quarantined) != 1 {
			t.Fatalf("expected CleanupPending to run before retry: cleanups=%d err=%v posted=%d quarantined=%d",
				cleanups, err, len(res.PostedComments), len(res.Quarantined))
		}

		_, err = PublishGitHubReview(context.Background(), client, PublishOptions{
			Draft: draft,
			CleanupPending: func(context.Context, []gh.ReviewResult) error {
				return &gh.APIError{Method: "DELETE", Path: "/reviews/1", Status: http.StatusInternalServerError, Message: "delete pending failed"}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "delete pending failed") {
			t.Fatalf("expected cleanup error to abort retry cleanly, got %v", err)
		}
		var apiErr *gh.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
			t.Fatalf("cleanup failure must unwrap to transient 500, not original 422: %#v", apiErr)
		}
	})

	t.Run("all comments invalid degrades entire review to body-only with zero inline count and no recheck hint", func(t *testing.T) {
		draft := makeInlineDraft(3)
		client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
			if len(req.Comments) > 0 {
				return http.StatusUnprocessableEntity, map[string]any{
					"message": "Unprocessable Entity",
					"errors":  []string{"Line could not be resolved"},
				}
			}
			return http.StatusOK, nil
		})

		res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
		if err != nil {
			t.Fatalf("PublishGitHubReview error: %v", err)
		}
		if len(res.Reviews) != 1 || len(res.PostedComments) != 0 || len(res.Quarantined) != 3 {
			t.Fatalf("unexpected result: reviews=%d postedComments=%d quarantined=%d",
				len(res.Reviews), len(res.PostedComments), len(res.Quarantined))
		}
		lastReq := (*recorded)[len(*recorded)-1]
		if !strings.Contains(lastReq.Body, "**3 findings**") || !strings.Contains(lastReq.Body, "0 inline)") || strings.Contains(lastReq.Body, "/margo recheck") {
			t.Fatalf("body-only fallback has inconsistent summary/recheck hint:\n%s", lastReq.Body)
		}
		for _, title := range []string{"Finding 001", "Finding 002", "Finding 003"} {
			if !strings.Contains(lastReq.Body, title) {
				t.Errorf("body-only fallback missing %q:\n%s", title, lastReq.Body)
			}
		}
	})
}

func TestPublishGitHubReviewDoesNotQuarantineNonComment422(t *testing.T) {
	for _, tc := range []struct {
		name string
		body any
	}{
		{"stale commit sha", map[string]any{"message": "Validation Failed", "errors": []string{"Commit sha is not part of the pull request"}}},
		{"commit could not be resolved", map[string]any{"message": "Validation Failed", "errors": []string{"Commit could not be resolved"}}},
		{"review body too long", map[string]any{"message": "Validation Failed", "errors": []map[string]any{{"resource": "PullRequestReview", "field": "body", "message": "Body is too long"}}}},
		{"standalone hunk word unrelated to anchor", map[string]any{"message": "Validation Failed", "errors": []string{"repository hunk policy rejected review"}}},
		{"closed PR", map[string]any{"message": "Pull request is closed"}},
		{"generic 422 without comment detail", map[string]any{"message": "Unprocessable Entity"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft := makeInlineDraft(4)
			client, recorded := newOfflineGitHubMock(t, func(_ recordedReviewRequest, _ int) (int, any) {
				return http.StatusUnprocessableEntity, tc.body
			})
			res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
			var apiErr *gh.APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422 APIError, got %v", err)
			}
			if len(*recorded) != 1 {
				t.Fatalf("non-comment 422 should fail on first call without bisection, got %d calls", len(*recorded))
			}
			if res.Primary.ID != 0 || len(res.Quarantined) != 0 {
				t.Fatalf("unexpected result on non-comment 422: %#v", res)
			}
		})
	}
}

func TestPublishGitHubReviewFailureBeforePrimaryLeavesQuarantinedAndPostedEmpty(t *testing.T) {
	draft := makeInlineDraft(60)
	client, _ := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
		for _, c := range req.Comments {
			if c.Line == 1 {
				return http.StatusUnprocessableEntity, map[string]any{
					"message": "Validation Failed",
					"errors":  []map[string]any{{"field": "comments[0].line", "message": "must be part of the diff"}},
				}
			}
			if c.Line > 50 {
				return http.StatusInternalServerError, map[string]any{"message": "server error"}
			}
		}
		return http.StatusOK, nil
	})

	res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
	if err == nil {
		t.Fatal("expected error from failing second batch")
	}
	if res.Primary.ID != 0 || len(res.Posted) != 0 || len(res.Quarantined) != 0 {
		t.Fatalf("undelivered primary should not report Posted or Quarantined: primary=%d posted=%d quarantined=%d",
			res.Primary.ID, len(res.Posted), len(res.Quarantined))
	}
	if len(res.Reviews) != 1 || len(res.PostedComments) != 49 {
		t.Fatalf("expected 1 partial review with 49 posted comments, got reviews=%d comments=%d",
			len(res.Reviews), len(res.PostedComments))
	}
}

func TestPostedQuarantinedExcludedFromPreviewAndInlineChecks(t *testing.T) {
	d := githubDraft("en")
	d.Posted = &store.PostRecord{Quarantined: []string{"fmulti"}}
	body, comments, posted, _ := GitHubReview(d, map[string]bool{"fdropped": true}, nil)
	if len(comments) != 1 || len(posted) != 3 {
		t.Fatalf("comments=%d posted=%d", len(comments), len(posted))
	}
	if InlineFinding(d, d.Findings[0]) {
		t.Fatal("InlineFinding should return false for persisted quarantined finding")
	}
	if !strings.Contains(body, "**3 findings**") || !strings.Contains(body, "1 inline)") || !strings.Contains(body, "## Findings not attachable to changed lines") {
		t.Fatalf("body did not reflect persisted quarantine:\n%s", body)
	}
	preview := DraftPreview(d, map[string]bool{"fdropped": true}, nil)
	if strings.Contains(preview, "\nx.go:10-12\n<!-- margo") {
		t.Fatalf("preview still listed quarantined finding as inline comment:\n%s", preview)
	}
}

func TestPublishGitHubReviewOversizedPrimaryBodyFailsWithoutOrphanPartReviews(t *testing.T) {
	draft := makeInlineDraft(4)
	draft.Assessment = &finding.Assessment{
		Verdict: finding.AssessmentChangesRequested,
		Summary: strings.Repeat("primary body detail ", 40),
	}
	client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
		// Simulate server rejecting review bodies over 400 chars with unscoped
		// "Body is too long" while all inline comments are under 200 chars.
		if utf8.RuneCountInString(req.Body) > 400 {
			return http.StatusUnprocessableEntity, map[string]any{
				"message": "Validation Failed",
				"errors":  []string{"Body is too long"},
			}
		}
		return http.StatusOK, nil
	})

	res, err := PublishGitHubReview(context.Background(), client, PublishOptions{
		Draft:          draft,
		BodySuffix:     PublishMarker("intent-body-limit"),
		PartBodySuffix: PublishPartMarker("intent-body-limit"),
	})
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 APIError for oversized primary body, got %v", err)
	}
	if len(res.Reviews) != 0 || len(res.PostedComments) != 0 {
		t.Fatalf("oversized primary body must NOT post orphan part reviews: reviews=%d postedComments=%d",
			len(res.Reviews), len(res.PostedComments))
	}
	// Call 1: full batch with primaryBody fails 422; Call 2: empty-comments primaryBody probe fails 422 and stops.
	if len(*recorded) != 2 {
		t.Fatalf("expected exactly 2 calls (initial + primaryBody probe), got %d", len(*recorded))
	}
}

func TestPublishGitHubReviewTruncatesOversizedQuarantinedFindingAndPreservesMarker(t *testing.T) {
	draft := makeInlineDraft(2)
	draft.Findings[1].Scenario = strings.Repeat("x", 70000)
	marker := PublishMarker("intent-huge-quarantine")

	client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
		if utf8.RuneCountInString(req.Body) > 65536 {
			return http.StatusUnprocessableEntity, map[string]any{
				"message": "Validation Failed",
				"errors":  []string{"Body is too long"},
			}
		}
		for _, c := range req.Comments {
			if utf8.RuneCountInString(c.Body) > 65536 {
				return http.StatusUnprocessableEntity, map[string]any{
					"message": "Validation Failed",
					"errors":  []string{"Body is too long"},
				}
			}
		}
		return http.StatusOK, nil
	})

	res, err := PublishGitHubReview(context.Background(), client, PublishOptions{
		Draft:          draft,
		BodySuffix:     marker,
		PartBodySuffix: PublishPartMarker("intent-huge-quarantine"),
	})
	if err != nil {
		t.Fatalf("oversized quarantined comment should be truncated to fit primary review body: %v", err)
	}
	if len(res.Quarantined) != 1 || res.Quarantined[0].ID != "f002" {
		t.Fatalf("expected f002 quarantined, got %#v", res.Quarantined)
	}
	finalReq := (*recorded)[len(*recorded)-1]
	if utf8.RuneCountInString(finalReq.Body) > maxGitHubReviewBodyRunes {
		t.Fatalf("final primary body exceeded limit: %d runes", utf8.RuneCountInString(finalReq.Body))
	}
	if !strings.HasSuffix(strings.TrimSpace(finalReq.Body), marker) {
		t.Fatalf("final primary body lost publish marker suffix")
	}
	if !strings.Contains(finalReq.Body, "(truncated)") {
		t.Fatalf("expected quarantined giant finding to be truncated in primary body")
	}
}
