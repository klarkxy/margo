package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func roundWatcher(t *testing.T, opts Options, handler http.HandlerFunc) *Watcher {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	opts.GitHub = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	return New(opts)
}

func roundPoll(t *testing.T, w *Watcher, cfg store.Config) Result {
	t.Helper()
	res, err := w.Poll(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestF58DiscoveryAndEmptyVariant(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			now := time.Unix(1733000000, 0)
			var primary, affiliated []map[string]any
			add := func(name string, fork, archived, private bool) {
				r := map[string]any{"full_name": "reviewer/" + name, "fork": fork, "archived": archived, "private": private}
				if private {
					affiliated = append(affiliated, r)
				} else {
					primary = append(primary, r)
				}
			}
			for i := 1; i <= 20; i++ {
				add(fmt.Sprintf("archive-%02d", i), i == 1, true, false)
			}
			add("forked-app", true, false, false)
			for i := 1; i <= 15; i++ {
				add(fmt.Sprintf("fork-%02d", i), true, false, false)
			}
			for _, name := range []string{"spaces", "dot", "plugins", "app"} {
				add(name, false, false, false)
			}
			for i := 1; i <= 18; i++ {
				add(fmt.Sprintf("empty-%02d", i), false, false, i > 14)
			}
			affiliated = append(affiliated, map[string]any{"full_name": "REVIEWER/APP"}, map[string]any{"full_name": "someone/extra"})
			var calls atomic.Int32
			w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "/user/repos":
					if r.URL.Query().Has("affiliation") {
						_ = json.NewEncoder(w).Encode(affiliated)
					} else {
						_ = json.NewEncoder(w).Encode(primary)
					}
				case "/user/repository_invitations":
					fmt.Fprint(w, "[]")
				case "/graphql":
					var req struct{ Variables map[string]string }
					_ = json.NewDecoder(r.Body).Decode(&req)
					fmt.Fprintf(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"reviewer/%s","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`, req.Variables["name"])
				default:
					if !strings.HasSuffix(r.URL.Path, "/pulls") {
						t.Errorf("unexpected %s", r.URL)
					}
					calls.Add(1)
					if empty {
						fmt.Fprint(w, "[]")
						return
					}
					switch r.URL.Path {
					case "/repos/reviewer/spaces/pulls":
						fmt.Fprint(w, `[{"number":61,"user":{"login":"reviewer"},"author_association":"OWNER","head":{"sha":"h"},"state":"open","requested_reviewers":[]}]`)
					case "/repos/reviewer/dot/pulls":
						fmt.Fprint(w, `[{"number":232,"user":{"login":"guest-a"},"author_association":"CONTRIBUTOR","head":{"sha":"h"},"state":"open","requested_reviewers":[{"login":"reviewer"}]}]`)
					case "/repos/reviewer/plugins/pulls":
						fmt.Fprint(w, `[{"number":110,"user":{"login":"guest-b"},"author_association":"CONTRIBUTOR","head":{"sha":"h"},"state":"open","requested_reviewers":[]}]`)
					default:
						fmt.Fprint(w, "[]")
					}
				}
			})
			cfg := store.DefaultConfig()
			cfg.Watch.Owners = []string{"reviewer"}
			res := roundPoll(t, w, cfg)
			snap := w.DiscoverySnapshot()
			archived, forks, zero, open := 0, 0, 0, 0
			for _, r := range snap.Repositories {
				if r.Archived {
					archived++
				} else if r.Fork {
					forks++
				}
			}
			for _, scan := range snap.Scans {
				if scan.State != "success" {
					t.Fatalf("scan %+v", scan)
				}
				if scan.LastOpenCount == 0 {
					zero++
				}
				open += scan.LastOpenCount
			}
			want := 3
			if empty {
				want = 0
			}
			if len(snap.Repositories) != 58 || archived != 20 || forks != 16 || len(res.Watched) != 22 || len(snap.Scans) != 22 || open != want || zero != 22-want || calls.Load() != 22 || !snap.LastFullCoverageAt.Equal(now) {
				t.Fatalf("F58 counts: archived %d fork %d watched %d open %d zero %d calls %d coverage %v", archived, forks, len(res.Watched), open, zero, calls.Load(), snap.LastFullCoverageAt)
			}
		})
	}
}

