package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

func TestDiscussionRequestBudget(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	ctx := context.Background()
	if _, err := d.comments(ctx, 7, 1); err == nil {
		t.Fatal("expected failure")
	}
	for page := 1; page < 20; page++ {
		if _, err := d.comments(ctx, 7, page); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.comments(ctx, 7, 20); err == nil {
		t.Fatal("exceeded review request budget")
	}
	if _, err := d.comments(ctx, 7, 1); err != nil || calls.Load() != 20 {
		t.Fatalf("cached page unavailable or refetched: calls=%d err=%v", calls.Load(), err)
	}
}

func TestDiscussionCanceledWait(t *testing.T) {
	started := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := d.comments(ctx, 7, 1); done <- err }()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller still waiting")
	}
}

func TestDiscussionNormalizesOnlyModelText(t *testing.T) {
	const body = "first\r\nsecond\rthird"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "body": body}})
	}))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, map[int]gh.DiscussionComment{7: {Body: body}})
	for _, kind := range []string{"body", "comments"} {
		out, err := (Env{Discussions: d}).readDiscussion(t.Context(), json.RawMessage(fmt.Sprintf(`{"number":7,"kind":%q}`, kind)))
		if err != nil || !strings.Contains(out, `first\nsecond\nthird`) {
			t.Fatalf("model %s: %s %v", kind, out, err)
		}
	}
	if d.bodies[7].Body != body {
		t.Fatal("modified cached input")
	}
}

func TestDiscussionCommentCursor(t *testing.T) {
	long := strings.Repeat("a", 20000) + " tail"
	snapshot := func(id int, body string) *Discussions {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": id, "body": body}, {"id": 2, "body": long}})
		}))
		t.Cleanup(s.Close)
		return NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	}
	read := func(d *Discussions, page, offset int, cursor string) string {
		raw := fmt.Sprintf(`{"number":7,"kind":"comments","keyword":"tail","page":%d,"offset":%d,"cursor":%q}`, page, offset, cursor)
		text, err := (Env{Discussions: d}).readDiscussion(context.Background(), json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	first := read(snapshot(1, "proposal"), 1, 0, "")
	var chunk discussionResult
	if json.Unmarshal([]byte(first), &chunk) != nil || chunk.NextOffset <= 0 || chunk.NextCursor == "" {
		t.Fatal("missing continuation")
	}
	for _, tc := range []struct {
		name         string
		id, page     int
		body, cursor string
	}{
		{"edited into match", 1, 1, "DECISION tail", chunk.NextCursor},
		{"replaced entry", 3, 1, "proposal", chunk.NextCursor},
		{"page changed", 1, 2, "proposal", chunk.NextCursor},
		{"legacy offset", 1, 1, "proposal", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := snapshot(tc.id, tc.body)
			if got := read(d, tc.page, chunk.NextOffset, tc.cursor); !strings.Contains(got, "offset 0") || !d.Incomplete() {
				t.Fatalf("accepted stale cursor: %.100s", got)
			}
			if tc.body == "DECISION tail" && !strings.Contains(read(d, 1, 0, ""), tc.body) {
				t.Fatal("new decision missing after restart")
			}
		})
	}
}

func TestDiscussionWaitLimit(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	start := time.Now()
	got, err := (Env{Discussions: d}).readDiscussion(ctx, json.RawMessage(`{"number":7,"kind":"comments"}`))
	elapsed := time.Since(start)
	if elapsed < 7500*time.Millisecond || elapsed > 11*time.Second || !d.Incomplete() || err != nil || !strings.Contains(got, "unavailable") {
		t.Fatalf("wait=%v incomplete=%v result=%s err=%v", elapsed, d.Incomplete(), got, err)
	}
}

