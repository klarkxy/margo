package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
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
		body := `{"number":1,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}}` + tc.field + `}`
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
		if err := json.Unmarshal(data, &cache); err != nil || cache.Version != 2 {
			t.Fatalf("cache: %s (%v)", data, err)
		}
		detail, err := c.GetPR(context.Background(), "o", "r", 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []Pull{pulls[0], cache.Pages[0].Pulls[0], detail.Pull()} {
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