func TestPartialOwnerScanNeverAuthorizesNewAutomation(t *testing.T) {
	for _, primaryFailed := range []bool{true, false} {
		t.Run(fmt.Sprint(primaryFailed), func(t *testing.T) {
			now := time.Unix(1733000000, 0)
			var phase atomic.Int32
			w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"o"}`)
				case "/user/repos":
					primary := !r.URL.Query().Has("affiliation")
					if phase.Load() == 2 || (phase.Load() == 0 && primary == primaryFailed) {
						w.WriteHeader(500)
						return
					}
					if phase.Load() == 1 {
						fmt.Fprint(w, `[{"full_name":"o/new"},{"full_name":"o/old"},{"full_name":"o/retired","archived":true}]`)
						return
					}
					if phase.Load() == 3 {
						if r.URL.Query().Get("page") == "2" {
							w.WriteHeader(500)
							return
						}
						w.Header().Set("Link", `</user/repos?page=2>; rel="next"`)
						fmt.Fprint(w, `[{"full_name":"o/other"},{"full_name":"o/retired"},{"full_name":"o/new","fork":true}]`)
						return
					}
					fmt.Fprint(w, `[{"full_name":"o/new"}]`)
				case "/graphql":
					w.WriteHeader(503)
				default:
					fmt.Fprint(w, "[]")
				}
			})
			cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
			roundPoll(t, w, cfg)
			snap := w.DiscoverySnapshot()
			if snap.Owners["o"].State != "partial" || snap.Scans["o/new"].State != "success" || !snap.LastFullCoverageAt.IsZero() {
				t.Fatalf("cold partial: %+v", snap)
			}
			in := policy.Input{Repo: w.Scope(cfg, "o/new"), AutoPost: true, Settings: store.WatchSettings{Who: "all", Authors: []string{"OWNER"}}, Pull: &policy.Observation{State: "open", HeadSHA: "abc", AuthorAssociation: "OWNER"}}
			if d := policy.Decide(in); d.Action != policy.ActionWait || d.Reason != "partial_discovery" {
				t.Fatalf("decision %+v", d)
			}
			if ok, reason := policy.ShouldAutoPost(in, policy.TriggerWatch); ok || reason != "partial_discovery" {
				t.Fatalf("post %v %q", ok, reason)
			}
			in.Request = &state.Request{ID: "manual"}
			if d := policy.Decide(in); d.Trigger != policy.TriggerManual || d.Action != policy.ActionRun {
				t.Fatalf("manual %+v", d)
			}
			phase.Store(1)
			now = now.Add(time.Minute)
			roundPoll(t, w, cfg)
			if w.AutoHoldReason("o/new") != "" || w.DiscoverySnapshot().Owners["o"].State != "complete" {
				t.Fatal("did not recover on next poll")
			}
			phase.Store(2)
			w.InvalidateDiscovery()
			roundPoll(t, w, cfg)
			if snap := w.DiscoverySnapshot(); snap.Owners["o"].State != "stale" || snap.AutoHolds["o/new"] != "partial_discovery" || len(snap.Repositories) != 3 {
				t.Fatalf("stale %+v", snap)
			}
			phase.Store(3)
			now = now.Add(time.Minute)
			res := roundPoll(t, w, cfg)
			if snap := w.DiscoverySnapshot(); snap.Owners["o"].State != "partial" || snap.AutoHolds["o/other"] != "partial_discovery" || snap.AutoHolds["o/old"] != "" || !res.Watched["o/old"] || res.Watched["o/retired"] || res.Watched["o/new"] {
				t.Fatalf("second page %+v, watched=%v", snap, res.Watched)
			}
		})
	}
}

type failingVisibility struct {
	fail   bool
	writes int
}

func (s *failingVisibility) LoadOwnerWatchSnapshot(string) (*store.OwnerWatchSnapshot, error) {
	return nil, nil
}
func (s *failingVisibility) SaveOwnerWatchSnapshot(string, store.OwnerWatchSnapshot) error {
	s.writes++
	if s.fail {
		return errors.New("disk full")
	}
	return nil
}

func TestVisibilityRetryAndIdentityBoundary(t *testing.T) {
	var changed atomic.Bool
	var listings atomic.Int32
	disk := &failingVisibility{fail: true}
	w := roundWatcher(t, Options{Owners: disk}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			if changed.Load() {
				fmt.Fprint(w, `{"login":"other"}`)
			} else {
				fmt.Fprint(w, `{"login":"o"}`)
			}
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/user/repos":
			listings.Add(1)
			if !changed.Load() {
				fmt.Fprint(w, `[{"full_name":"o/private","private":true}]`)
			} else {
				fmt.Fprint(w, "[]")
			}
		case "/graphql":
			w.WriteHeader(503)
		default:
			fmt.Fprint(w, "[]")
		}
	})
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
	roundPoll(t, w, cfg)
	if s := w.DiscoverySnapshot(); s.Owners["o"].Persistence != "failed" || s.Scans["o/private"].State != "success" || s.AutoHolds["o/private"] != "persistence_failed" {
		t.Fatalf("persistence %+v", s)
	}
	disk.fail = false
	roundPoll(t, w, cfg)
	if s := w.DiscoverySnapshot(); s.Owners["o"].Persistence != "ok" || len(s.AutoHolds) != 0 || disk.writes != 2 || listings.Load() != 2 {
		t.Fatalf("retry %+v writes=%d listings=%d", s, disk.writes, listings.Load())
	}
	changed.Store(true)
	roundPoll(t, w, cfg)
	if s := w.DiscoverySnapshot(); len(s.Repositories)+len(s.Scans)+len(s.Access) != 0 {
		t.Fatalf("cross-user data: %+v", s)
	}
}

func TestRoundInvitationsBlockedRecoveryAndRename(t *testing.T) {
	now := time.Unix(1733000000, 0)
	var phase, invites, pulls atomic.Int32
	w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.URL.Path != "/graphql" {
			t.Errorf("unexpected write: %s", r.URL)
		}
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"o"}`)
		case "/user/repos":
			fmt.Fprint(w, `[{"full_name":"o/a","private":true},{"full_name":"o/b","private":true}]`)
		case "/user/repository_invitations":
			if r.URL.Query().Has("page") {
				w.WriteHeader(500)
				return
			}
			invites.Add(1)
			if phase.Load() == 1 {
				w.Header().Set("Link", `</user/repository_invitations?page=2>; rel="next"`)
				fmt.Fprint(w, "[]")
				return
			}
			fmt.Fprint(w, `[{"repository":{"full_name":"o/invited","private":true}},{"repository":{"full_name":"other/secret","private":true}}]`)
		case "/graphql":
			var req struct{ Variables map[string]string }
			_ = json.NewDecoder(r.Body).Decode(&req)
			name := req.Variables["name"]
			if phase.Load() == 0 || (phase.Load() == 1 && name == "a") {
				fmt.Fprint(w, `{"data":{"viewer":{"login":"o"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
				return
			}
			if phase.Load() == 3 && name == "a" {
				name = "renamed"
			}
			fmt.Fprintf(w, `{"data":{"viewer":{"login":"o"},"repository":{"nameWithOwner":"o/%s","isPrivate":true,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`, name)
		default:
			pulls.Add(1)
			fmt.Fprint(w, "[]")
		}
	})
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
	for i := range 4 {
		phase.Store(int32(i))
		now = now.Add(time.Second)
		w.InvalidateDiscovery()
		res := roundPoll(t, w, cfg)
		s := w.DiscoverySnapshot()
		if len(s.Invited) != 1 || !s.Invited["o/invited"] || len(s.Repositories) != 2 || len(res.Watched) != 2 || invites.Load() != int32(i+1) {
			t.Fatalf("scope or sharing: %d %+v", i, s)
		}
		switch i {
		case 0:
			if pulls.Load() != 0 || s.Scans["o/a"].State != "blocked" || s.Scans["o/b"].State != "blocked" || !s.LastFullCoverageAt.IsZero() {
				t.Fatalf("all blocked: %+v", s)
			}
		case 1:
			if s.InvitationError == "" || s.Scans["o/b"].State != "success" || s.Scans["o/a"].State != "blocked" || !s.LastFullCoverageAt.IsZero() {
				t.Fatalf("partial blocked: %+v", s)
			}
		case 2:
			if !s.LastFullCoverageAt.Equal(now) || len(s.AutoHolds) != 0 || s.InvitationError != "" {
				t.Fatalf("recovery: %+v", s)
			}
		case 3:
			if s.Access["o/a"].RenamedTo != "o/renamed" || s.Access["o/a"].WriteReview == gh.AccessAvailable || res.Watched["o/renamed"] || s.AutoHolds["o/a"] == "" {
				t.Fatalf("rename migrated authority: %+v", s)
			}
		}
	}
}

func TestScanTimeoutAndPageFailurePreserveLastKnownCounts(t *testing.T) {
	var fail atomic.Bool
	cache := NewMemoryPullsCache()
	w := roundWatcher(t, Options{Pulls: cache, ReadTimeout: 250 * time.Millisecond, RoundBudget: 3 * time.Second}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"o"}`)
			return
		case "/graphql":
			w.WriteHeader(503)
			return
		case "/user/repository_invitations":
			fmt.Fprint(w, "[]")
			return
		case "/repos/o/hung/pulls":
			if fail.Load() {
				fmt.Fprint(w, "[")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
		case "/repos/o/pages/pulls":
			if fail.Load() {
				if r.URL.Query().Has("page") {
					w.WriteHeader(500)
					return
				}
				w.Header().Set("Link", `</repos/o/pages/pulls?page=2>; rel="next"`)
				fmt.Fprint(w, "[]")
				return
			}
		}
		fmt.Fprint(w, `[{"number":1,"head":{"sha":"h"},"state":"open","requested_reviewers":[]}]`)
	})
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/hung", Watch: true}, {Name: "o/pages", Watch: true}, {Name: "o/good", Watch: true}}}
	for _, res := range roundPoll(t, w, cfg).Repos {
		if err := w.SavePullsCache(res); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := cache.GetPullsCache("o/pages")
	good := w.DiscoverySnapshot().LastFullCoverageAt
	fail.Store(true)
	start := time.Now()
	result := roundPoll(t, w, cfg)
	if time.Since(start) > 2*time.Second {
		t.Fatal("hung body stalled round")
	}
	for _, res := range result.Repos {
		if err := w.SavePullsCache(res); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := cache.GetPullsCache("o/pages")
	s := w.DiscoverySnapshot()
	if s.Scans["o/hung"].ErrorCode != "timeout" || s.Scans["o/pages"].State != "failed" || s.Scans["o/pages"].LastOpenCount != 1 || s.AutoHolds["o/pages"] != "scan_unverified" || s.Scans["o/good"].State != "success" || !s.LastFullCoverageAt.Equal(good) || before == "" || before != after {
		t.Fatalf("failed round: %+v", s)
	}
	fail.Store(false)
	roundPoll(t, w, cfg)
	if len(w.DiscoverySnapshot().AutoHolds) != 0 {
		t.Fatal("unrecovered")
	}
}

func TestFairScanRotationAndRateReserveAppliesToPages(t *testing.T) {
	now := time.Unix(1733000000, 0)
	var granted atomic.Bool
	var first atomic.Value
	var secondPage atomic.Bool
	w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			w.Header().Set("X-RateLimit-Remaining", "11")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(now.Add(time.Minute).Unix()))
			fmt.Fprint(w, `{"login":"o"}`)
		case "/graphql":
			w.WriteHeader(503)
		case "/user/repository_invitations":
			fmt.Fprint(w, "[]")
		default:
			if r.URL.Query().Has("page") {
				secondPage.Store(true)
				fmt.Fprint(w, "[]")
				return
			}
			if granted.CompareAndSwap(false, true) {
				first.Store(r.URL.Path)
			}
			w.Header().Set("X-RateLimit-Remaining", "10")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(now.Add(time.Minute).Unix()))
			w.Header().Set("Link", `<`+r.URL.Path+`?page=2>; rel="next"`)
			fmt.Fprint(w, "[]")
		}
	})
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/b", Watch: true}, {Name: "o/a", Watch: true}}}
	for _, want := range []string{"a", "b"} {
		granted.Store(false)
		res := roundPoll(t, w, cfg)
		if summary := res.Outcome.Summary; !summary.RateLimited || summary.SkippedRepos != 2 || summary.FailedRepos != 0 || len(res.Repos) != 2 {
			t.Fatalf("rate reserve summary: %+v", summary)
		}
		for _, repo := range res.Repos {
			if !repo.Skipped || repo.Err != nil {
				t.Fatalf("local reserve should skip %s: %+v", repo.Repo, repo)
			}
		}
		s := w.DiscoverySnapshot()
		if secondPage.Load() || first.Load() != "/repos/o/"+want+"/pulls" || s.Scans["o/a"].State != "rate_limited" || s.Scans["o/b"].State != "rate_limited" {
			t.Fatalf("first=%v; scans=%+v", first.Load(), s.Scans)
		}
		now = now.Add(2 * time.Minute)
	}
}

