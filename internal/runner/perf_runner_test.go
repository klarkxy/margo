package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestLinkedIssuesUsesGraphQLBatchWithZeroRESTCalls(t *testing.T) {
	var gqlCalls, restCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			restCalls.Add(1)
			t.Errorf("unexpected REST fallback call: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		gqlCalls.Add(1)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "closingIssuesReferences") {
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":1,"repository":{"nameWithOwner":"acme/app"}},{"number":2,"repository":{"nameWithOwner":"acme/app"}}]}}}}}`)
			return
		}
		fmt.Fprint(w, `{"data":{"repository":{
			"i0":{"__typename":"Issue","number":1,"title":"One","body":"Body 1","state":"OPEN","author":{"login":"a"},"comments":{"totalCount":1,"nodes":[{"body":"c1","author":{"login":"b"}}]}},
			"i1":{"__typename":"Issue","number":2,"title":"Two","body":"Body 2","state":"OPEN","author":{"login":"c"},"comments":{"totalCount":0,"nodes":[]}},
			"i2":{"__typename":"Issue","number":3,"title":"Three","body":"Body 3","state":"CLOSED","author":{"login":"d"},"comments":{"totalCount":0,"nodes":[]}},
			"i3":{"__typename":"PullRequest","number":4,"title":"Four","body":"PR 4","state":"MERGED","author":{"login":"e"},"comments":{"totalCount":2}}
		}}}`)
	}))
	defer srv.Close()

	client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client()}
	issues, note := linkedIssues(context.Background(), client, source.PRRef{
		Owner:  "acme",
		Repo:   "app",
		Number: 99,
		Body:   "Refs #3 and https://github.com/acme/app/pull/4",
	})
	if note != "" {
		t.Fatalf("unexpected discovery note: %q", note)
	}
	if gqlCalls.Load() != 2 || restCalls.Load() != 0 {
		t.Fatalf("calls: gql=%d rest=%d, want gql=2 rest=0", gqlCalls.Load(), restCalls.Load())
	}
	if len(issues) != 4 || issues[0].Number != 1 || len(issues[0].Comments) != 1 || issues[3].Relation != "related PR" {
		t.Fatalf("unexpected batched issues: %+v", issues)
	}
}

func TestExecuteReviewWiresSoftOutputTokenBudget(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	cfg := store.Config{
		Providers: []store.ProviderConfig{{
			Name:     "gateway",
			Protocol: store.ProtocolOpenAIChat,
			BaseURL:  "https://gateway.invalid/v1",
		}},
		Models: map[string]store.ModelSettings{
			"gateway/model": {ContextWindow: 128_000},
		},
	}
	input := &source.ReviewInput{
		Diff: &diff.Set{
			Files: []*diff.File{
				{Path: "a.go", Added: 25, Deleted: 5},
			},
		},
	}
	var gotBudget int
	_, err := executeReviewPasses(context.Background(), cfg, ReviewOptions{
		Model:     "gateway/model",
		Intensity: store.IntensityMedium,
	}, input, func(_ context.Context, opts review.Options) (review.Result, error) {
		gotBudget = opts.SoftOutputTokenBudget
		return review.Result{}, nil
	})
	if err != nil {
		t.Fatalf("executeReviewPasses: %v", err)
	}
	if gotBudget != 36_000 {
		t.Fatalf("SoftOutputTokenBudget = %d, want 36000 (small + medium intensity)", gotBudget)
	}
}
