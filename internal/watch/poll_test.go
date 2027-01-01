package watch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestRecordRateErrorKeepsLaterReset(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var outcome PollOutcome
	outcome.RecordRateError(&gh.APIError{Status: 403, Message: "missing access to rate limit settings"}, now)
	if outcome.Summary.RateLimited {
		t.Fatal("permission error counted as a rate limit")
	}
	reset := now.Add(time.Hour)
	api := &gh.APIError{Status: 429, RateLimited: true, ResetAt: reset, RetryAfter: time.Minute}
	outcome.RecordRateError(fmt.Errorf("poll: %w", api), now)
	if at := outcome.Summary.RateLimitResetAt; at == nil || !at.Equal(reset) {
		t.Fatalf("reset=%v want %v", at, reset)
	}
}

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

func TestPausedPollRunsInitialAccessProbeOnceWithoutFetchingPulls(t *testing.T) {
	var graphqlHits, pullHits, ownerHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/users/org":
			fmt.Fprint(w, `{"type":"Organization"}`)
		case r.URL.Path == "/orgs/org/repos":
			ownerHits.Add(1)
			fmt.Fprint(w, `[{"name":"r1","full_name":"org/r1"}]`)
		case r.URL.Path == "/user/repos":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/graphql":
			graphqlHits.Add(1)
			fmt.Fprint(w, `{"data":{"viewer":{"login":"me"},"repository":{"nameWithOwner":"org/r1","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`)
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			pullHits.Add(1)
			fmt.Fprint(w, `[]`)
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
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"org"}}}

	w.PausedPoll(context.Background(), cfg)
	if pullHits.Load() != 0 {
		t.Fatalf("paused poll fetched pulls %d times, want 0", pullHits.Load())
	}
	if !w.WriteReviewAvailable("org", "r1") {
		t.Fatalf("WriteReviewAvailable(org, r1) = false, access = %+v", w.RepoAccess())
	}
	if watched := w.WatchedRepoNames(cfg); len(watched) != 1 || watched[0] != "org/r1" {
		t.Fatalf("watched = %v, want [org/r1]", watched)
	}
	firstGraphQL := graphqlHits.Load()
	firstOwners := ownerHits.Load()

	now = now.Add(2 * time.Hour)
	w.PausedPoll(context.Background(), cfg)
	if graphqlHits.Load() != firstGraphQL || ownerHits.Load() != firstOwners || pullHits.Load() != 0 {
		t.Fatalf("second paused poll made extra requests: graphql %d->%d owners %d->%d pulls=%d",
			firstGraphQL, graphqlHits.Load(), firstOwners, ownerHits.Load(), pullHits.Load())
	}
}

func TestFetchAllPullsDoesNotCountBlockedReposAsRateLimitSkipped(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			w.Header().Set("X-RateLimit-Remaining", "5")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset))
			fmt.Fprint(w, `{"login":"me"}`)
		default:
			t.Errorf("unexpected fetch %s under rate limit", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := client.CurrentUser(context.Background()); err != nil {
		t.Fatal(err)
	}
	w := New(Options{GitHub: client, Pulls: NewMemoryPullsCache()})
	w.UpdateDebugState(func(st *DebugState) {
		st.RepoAccess = map[string]gh.RepoAccess{
			"o/blocked": {Repo: "o/blocked", Blocked: true},
		}
	})
	repos := []store.RepoConfig{{Name: "o/blocked", Watch: true}, {Name: "o/open", Watch: true}}
	outcome := &PollOutcome{}
	results, fetched := w.FetchAllPulls(context.Background(), repos, outcome)
	if fetched[0] {
		t.Fatalf("blocked repo unexpectedly marked fetched/skipped: %+v", results[0])
	}
	if !fetched[1] || !results[1].Skipped || results[1].Repo != "o/open" {
		t.Fatalf("open repo not marked rate-limit skipped: fetched=%v res=%+v", fetched[1], results[1])
	}
	if outcome.Summary.SkippedRepos != 1 {
		t.Fatalf("SkippedRepos = %d, want 1 (blocked repo must not be counted)", outcome.Summary.SkippedRepos)
	}
}

func TestCacheAndOwnerPruning(t *testing.T) {
	cache := NewMemoryPullsCache()
	_ = cache.SavePullsCache("o/keep", "etag-1")
	_ = cache.SavePullsCache("o/drop", "etag-2")
	cache.Prune(map[string]bool{"o/keep": true})
	if v, _ := cache.GetPullsCache("o/keep"); v != "etag-1" {
		t.Fatalf("kept repo cache = %q", v)
	}
	if v, _ := cache.GetPullsCache("o/drop"); v != "" {
		t.Fatalf("unwatched repo cache not pruned: %q", v)
	}

	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			fmt.Fprint(w, `{"check_runs":[]}`)
		case strings.HasSuffix(r.URL.Path, "/status"):
			fmt.Fprint(w, `{"state":"success","total_count":1,"statuses":[{"state":"success"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	w := New(Options{
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
		Now:    func() time.Time { return now },
	})
	if _, err := w.HeadChecks(context.Background(), 2*time.Minute, "o", "r", "sha1"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	if _, err := w.HeadChecks(context.Background(), 2*time.Minute, "o", "r", "sha2"); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	_, sha1Present := w.checksCache["o/r@sha1"]
	_, sha2Present := w.checksCache["o/r@sha2"]
	w.mu.Unlock()
	if sha1Present || !sha2Present {
		t.Fatalf("checksCache pruning failed: sha1=%v sha2=%v", sha1Present, sha2Present)
	}

	w.UpdateDebugState(func(st *DebugState) {
		st.Discovered["oldorg"] = []gh.Repo{{FullName: "oldorg/a"}}
		st.DiscoveryAt["oldorg"] = now
		st.DiscoveryAuthoritative["oldorg"] = true
	})
	w.RefreshDiscoveredRepos(context.Background(), store.Config{}, nil)
	st := w.DebugState()
	if len(st.Discovered) != 0 || len(st.DiscoveryAt) != 0 || len(st.DiscoveryAuthoritative) != 0 {
		t.Fatalf("removed owner not pruned: %+v", st)
	}
}