func TestLateOwnerResultCannotReplaceNewIdentity(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var switched atomic.Bool
	w := roundWatcher(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			if switched.Load() {
				fmt.Fprint(w, `{"login":"b"}`)
			} else {
				fmt.Fprint(w, `{"login":"a"}`)
			}
		case "/user/repos":
			if !switched.Load() && !r.URL.Query().Has("affiliation") {
				close(started)
				<-release
				fmt.Fprint(w, `[{"full_name":"a/private","private":true}]`)
				return
			}
			fmt.Fprint(w, `[{"full_name":"b/public"}]`)
		case "/graphql":
			w.WriteHeader(503)
		default:
			fmt.Fprint(w, "[]")
		}
	})
	oldDone := make(chan error, 1)
	go func() {
		_, err := w.Poll(t.Context(), store.Config{Watch: store.WatchConfig{Owners: []string{"a"}}}, nil)
		oldDone <- err
	}()
	<-started
	switched.Store(true)
	roundPoll(t, w, store.Config{Watch: store.WatchConfig{Owners: []string{"b"}}})
	close(release)
	if err := <-oldDone; err == nil {
		t.Fatal("stale poll accepted")
	}
	if s := w.DiscoverySnapshot(); len(s.Repositories) != 1 || s.Repositories["b/public"].FullName == "" || len(s.Access) != 1 || s.Scans["b/public"].State != "success" {
		t.Fatalf("late callback: %+v", s)
	}
}

