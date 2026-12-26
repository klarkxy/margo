package gh

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
)

func TestGitHubPreservesRawReviewText(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7", "/repos/o/r/issues/7":
			fmt.Fprint(w, `{"number":7,"state":"open","body":"a\r\nb\rc","comments":1}`)
		case "/repos/o/r/issues/7/comments", "/repos/o/r/pulls/7/reviews", "/repos/o/r/pulls/7/comments":
			fmt.Fprint(w, `[{"id":1,"body":"a\r\nb\rc","in_reply_to_id":2}]`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	const want = "a\r\nb\rc"
	ctx := t.Context()
	pr, err := client.GetPR(ctx, "o", "r", 7)
	if err != nil || pr.Body != want {
		t.Fatalf("pull request: %q %v", pr.Body, err)
	}
	issue, err := client.GetIssue(ctx, "o", "r", 7)
	if err != nil || issue.Body != want || len(issue.Comments) != 1 || issue.Comments[0].Body != want {
		t.Fatalf("issue: %+v %v", issue, err)
	}
	comments, err := client.DiscussionPage(ctx, "o", "r", 7, 1)
	if err != nil || len(comments) != 1 || comments[0].Body != want {
		t.Fatalf("comments: %+v %v", comments, err)
	}
	reviews, err := client.PullReviewsPage(ctx, "o", "r", 7, 1)
	if err != nil || len(reviews) != 1 || reviews[0].Body != want {
		t.Fatalf("reviews: %+v %v", reviews, err)
	}
	inline, err := client.PullReviewCommentsPage(ctx, "o", "r", 7, 1)
	if err != nil || len(inline) != 1 || inline[0].Body != want {
		t.Fatalf("inline: %+v %v", inline, err)
	}
	replies, err := client.ListPullComments(ctx, "o", "r", 7)
	if err != nil || len(replies) != 1 || replies[0].Body != want {
		t.Fatalf("replies: %+v %v", replies, err)
	}
}

func TestPullReviewsPageAndFilter(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/7/reviews" || q.Get("per_page") != "20" || q.Get("page") != "2" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, `[
			{"id":101,"user":{"login":"Fei2411"},"state":"CHANGES_REQUESTED","body":"Two P1 bugs","commit_id":"69f5263","submitted_at":"2026-12-23T04:00:00Z"},
			{"id":102,"user":{"login":"alice"},"state":"COMMENTED","body":"   ","commit_id":"69f5263","submitted_at":"2026-12-23T04:05:00Z"},
			{"id":103,"user":{"login":"bob"},"state":"PENDING","body":"draft","commit_id":"69f5263"},
			{"id":104,"user":null,"state":"approved","body":"","commit_id":"69f5263","submitted_at":"2026-12-23T04:10:00Z"}
		]`)
	})
	raw, err := client.PullReviewsPage(context.Background(), "o", "r", 7, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 4 {
		t.Fatalf("raw len=%d, want 4", len(raw))
	}
	filtered := FilterDiscussionReviews(raw)
	if filtered.SkippedEmpty != 1 || filtered.SkippedPending != 1 {
		t.Fatalf("skipped empty=%d pending=%d, want 1/1", filtered.SkippedEmpty, filtered.SkippedPending)
	}
	want := []DiscussionReview{
		{ID: 101, Author: "Fei2411", State: "CHANGES_REQUESTED", Body: "Two P1 bugs", CommitID: "69f5263", SubmittedAt: "2026-12-23T04:00:00Z"},
		{ID: 104, Author: "", State: "APPROVED", Body: "", CommitID: "69f5263", SubmittedAt: "2026-12-23T04:10:00Z"},
	}
	if !slices.Equal(filtered.Reviews, want) {
		t.Fatalf("filtered=%+v, want %+v", filtered.Reviews, want)
	}
}

func TestPullReviewCommentsPage(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/7/comments" || q.Get("per_page") != "20" || q.Get("page") != "1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, `[
			{"id":201,"pull_request_review_id":101,"user":{"login":"Fei2411"},"body":"[P1] synchronous throw leaks pauseDepth","path":"src/runtime.js","start_line":40,"line":42,"original_start_line":40,"original_line":42,"side":"RIGHT","commit_id":"69f5263","original_commit_id":"69f5263","created_at":"2026-12-23T04:00:00Z","updated_at":"2026-12-23T04:00:00Z"},
			{"id":202,"pull_request_review_id":102,"in_reply_to_id":201,"user":{"login":"author"},"body":"fixed in next push","path":"src/runtime.js","line":null,"original_start_line":39,"original_line":42,"side":"RIGHT","commit_id":"9999999","original_commit_id":"69f5263","created_at":"2026-12-23T04:15:00Z","updated_at":"2026-12-23T04:15:00Z"}
		]`)
	})
	got, err := client.PullReviewCommentsPage(context.Background(), "o", "r", 7, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := []DiscussionReviewComment{
		{
			ID: 201, ReviewID: 101, Author: "Fei2411", Body: "[P1] synchronous throw leaks pauseDepth",
			Path: "src/runtime.js", StartLine: 40, Line: 42, OriginalStartLine: 40, OriginalLine: 42, Side: "RIGHT",
			CommitID: "69f5263", OriginalCommitID: "69f5263",
			CreatedAt: "2026-12-23T04:00:00Z", UpdatedAt: "2026-12-23T04:00:00Z",
		},
		{
			ID: 202, ReviewID: 102, InReplyToID: 201, Author: "author", Body: "fixed in next push",
			Path: "src/runtime.js", Line: 0, OriginalStartLine: 39, OriginalLine: 42, Side: "RIGHT",
			CommitID: "9999999", OriginalCommitID: "69f5263",
			CreatedAt: "2026-12-23T04:15:00Z", UpdatedAt: "2026-12-23T04:15:00Z",
		},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("comments=%+v, want %+v", got, want)
	}
}

func TestPullDiscussionPageRejectsOversizedOrNullPayload(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"null", `null`},
		{"too many", fmt.Sprintf("[%s]", repeatJSONObj(21))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.body)
			})
			if _, err := client.PullReviewsPage(context.Background(), "o", "r", 7, 1); err == nil {
				t.Fatal("PullReviewsPage accepted invalid payload")
			}
			if _, err := client.PullReviewCommentsPage(context.Background(), "o", "r", 7, 1); err == nil {
				t.Fatal("PullReviewCommentsPage accepted invalid payload")
			}
		})
	}
}

func repeatJSONObj(n int) string {
	out := make([]byte, 0, n*3)
	for i := range n {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, '{', '}')
	}
	return string(out)
}
