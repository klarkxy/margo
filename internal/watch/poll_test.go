package watch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

// TestPollFetchesReposAndSkipsOnRateLimit runs a full Poll against a fake
// GitHub with two explicitly watched repos. The first pull fetch reports a
// nearly exhausted rate budget, so the second repo is skipped.
func TestPollFetchesReposAndSkipsOnRateLimit(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			w.Header().Set("X-RateLimit-Remaining", "11")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset))
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/graphql":
			body, _ := io.ReadAll(r.Body)
			name := "o/r1"
			if strings.Contains(string(body), "r2") {
				name = "o/r2"
			}
			fmt.Fprintf(w, `{"data":{"viewer":{"login":"me"},"repository":{"nameWithOwner":%q,"isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`, name)
		case r.URL.Path == "/repos/o/r1/pulls":
			w.Header().Set("X-RateLimit-Remaining", "5")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset))
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/repos/o/r2/pulls":
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	w := New(Options{
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
		Pulls:  NewMemoryPullsCache(),
	})
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/r1", Watch: true}, {Name: "o/r2", Watch: true}}}
	result, err := w.Poll(context.Background(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Me != "me" {
		t.Fatalf("Me = %q", result.Me)
	}
	if len(result.Repos) != 2 {
		t.Fatalf("Repos = %d, want 2", len(result.Repos))
	}
	skipped := 0
	for _, res := range result.Repos {
		if res.Skipped {
			skipped++
		}
	}
	if skipped != 1 {
		t.Fatalf("skipped = %d, want exactly one rate-limit-skipped repo: %+v", skipped, result.Repos)
	}
	if result.Outcome.Summary.SkippedRepos != 1 || !result.Outcome.Summary.RateLimited {
		t.Fatalf("outcome = %+v", result.Outcome.Summary)
	}
	if len(result.Vanished) != 0 || len(result.Unwatched) != 0 {
		t.Fatalf("vanished/unwatched = %v/%v", result.Vanished, result.Unwatched)
	}
}

// TestPollClassifiesVanishedRepos checks that open pulls of a repo owned by a
// watched owner but absent from authoritative discovery are classified
// vanished.
func TestPollClassifiesVanishedRepos(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case r.URL.Path == "/users/o/repos":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/user/repos":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/user/repository_invitations":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"me"},"repository":null}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	now := time.Now()
	w := New(Options{
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
		Pulls:  NewMemoryPullsCache(),
		Now:    func() time.Time { return now },
	})
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}, Who: "all"}}
	result, err := w.Poll(context.Background(), cfg, map[string]bool{"o/gone": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Vanished) != 1 || result.Vanished[0] != "o/gone" {
		t.Fatalf("vanished = %v, want [o/gone]", result.Vanished)
	}
}