func TestBudgetLeavesUnstartedReposForNextRound(t *testing.T) {
	var stalled atomic.Bool
	stalled.Store(true)
	var reads atomic.Int32
	w := roundWatcher(t, Options{ReadTimeout: 3 * time.Second, RoundBudget: 1200 * time.Millisecond, ProbeReserve: 200 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"o"}`)
		case "/graphql":
			w.WriteHeader(503)
		case "/user/repository_invitations":
			fmt.Fprint(w, "[]")
		default:
			if stalled.Load() {
				reads.Add(1)
				fmt.Fprint(w, "[")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, "[]")
		}
	})
	var cfg store.Config
	for i := 0; i <= maxPollConcurrency; i++ {
		cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: fmt.Sprintf("o/r%d", i), Watch: true})
	}
	res := roundPoll(t, w, cfg)
	w.RecordPoll(t.Context(), *res.Outcome)
	if health := w.Health(); health.LastSuccessfulPollAt != nil || health.PollSummary == nil || health.PollSummary.SkippedRepos != 1 || health.PollSummary.FailureKind != "timeout" {
		t.Fatalf("round timeout: %+v", health)
	}
	s := w.DiscoverySnapshot()
	if reads.Load() != maxPollConcurrency || s.Scans["o/r8"].State != "not_attempted" || !s.Scans["o/r8"].LastAttemptAt.IsZero() || len(s.Scans) != 9 {
		t.Fatalf("unattempted: %+v", s.Scans)
	}
	for i := 0; i < maxPollConcurrency; i++ {
		if s.Scans[fmt.Sprintf("o/r%d", i)].ErrorCode != "timeout" {
			t.Fatalf("timeouts: %+v", s.Scans)
		}
	}
	stalled.Store(false)
	res = roundPoll(t, w, cfg)
	w.RecordPoll(t.Context(), *res.Outcome)
	if health := w.Health(); health.LastSuccessfulPollAt == nil || health.PollSummary != nil {
		t.Fatalf("health after recovery: %+v", health)
	}
	if s := w.DiscoverySnapshot(); s.LastFullCoverageAt.IsZero() || len(s.AutoHolds) > 0 {
		t.Fatalf("recovery: %+v", s.Scans)
	}
}

func TestFailedAffiliationSharedPerRoundAndScopedByOwner(t *testing.T) {
	var shared, primary atomic.Int32
	now := time.Unix(1733000000, 0)
	w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"viewer"}`)
		case "/users/a", "/users/b":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/users/a/repos", "/users/b/repos":
			primary.Add(1)
			fmt.Fprint(w, "[]")
		case "/user/repos":
			if r.URL.Query().Has("page") {
				w.WriteHeader(500)
				return
			}
			shared.Add(1)
			w.Header().Set("Link", `</user/repos?page=2>; rel="next"`)
			fmt.Fprint(w, `[{"full_name":"A/one"},{"full_name":"b/two"},{"full_name":"c/other"}]`)
		case "/graphql":
			w.WriteHeader(503)
		default:
			fmt.Fprint(w, "[]")
		}
	})
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"a", "b"}}}
	for range 2 {
		roundPoll(t, w, cfg)
		s := w.DiscoverySnapshot()
		now = now.Add(time.Minute)
		if len(s.Repositories) != 2 || s.Owners["a"].Affiliated.Pages != 1 || s.Owners["b"].State != "partial" || len(s.AutoHolds) != 2 {
			t.Fatalf("partial affiliation: %+v", s)
		}
	}
	if shared.Load() != 2 || primary.Load() != 4 {
		t.Fatalf("shared=%d primary=%d", shared.Load(), primary.Load())
	}
}

