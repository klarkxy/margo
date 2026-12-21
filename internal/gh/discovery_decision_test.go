package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiscovery_T27ReviewerPresence(t *testing.T) {
	cases := []struct {
		field string
		want  []string
		etag  string
	}{
		{`,"requested_reviewers":[{"login":"Me"}]`, []string{"Me"}, ""},
		{`,"requested_reviewers":[]`, []string{}, "v0"},
		{`,"requested_reviewers":[]`, []string{}, "v1"}, // 304
		{"", nil, "v1"},
		{`,"requested_reviewers":null`, nil, "v3"},
	}
	var step atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := step.Load()
		tc := cases[i]
		body := `{"number":1,"state":"open","head":{"sha":"abc"},"base":{"ref":"main","sha":"target","repo":{"full_name":"o/r"}}` + tc.field + `}`
		switch r.URL.Path {
		case "/repos/o/r/pulls":
			if got := r.Header.Get("If-None-Match"); got != tc.etag {
				t.Errorf("step %d: ETag %q want %q", i, got, tc.etag)
			}
			if i == 2 {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", fmt.Sprintf("v%d", i))
			fmt.Fprint(w, "["+body+"]")
		case "/repos/o/r/pulls/1":
			fmt.Fprint(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := testClient(server)
	cache := PullsCache{Version: 1, Pages: []PullsPage{{ETag: "stale", Pulls: []Pull{{Number: 1, HeadSHA: "abc"}}}}}
	for i, tc := range cases {
		step.Store(int32(i))
		pulls, updated, err := c.ListOpenPulls(context.Background(), "o", "r", cache)
		if err != nil || len(pulls) != 1 {
			t.Fatalf("step %d: %+v, %v", i, pulls, err)
		}
		data, err := json.Marshal(updated)
		if err != nil {
			t.Fatal(err)
		}
		cache = PullsCache{}
		if err := json.Unmarshal(data, &cache); err != nil || cache.Version != PullsCacheVersion {
			t.Fatalf("cache: %s (%v)", data, err)
		}
		detail, err := c.GetPR(context.Background(), "o", "r", 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []Pull{pulls[0], cache.Pages[0].Pulls[0], detail.Pull()} {
			if p.BaseRef != "main" || p.BaseSHA != "target" {
				t.Fatalf("step %d: lost target %+v", i, p)
			}
			if p.ReviewersKnown != (tc.want != nil) || (p.RequestedReviewers == nil) != (tc.want == nil) || !slices.Equal(p.RequestedReviewers, tc.want) {
				t.Fatalf("step %d: %+v expected %v", i, p, tc.want)
			}
		}
	}
}

func TestDiscovery_T26MalformedChecksAreNotSuccess(t *testing.T) {
	for _, tc := range [][2]string{
		{"{}", `{"statuses":[]}`},
		{`{"check_runs":[]}`, `{"statuses":null}`},
		{`{"check_runs":[{}]}`, `{"statuses":[]}`},
		{`{"check_runs":[{"status":"completed"}]}`, `{"statuses":[]}`},
		{`{"check_runs":[]}`, `{"statuses":[{}]}`},
	} {
		if _, err := checksServer(t, tc[0], tc[1], 0).HeadChecks(context.Background(), "o", "r", "sha1"); err == nil {
			t.Fatal("incomplete response was accepted as empty CI")
		}
	}
}

func TestDiscovery_T26LaterPageCanBlockChecks(t *testing.T) {
	for _, late := range []string{"check-runs", "status"} {
		t.Run(late, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("per_page") != "100" {
					t.Error("expected a full page")
				}
				endpoint := path.Base(r.URL.Path)
				if endpoint != late {
					fmt.Fprint(w, `{"check_runs":[]}`)
					return
				}
				if r.URL.Query().Get("page") != "2" {
					w.Header().Set("Link", "<"+r.URL.Path+"?per_page=100&page=2>; rel=\"next\"")
					fmt.Fprint(w, `{"total_count":2,"check_runs":[{"status":"completed","conclusion":"success"}],"statuses":[{"state":"success"}]}`)
					return
				}
				fmt.Fprint(w, `{"total_count":2,"check_runs":[{"status":"completed","conclusion":"failure"}],"statuses":[{"state":"failure"}]}`)
			}))
			defer server.Close()
			if state, err := testClient(server).HeadChecks(t.Context(), "o", "r", "sha1"); err != nil || state != ChecksFailed {
				t.Fatalf("late failure missed: %v, %v", state, err)
			}
		})
	}
}

func TestDiscovery_T26RejectTruncatedChecksAndRetainRateInfo(t *testing.T) {
	for _, runs := range []string{`{"total_count":1,"check_runs":[]}`, `{"check_runs":[{"status":"completed","conclusion":"unknown"}]}`} {
		if _, err := checksServer(t, runs, `{"statuses":[]}`, 0).HeadChecks(t.Context(), "o", "r", "sha1"); err == nil {
			t.Fatalf("unsafe payload passed: %s", runs)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "180")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "1900000000")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	_, err := testClient(server).HeadChecks(t.Context(), "o", "r", "sha1")
	var api *APIError
	if !errors.As(err, &api) || api.RetryAfter != 3*time.Minute || api.ResetAt.Unix() != 1900000000 {
		t.Fatalf("lost rate metadata: %+v", err)
	}
}