func TestDiscussionPageContinuity(t *testing.T) {
	for _, mode := range []string{"stable", "deleted", "recheck failed"} {
		t.Run(mode, func(t *testing.T) {
			var shift, firstCalls, secondCalls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page := r.URL.Query().Get("page")
				start := 1 + int(shift.Load())
				if page == "2" {
					secondCalls.Add(1)
					start += 20
				} else if firstCalls.Add(1) > 1 && mode == "recheck failed" {
					http.Error(w, "unavailable", http.StatusForbidden)
					return
				}
				rows := []map[string]any{}
				for id := start; id < start+20 && id <= 31; id++ {
					rows = append(rows, map[string]any{"id": id, "body": fmt.Sprintf("decision %d", id)})
				}
				_ = json.NewEncoder(w).Encode(rows)
			}))
			defer s.Close()
			d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
			read := func(page int) discussionResult {
				text, err := (Env{Discussions: d}).readDiscussion(context.Background(), json.RawMessage(fmt.Sprintf(`{"number":7,"kind":"comments","page":%d}`, page)))
				var result discussionResult
				if err != nil || json.Unmarshal([]byte(text), &result) != nil {
					t.Fatalf("page %d: %s %v", page, text, err)
				}
				return result
			}
			first := read(1)
			if first.NextPage != 2 || len(first.Entries) != 20 {
				t.Fatal("bad first page")
			}
			if mode == "deleted" {
				shift.Store(1)
			}
			var wg sync.WaitGroup
			for range 12 {
				wg.Go(func() {
					if _, err := d.comments(context.Background(), 7, first.NextPage); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			second := read(first.NextPage)
			if firstCalls.Load() != 2 || secondCalls.Load() != 1 {
				t.Fatalf("first page reads=%d second=%d", firstCalls.Load(), secondCalls.Load())
			}
			if len(second.Entries) == 0 {
				t.Fatal("lost available comments")
			}
			if mode != "stable" {
				if !d.Incomplete() || !strings.Contains(second.Coverage, "incomplete") || !strings.Contains(second.Coverage, "reread") {
					t.Fatalf("first result=%q incomplete=%t coverage=%q", second.Entries[0].Text, d.Incomplete(), second.Coverage)
				}
			} else if d.Incomplete() || second.Entries[0].Text != "decision 21" {
				t.Fatal("stable boundary lost")
			}
		})
	}
}

func TestDiscussionPRReviewsAndInlineComments(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 10, "state": "CHANGES_REQUESTED", "body": "Two P1 bugs found", "commit_id": "69f5263", "submitted_at": "2026-12-23T04:00:00Z", "user": map[string]string{"login": "Fei2411"}},
				{"id": 11, "state": "COMMENTED", "body": "   ", "commit_id": "69f5263", "submitted_at": "2026-12-23T04:01:00Z", "user": map[string]string{"login": "Fei2411"}},
				{"id": 12, "state": "PENDING", "body": "draft", "commit_id": "69f5263", "user": map[string]string{"login": "me"}},
				{"id": 13, "state": "COMMENTED", "body": "Second review", "commit_id": "69f5263", "submitted_at": "2026-12-23T04:05:00Z", "user": map[string]string{"login": "bot"}},
			})
		case "/repos/o/r/pulls/7/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 20, "pull_request_review_id": 10, "body": "[P1] pauseDepth leaked", "path": "src/core.js", "start_line": 40, "line": 42, "original_start_line": 40, "original_line": 42, "side": "RIGHT", "commit_id": "69f5263", "created_at": "2026-12-23T04:01:00Z", "updated_at": "2026-12-23T04:01:00Z", "user": map[string]string{"login": "Fei2411"}},
				{"id": 21, "pull_request_review_id": 11, "in_reply_to_id": 20, "body": "Fixed in next commit", "path": "src/core.js", "line": nil, "original_start_line": 39, "original_line": 42, "side": "RIGHT", "commit_id": "newhead", "original_commit_id": "69f5263", "created_at": "2026-12-23T04:10:00Z", "updated_at": "2026-12-23T04:10:00Z", "user": map[string]string{"login": "dev"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, map[int]gh.DiscussionComment{
		7:  {Author: "dev", Body: "PR description text"},
		42: {Author: "alice", Body: "Issue body"},
	})
	env := Env{Discussions: d}

	got, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews"}`))
	if err != nil {
		t.Fatal(err)
	}
	var res discussionResult
	if err := json.Unmarshal([]byte(got), &res); err != nil {
		t.Fatalf("invalid json: %s (%v)", got, err)
	}
	if d.Incomplete() || res.Scanned != 4 || res.Matches != 4 || len(res.Entries) != 4 {
		t.Fatalf("unexpected result: incomplete=%v %+v", d.Incomplete(), res)
	}
	if !strings.Contains(res.Coverage, "1 empty review shell(s) skipped") || !strings.Contains(res.Coverage, "1 pending draft review(s) skipped") {
		t.Fatalf("coverage missing separate skipped counts: %q", res.Coverage)
	}
	// Review #10 is immediately followed by its child comment #20, then review #13, then orphan comment #21 (from skipped shell #11).
	if res.Entries[0].ID != 10 || res.Entries[0].URL != "https://github.com/o/r/pull/7#pullrequestreview-10" || res.Entries[0].Kind != "review" || res.Entries[0].State != "CHANGES_REQUESTED" || res.Entries[0].CommitID != "69f5263" {
		t.Fatalf("bad review entry: %+v", res.Entries[0])
	}
	if res.Entries[1].ID != 20 || res.Entries[1].ReviewID != 10 || res.Entries[1].URL != "https://github.com/o/r/pull/7#discussion_r20" || res.Entries[1].Kind != "review_comment" || res.Entries[1].Path != "src/core.js" || res.Entries[1].StartLine != 40 || res.Entries[1].Line != 42 || res.Entries[1].Outdated {
		t.Fatalf("bad inline entry: %+v", res.Entries[1])
	}
	if res.Entries[2].ID != 13 || res.Entries[2].Kind != "review" {
		t.Fatalf("bad second review entry: %+v", res.Entries[2])
	}
	if res.Entries[3].ID != 21 || res.Entries[3].ReviewID != 11 || res.Entries[3].InReplyTo != 20 || res.Entries[3].StartLine != 39 || res.Entries[3].Line != 42 || !res.Entries[3].Outdated || res.Entries[3].CommitID != "69f5263" {
		t.Fatalf("bad outdated reply entry: %+v", res.Entries[3])
	}

	// Keyword filters match path and state too.
	byPath, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","keyword":"src/core.js"}`))
	if err != nil || !strings.Contains(byPath, `"matches":2`) {
		t.Fatalf("path keyword filter failed: %s %v", byPath, err)
	}
	byState, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","keyword":"changes_requested"}`))
	if err != nil || !strings.Contains(byState, `"matches":1`) {
		t.Fatalf("state keyword filter failed: %s %v", byState, err)
	}

	// Reviews refused on non-PR issue.
	refused, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":42,"kind":"reviews"}`))
	if err != nil || json.Valid([]byte(refused)) || !strings.Contains(refused, "Only pull requests have reviews") {
		t.Fatalf("expected non-PR reviews refusal, got %q (%v)", refused, err)
	}

	// PR body works when populated, and gives non-opaque guidance when bodies is nil.
	prBody, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"body"}`))
	if err != nil || !strings.Contains(prBody, "PR description text") || !strings.Contains(prBody, "Pull request description only") {
		t.Fatalf("unexpected PR body result: %q (%v)", prBody, err)
	}
	noBody := Env{Discussions: NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)}
	guidance, err := noBody.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"body"}`))
	if err != nil || !strings.Contains(guidance, "kind=comments or kind=reviews") {
		t.Fatalf("unexpected PR body fallback guidance: %q (%v)", guidance, err)
	}
}