func TestPrepareTimeoutKeepsKnownPullsWithoutReportingSuccess(t *testing.T) {
	w := roundWatcher(t, Options{ReadTimeout: 3 * time.Second, RoundBudget: 1200 * time.Millisecond, ProbeReserve: 200 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"viewer"}`)
		case "/user/repository_invitations":
			fmt.Fprint(w, "[")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/repos/o/app/pulls":
			fmt.Fprint(w, `[{"number":1,"state":"open","head":{"sha":"abc"}}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	w.RecordPoll(t.Context(), PollOutcome{Summary: PollSummary{FailureKind: "identity"}})
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/app", Watch: true}}}
	res := roundPoll(t, w, cfg)
	if len(res.Repos) != 1 || len(res.Repos[0].Pulls) != 1 || res.Outcome.Cancelled {
		t.Fatalf("partial results lost: %+v", res)
	}
	w.RecordPoll(t.Context(), *res.Outcome)
	if health := w.Health(); health.LastFullCoverageAt != nil || health.LastSuccessfulPollAt != nil || health.PollSummary == nil || health.PollSummary.FailureKind != "timeout" {
		t.Fatalf("prepare timeout: %+v", health)
	}
}

func TestLocalReservePreservesIdentityNotRoundCaches(t *testing.T) {
	now := time.Unix(1733000000, 0)
	reset := now.Add(2 * time.Hour)
	var invites, affiliated atomic.Int32
	w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"viewer"}`)
		case "/users/a":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/user/repos":
			if affiliated.Add(1) == 1 {
				w.WriteHeader(500)
				return
			}
			fmt.Fprint(w, `[{"full_name":"a/new"}]`)
		case "/user/repository_invitations":
			invites.Add(1)
			fmt.Fprint(w, "[]")
		case "/repos/a/app/pulls":
			w.Header().Set("X-RateLimit-Remaining", "10")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
			fmt.Fprint(w, "[]")
		default:
			fmt.Fprint(w, "[]")
		}
	})
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"a"}}}
	w.RefreshDiscoveredRepos(t.Context(), cfg, &PollOutcome{})
	first := w.discovery.round
	at := w.discovery.invitationAt
	if !first.AffiliatedRead() || w.discovery.owners["a"].State != "partial" || at.IsZero() {
		t.Fatal("expected incomplete affiliation and fresh invitations")
	}
	if pulls := w.FetchPulls(t.Context(), store.RepoConfig{Name: "a/app"}); pulls.Err != nil {
		t.Fatal(pulls.Err)
	}
	now = now.Add(61 * time.Minute)
	ctx, err := w.startRound(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	check := checkFor(ctx)
	if check == first || check.Reviewer() != "viewer" || check.AffiliatedRead() {
		t.Fatal("reserve reused a previous round")
	}
	w.refreshDiscoveredRepos(ctx, cfg, &PollOutcome{}, nil)
	if !w.discovery.invitationAt.Equal(at) || w.discovery.invitationError == "" || invites.Load() != 1 {
		t.Fatal("stale invitations treated as fresh")
	}
	now = reset.Add(time.Second)
	if got := check.ListOwnerRepos(ctx, "a"); !got.Complete() || len(got.Repos) != 1 || affiliated.Load() != 2 {
		t.Fatalf("affiliation after reset: %+v", got)
	}
	w.RefreshDiscoveredRepos(t.Context(), cfg, &PollOutcome{})
	if invites.Load() != 2 || w.discovery.invitationError != "" || !w.discovery.invitationAt.Equal(now) {
		t.Fatal("invitations did not recover")
	}
}

func TestOpenPullsReadFailureNotOwnerWriteFailure(t *testing.T) {
	disk := &failingVisibility{}
	readErr := errors.New("local PR list unavailable")
	reads, logs := 0, 0
	w := roundWatcher(t, Options{Owners: disk, OpenRepos: func() (map[string][]string, error) {
		reads++
		if reads == 1 {
			return nil, readErr
		}
		return nil, nil
	}, Logf: func(string, ...any) { logs++ }}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"viewer"}`)
		case "/users/a", "/users/b":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/user/repos":
			fmt.Fprint(w, `[{"full_name":"a/app","private":true},{"full_name":"b/app","private":true}]`)
		default:
			fmt.Fprint(w, "[]")
		}
	})
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"a", "b"}}}
	var outcome PollOutcome
	w.RefreshDiscoveredRepos(t.Context(), cfg, &outcome)
	if !errors.Is(outcome.OpenPullsErr, readErr) || outcome.Summary != (PollSummary{FailureKind: "open_pulls"}) || logs != 1 || reads != 1 || disk.writes != 0 {
		t.Fatalf("outcome=%+v reads=%d logs=%d writes=%d", outcome, reads, logs, disk.writes)
	}
	for _, owner := range []string{"a", "b"} {
		if row := w.discovery.owners[owner]; row.Persistence != "" || w.discoveryAuthoritative[owner] || w.discovery.confirmed[owner+"/app"] || w.AutoHoldReason(owner+"/app") != string(policy.ReasonPartialDiscovery) {
			t.Fatalf("unexpected visibility: %+v", row)
		}
	}
	w.RefreshDiscoveredRepos(t.Context(), cfg, &PollOutcome{})
	if reads != 2 || disk.writes != 2 || !w.discoveryAuthoritative["a"] || !w.discoveryAuthoritative["b"] || len(w.discovery.confirmed) != 2 {
		t.Fatalf("incomplete recovery: %+v", w.DiscoverySnapshot())
	}
}

