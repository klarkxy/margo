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
			Severity:  finding.SeverityHigh,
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
		Draft:      draft,
		BodySuffix: "<!-- margo-publish:test -->",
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
	if !strings.Contains((*recorded)[0].Body, "<!-- margo-publish:test -->") {
		t.Fatalf("primary batch missing publish marker: %q", (*recorded)[0].Body)
	}
	if (*recorded)[1].Body != "" || (*recorded)[2].Body != "" {
		t.Fatalf("continuation batches should have empty body, got %q and %q", (*recorded)[1].Body, (*recorded)[2].Body)
	}
	if res.Primary.ID != 100 || len(res.Reviews) != 3 || len(res.PostedComments) != 125 || len(res.Quarantined) != 0 {
		t.Fatalf("unexpected PublishResult: primary=%d reviews=%d postedComments=%d quarantined=%d",
			res.Primary.ID, len(res.Reviews), len(res.PostedComments), len(res.Quarantined))
	}
	for i, c := range res.PostedComments {
		if c.Line != i+1 {
			t.Fatalf("comment %d out of order: line=%d want %d", i, c.Line, i+1)
		}
	}
}

func TestPublishGitHubReviewQuarantinesSingle422AndRebatches(t *testing.T) {
	t.Run("first comment invalid via generic line 422 rebuilds primary body and rebatches", func(t *testing.T) {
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
		if len(res.Reviews) != 1 {
			t.Fatalf("expected 1 submitted review after re-batching, got %d", len(res.Reviews))
		}
		if len(res.PostedComments) != 7 || len(res.Quarantined) != 1 || res.Quarantined[0].ID != "f001" {
			t.Fatalf("unexpected quarantine outcome: posted=%d quarantined=%#v", len(res.PostedComments), res.Quarantined)
		}
		lastReq := (*recorded)[len(*recorded)-1]
		if len(lastReq.Comments) != 7 {
			t.Fatalf("re-batched request had %d comments, want 7", len(lastReq.Comments))
		}
		if !strings.Contains(lastReq.Body, "## Findings not attachable to changed lines") || !strings.Contains(lastReq.Body, "Finding 001") {
			t.Fatalf("primary body missing degraded finding:\n%s", lastReq.Body)
		}
		if !strings.Contains(lastReq.Body, "8 findings, 7 inline comments") {
			t.Fatalf("primary body summary count not updated:\n%s", lastReq.Body)
		}
	})

	t.Run("middle comment invalid in multi-batch publish quarantines only invalid line", func(t *testing.T) {
		draft := makeInlineDraft(60)
		client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
			for _, c := range req.Comments {
				if c.Line == 37 {
					return http.StatusUnprocessableEntity, map[string]any{
						"message": "Validation Failed",
						"errors": []map[string]any{{
							"resource": "PullRequestReviewComment",
							"field":    "pull_request_review_comment.line",
							"message":  "Line could not be resolved",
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
		// Final successful request should carry the degraded finding #37 and re-batched [38..60].
		lastReq := (*recorded)[len(*recorded)-1]
		if len(lastReq.Comments) != 23 {
			t.Fatalf("re-batched tail had %d comments, want 23 (lines 38..60)", len(lastReq.Comments))
		}
		if !strings.Contains(lastReq.Body, "Finding 037") {
			t.Fatalf("degraded finding 037 missing from follow-up body:\n%s", lastReq.Body)
		}
	})

	t.Run("explicit comments[idx] 422 quarantines directly in 2 calls", func(t *testing.T) {
		draft := makeInlineDraft(6)
		client, recorded := newOfflineGitHubMock(t, func(req recordedReviewRequest, _ int) (int, any) {
			for i, c := range req.Comments {
				if c.Line == 4 {
					return http.StatusUnprocessableEntity, map[string]any{
						"message": "Validation Failed",
						"errors": []map[string]any{{
							"field":   fmt.Sprintf("comments[%d].line", i),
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
		if len(*recorded) != 2 {
			t.Fatalf("expected 2 HTTP calls with indexed 422 fast path, got %d", len(*recorded))
		}
		if len(res.PostedComments) != 5 || len(res.Quarantined) != 1 || res.Quarantined[0].ID != "f004" {
			t.Fatalf("unexpected result: posted=%d quarantined=%#v", len(res.PostedComments), res.Quarantined)
		}
	})

	t.Run("all comments invalid degrades entire review to body-only", func(t *testing.T) {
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

func TestPublishGitHubReviewPartialFailureTrimsUnsentPosted(t *testing.T) {
	draft := makeInlineDraft(60)
	client, _ := newOfflineGitHubMock(t, func(_ recordedReviewRequest, attempt int) (int, any) {
		if attempt == 1 {
			return http.StatusOK, nil
		}
		return http.StatusInternalServerError, map[string]any{"message": "server error"}
	})

	res, err := PublishGitHubReview(context.Background(), client, PublishOptions{Draft: draft})
	if err == nil {
		t.Fatal("expected error from failing second batch")
	}
	if res.Primary.ID != 100 || len(res.PostedComments) != 50 || len(res.Posted) != 50 {
		t.Fatalf("expected partial primary result with 50 posted findings, got primary=%d comments=%d posted=%d",
			res.Primary.ID, len(res.PostedComments), len(res.Posted))
	}
}