func TestDiscussionPRReviewsPartialFailureAndPagination(t *testing.T) {
	t.Run("partial failure is retryable while caching succeeding side", func(t *testing.T) {
		var reviewCalls, commentCalls atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/o/r/pulls/7/reviews" {
				if reviewCalls.Add(1) == 1 {
					http.Error(w, "denied", http.StatusForbidden)
					return
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 50, "state": "CHANGES_REQUESTED", "body": "recovered review", "user": map[string]string{"login": "alice"}},
				})
				return
			}
			commentCalls.Add(1)
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 99, "pull_request_review_id": 50, "body": "inline finding", "path": "a.go", "line": 10, "user": map[string]string{"login": "bob"}},
			})
		}))
		defer s.Close()
		d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
		env := Env{Discussions: d}
		got, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews"}`))
		if err != nil {
			t.Fatal(err)
		}
		var res discussionResult
		if err := json.Unmarshal([]byte(got), &res); err != nil {
			t.Fatalf("expected JSON on partial success: %s", got)
		}
		if !d.Incomplete() || len(res.Entries) != 1 || !strings.Contains(res.Coverage, "Review summaries unavailable (permission denied)") {
			t.Fatalf("incomplete=%v res=%+v", d.Incomplete(), res)
		}
		// Second call retries only the failed reviews endpoint and reuses cached comments.
		got2, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews"}`))
		if err != nil {
			t.Fatal(err)
		}
		var res2 discussionResult
		if err := json.Unmarshal([]byte(got2), &res2); err != nil {
			t.Fatalf("expected JSON on retry: %s", got2)
		}
		if len(res2.Entries) != 2 || res2.Entries[0].Text != "recovered review" || strings.Contains(res2.Coverage, "unavailable") {
			t.Fatalf("retry did not recover: %+v", res2)
		}
		if reviewCalls.Load() != 2 || commentCalls.Load() != 1 {
			t.Fatalf("reviewCalls=%d commentCalls=%d, want 2/1", reviewCalls.Load(), commentCalls.Load())
		}
	})

	t.Run("out of order page read does not permanently poison continuity", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page := r.URL.Query().Get("page")
			switch r.URL.Path {
			case "/repos/o/r/pulls/7/reviews":
				if page == "1" {
					rows := make([]map[string]any, 20)
					for i := range rows {
						rows[i] = map[string]any{"id": i + 1, "state": "COMMENTED", "body": fmt.Sprintf("r%d", i+1)}
					}
					_ = json.NewEncoder(w).Encode(rows)
					return
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 21, "state": "COMMENTED", "body": "r21"}})
			case "/repos/o/r/pulls/7/comments":
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			}
		}))
		defer s.Close()
		d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
		env := Env{Discussions: d}
		// Reading page 2 first warns previous page not read yet (not shifted).
		p2First, _ := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","page":2}`))
		if !strings.Contains(p2First, "previous page has not been read yet") || strings.Contains(p2First, "may have shifted") {
			t.Fatalf("unexpected out-of-order coverage: %s", p2First)
		}
		// After reading page 1, rereading page 2 verifies continuity cleanly.
		_, _ = env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","page":1}`))
		p2After, _ := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","page":2}`))
		if strings.Contains(p2After, "unverified") || strings.Contains(p2After, "shifted") {
			t.Fatalf("page 2 remained poisoned after page 1 loaded: %s", p2After)
		}
	})

	t.Run("budget exhaustion during continuity recheck is not misreported as drift", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page := r.URL.Query().Get("page")
			switch r.URL.Path {
			case "/repos/o/r/pulls/7/reviews":
				rows := make([]map[string]any, 20)
				for i := range rows {
					rows[i] = map[string]any{"id": i + 1, "state": "COMMENTED", "body": fmt.Sprintf("r-%s-%d", page, i+1)}
				}
				_ = json.NewEncoder(w).Encode(rows)
			case "/repos/o/r/pulls/7/comments":
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			}
		}))
		defer s.Close()
		d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
		env := Env{Discussions: d}
		// Page 1 uses 2 requests (reviews p1 + comments p1).
		_, _ = env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","page":1}`))
		// Exhaust remaining budget so page 2 main fetch uses request #20, leaving 0 for page 1 recheck.
		d.requests.Store(19)
		p2, _ := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","page":2}`))
		if !strings.Contains(p2, "discussion request limit reached") || strings.Contains(p2, "may have shifted") {
			t.Fatalf("expected budget message without drift claim: %s", p2)
		}
	})

	t.Run("both fail marks incomplete", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer s.Close()
		d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
		got, err := (Env{Discussions: d}).readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews"}`))
		if err != nil || !d.Incomplete() || !strings.Contains(got, "reviews page 1 unavailable (unavailable)") {
			t.Fatalf("incomplete=%v got=%q err=%v", d.Incomplete(), got, err)
		}
	})

	t.Run("skips exhausted reviews stream on page 2 and advances when all shells", func(t *testing.T) {
		var reviewCalls, commentCalls atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page := r.URL.Query().Get("page")
			switch r.URL.Path {
			case "/repos/o/r/pulls/7/reviews":
				reviewCalls.Add(1)
				if page == "1" {
					// 20 empty COMMENTED shells -> raw length 20 still triggers next_page=2.
					rows := make([]map[string]any, 20)
					for i := range rows {
						rows[i] = map[string]any{"id": i + 1, "state": "COMMENTED", "body": ""}
					}
					_ = json.NewEncoder(w).Encode(rows)
					return
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 21, "state": "CHANGES_REQUESTED", "body": "real review on page 2", "user": map[string]string{"login": "alice"}},
				})
			case "/repos/o/r/pulls/7/comments":
				commentCalls.Add(1)
				if page == "1" {
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"id": 101, "body": "only comment", "path": "x.go", "line": 1, "user": map[string]string{"login": "bob"}},
					})
					return
				}
				t.Errorf("should not fetch comments page 2 when page 1 had < 20 comments")
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			}
		}))
		defer s.Close()
		d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
		env := Env{Discussions: d}
		p1Raw, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","page":1}`))
		if err != nil {
			t.Fatal(err)
		}
		var p1 discussionResult
		if err := json.Unmarshal([]byte(p1Raw), &p1); err != nil || p1.NextPage != 2 || len(p1.Entries) != 1 {
			t.Fatalf("p1=%+v raw=%s", p1, p1Raw)
		}
		p2Raw, err := env.readDiscussion(context.Background(), json.RawMessage(`{"number":7,"kind":"reviews","page":2}`))
		if err != nil {
			t.Fatal(err)
		}
		var p2 discussionResult
		if err := json.Unmarshal([]byte(p2Raw), &p2); err != nil || p2.NextPage != 0 || len(p2.Entries) != 1 || p2.Entries[0].Text != "real review on page 2" {
			t.Fatalf("p2=%+v raw=%s", p2, p2Raw)
		}
		if d.Incomplete() {
			t.Fatal("stable review pagination unexpectedly marked incomplete")
		}
		// Page 1 fetched reviews(1) + comments(1); page 2 fetched reviews(2) + rechecked reviews(1), skipped comments(2).
		if reviewCalls.Load() != 3 || commentCalls.Load() != 1 {
			t.Fatalf("reviewCalls=%d commentCalls=%d", reviewCalls.Load(), commentCalls.Load())
		}
	})
}