func TestServerRateLimitIsNotLocalReserve(t *testing.T) {
	now := time.Unix(1733000000, 0)
	var identityReads atomic.Int32
	w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" && identityReads.Add(1) == 1 {
			fmt.Fprint(w, `{"login":"viewer"}`)
			return
		}
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "a/app", Watch: true}}}
	ctx, err := w.startRound(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var outcome PollOutcome
	results, _ := w.FetchAllPulls(ctx, cfg.Repos, &outcome)
	if results[0].Skipped || gh.ReadErrorCode(results[0].Err) != "rate_limited" || outcome.Summary.SkippedRepos != 0 {
		t.Fatalf("server 429 was skipped: %+v", results[0])
	}
	now = now.Add(2 * time.Minute)
	if _, err := w.startRound(t.Context(), cfg); err == nil || identityReads.Load() != 2 {
		t.Fatalf("identity verification fell back on actual server failure: %v", err)
	}
}

func TestInvalidPullRowPreservesCoverageAndCache(t *testing.T) {
	now := time.Unix(1733000000, 0)
	cache := NewMemoryPullsCache()
	var invalid atomic.Bool
	var reverse atomic.Bool
	w := roundWatcher(t, Options{Pulls: cache, Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"o"}`)
		case "/graphql":
			w.WriteHeader(503)
		case "/user/repository_invitations":
			fmt.Fprint(w, "[]")
		default:
			if invalid.Load() && r.URL.Path == "/repos/o/r/pulls" {
				second := r.URL.Query().Get("page") == "2"
				if !second {
					w.Header().Set("Link", `</repos/o/r/pulls?page=2>; rel="next"`)
				}
				if second != reverse.Load() {
					fmt.Fprint(w, `[{"number":1,"state":"open"}]`)
				} else {
					fmt.Fprint(w, `[{"number":1,"state":"open","head":{"sha":"new"}}]`)
				}
				return
			}
			fmt.Fprint(w, `[{"number":1,"state":"open","head":{"sha":"old"}}]`)
		}
	})
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/r", Watch: true}, {Name: "o/good", Watch: true}}}
	poll := func() DiscoverySnapshot {
		result := roundPoll(t, w, cfg)
		for _, res := range result.Repos {
			if invalid.Load() && res.Repo == "o/r" && (len(res.UpdatedCache.Pages) != 2 || len(res.Pulls) != 1 || res.Pulls[0].HeadSHA != "new") {
				t.Fatalf("lost valid observation: %+v", res)
			}
			if err := w.SavePullsCache(res); err != nil {
				t.Fatal(err)
			}
		}
		w.RecordPoll(t.Context(), *result.Outcome)
		return w.DiscoverySnapshot()
	}
	first := poll()
	before, _ := cache.GetPullsCache("o/r")
	if before == "" || !first.LastFullCoverageAt.Equal(now) {
		t.Fatal("missing trusted baseline")
	}
	invalid.Store(true)
	now = now.Add(time.Minute)
	second := poll()
	after, _ := cache.GetPullsCache("o/r")
	bad := second.Scans["o/r"]
	if bad.State != "failed" || !bad.LastSuccessAt.Equal(first.LastFullCoverageAt) || bad.LastOpenCount != 1 || !second.LastFullCoverageAt.Equal(first.LastFullCoverageAt) || before != after || second.AutoHolds["o/r"] != "scan_unverified" || !second.Scans["o/good"].LastSuccessAt.Equal(now) {
		t.Fatalf("scan=%+v coverage=%v cache changed=%v", bad, second.LastFullCoverageAt, before != after)
	}
	if summary := w.Health().PollSummary; summary == nil || summary.FailedRepos != 1 {
		t.Fatalf("summary=%+v", summary)
	}
	reverse.Store(true)
	now = now.Add(time.Minute)
	if reversed := poll(); reversed.Scans["o/r"].State != "failed" || !reversed.LastFullCoverageAt.Equal(first.LastFullCoverageAt) {
		t.Fatal("invalid first row hidden")
	}
	invalid.Store(false)
	now = now.Add(time.Minute)
	if !poll().LastFullCoverageAt.Equal(now) {
		t.Fatal("valid round did not restore coverage")
	}
}

func TestPartialDiscoveryGraceWindow(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	var failRefresh atomic.Bool
	w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"o"}`)
		case "/user/repos", "/users/o/repos":
			if failRefresh.Load() {
				w.WriteHeader(503)
				return
			}
			if r.URL.Path == "/user/repos" {
				fmt.Fprint(w, `[{"full_name":"o/r"}]`)
				return
			}
			fmt.Fprint(w, "[]")
		case "/graphql":
			w.WriteHeader(503)
		default:
			fmt.Fprint(w, "[]")
		}
	})
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
	roundPoll(t, w, cfg)
	if got := w.AutoHoldReason("o/r"); got != "" {
		t.Fatalf("initial hold = %q, want empty", got)
	}
	// Past 1h refresh TTL but within the 15-minute grace window: even if the
	// routine hourly refresh fails and marks the owner stale, it must NOT
	// immediately trigger partial_discovery.
	failRefresh.Store(true)
	now = now.Add(ownerRefreshTTL + 5*time.Minute)
	roundPoll(t, w, cfg)
	if snap := w.DiscoverySnapshot(); snap.Owners["o"].State != "stale" {
		t.Fatalf("expected stale state after failed hourly refresh, got %+v", snap.Owners["o"])
	}
	if got := w.AutoHoldReason("o/r"); got != "" {
		t.Fatalf("within grace window after failed hourly refresh hold = %q, want empty", got)
	}
	// Unconfirmed repos must still hold even within the stale grace window.
	if got := w.AutoHoldReason("o/unconfirmed"); got != string(policy.ReasonPartialDiscovery) {
		t.Fatalf("unconfirmed repo within stale grace hold = %q, want %q", got, policy.ReasonPartialDiscovery)
	}
	// At/past 1h + 15m grace window: must trigger partial_discovery.
	now = now.Add(10 * time.Minute)
	if got := w.AutoHoldReason("o/r"); got != string(policy.ReasonPartialDiscovery) {
		t.Fatalf("past grace window hold = %q, want %q", got, policy.ReasonPartialDiscovery)
	}
}

func TestScopeUsesCurrentConfigExplicitExemption(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"o"}`)
		case "/user/repos":
			fmt.Fprint(w, `[{"full_name":"o/r"}]`)
		case "/graphql":
			w.WriteHeader(503)
		default:
			fmt.Fprint(w, "[]")
		}
	})
	explicitCfg := store.Config{
		Watch: store.WatchConfig{Owners: []string{"o"}},
		Repos: []store.RepoConfig{{Name: "o/r", WatchMode: store.RepoWatchInclude}},
	}
	roundPoll(t, w, explicitCfg)
	// Advance past owner discovery TTL + grace without polling again.
	now = now.Add(ownerRefreshTTL + ownerRefreshGrace + time.Minute)
	if got := w.Scope(explicitCfg, "o/r").AutoHoldReason; got != "" {
		t.Fatalf("explicit config should stay exempt from expired owner discovery, got %q", got)
	}
	ownerOnlyCfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
	if got := w.Scope(ownerOnlyCfg, "o/r").AutoHoldReason; got != string(policy.ReasonPartialDiscovery) {
		t.Fatalf("removing explicit include must apply expired owner discovery hold, got %q", got)
	}
}
