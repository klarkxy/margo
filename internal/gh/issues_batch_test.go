package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGetIssuesGraphQLBatchAndPartialFallback(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode graphql body: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if !strings.Contains(req.Query, "i0: issueOrPullRequest(number:10)") ||
			!strings.Contains(req.Query, "i1: issueOrPullRequest(number:20)") ||
			!strings.Contains(req.Query, "i2: issueOrPullRequest(number:30)") {
			t.Errorf("unexpected graphql query: %s", req.Query)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"data": {
				"repository": {
					"i0": {
						"__typename": "Issue",
						"number": 10,
						"title": "Fix race",
						"body": "Issue 10 body",
						"state": "OPEN",
						"createdAt": "2026-01-01T00:00:00Z",
						"updatedAt": "2026-01-02T00:00:00Z",
						"author": {"login": "alice"},
						"comments": {
							"totalCount": 7,
							"nodes": [
								{"body": "comment 1", "author": {"login": "bob"}},
								{"body": "comment 2", "author": null}
							]
						}
					},
					"i1": {
						"__typename": "PullRequest",
						"number": 20,
						"title": "Related PR",
						"body": "PR 20 body",
						"state": "MERGED",
						"createdAt": "2026-01-03T00:00:00Z",
						"updatedAt": "2026-01-04T00:00:00Z",
						"author": {"login": "carol"},
						"comments": {"totalCount": 3}
					},
					"i2": null
				}
			},
			"errors": [
				{"type": "NOT_FOUND", "path": ["repository", "i2"]}
			]
		}`)
	}))
	defer srv.Close()

	client := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	got, err := client.GetIssues(context.Background(), "acme", "app", []int{10, 20, 30, 10})
	if err != nil {
		t.Fatalf("GetIssues: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("HTTP requests = %d, want 1", requests.Load())
	}
	if len(got) != 2 {
		t.Fatalf("resolved issues = %d, want 2 (10 and 20, omitting errored 30)", len(got))
	}
	i10 := got[10]
	if i10.Title != "Fix race" || i10.State != "open" || i10.Author != "alice" || i10.IsPR || i10.CommentCount != 7 || len(i10.Comments) != 2 {
		t.Fatalf("unexpected issue 10: %+v", i10)
	}
	if i10.Comments[0].Author != "bob" || i10.Comments[0].Body != "comment 1" || i10.Comments[1].Author != "" || i10.Comments[1].Body != "comment 2" {
		t.Fatalf("unexpected issue 10 comments: %+v", i10.Comments)
	}
	i20 := got[20]
	if !i20.IsPR || i20.State != "closed" || i20.Author != "carol" || i20.CommentCount != 3 || len(i20.Comments) != 0 {
		t.Fatalf("unexpected PR 20: %+v", i20)
	}
	if _, exists := got[30]; exists {
		t.Fatal("errored issue 30 must be omitted so caller can fall back to REST")
	}
}

func BenchmarkGetIssuesGraphQLBatch(b *testing.B) {
	var repoEntries []string
	nums := make([]int, 12)
	for i := range 12 {
		nums[i] = i + 1
		repoEntries = append(repoEntries, fmt.Sprintf(
			`"i%d":{"__typename":"Issue","number":%d,"title":"Issue %d","body":"Body %d","state":"OPEN","author":{"login":"user%d"},"comments":{"totalCount":5,"nodes":[{"body":"c1","author":{"login":"u1"}},{"body":"c2","author":{"login":"u2"}},{"body":"c3","author":{"login":"u3"}},{"body":"c4","author":{"login":"u4"}},{"body":"c5","author":{"login":"u5"}}]}}`,
			i, i+1, i+1, i+1, i+1,
		))
	}
	respBody := `{"data":{"repository":{` + strings.Join(repoEntries, ",") + `}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	client := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	b.ReportAllocs()
	for b.Loop() {
		got, err := client.GetIssues(context.Background(), "acme", "app", nums)
		if err != nil || len(got) != 12 {
			b.Fatalf("GetIssues: len=%d err=%v", len(got), err)
		}
	}
}
