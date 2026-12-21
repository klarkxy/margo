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
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func testWatcher(now *time.Time, client *gh.Client) *Watcher {
	return New(Options{
		GitHub: client,
		Now:    func() time.Time { return *now },
	})
}

func TestNonAuthoritativeDiscoveryKeepsPendingAccess(t *testing.T) {
	now := time.Now()
	w := testWatcher(&now, nil)
	w.UpdateDebugState(func(st *DebugState) {
		st.VanishedPrivate = map[string]bool{"o/private": true}
		st.VanishedUnknown = map[string]time.Time{"o/unknown": now.Add(UnknownVisibilityGrace)}
		st.RepoAccess = map[string]gh.RepoAccess{
			"o/private": {Repo: "o/private", WriteReview: gh.AccessUndetermined},
			"o/unknown": {Repo: "o/unknown", Blocked: true, InviteURL: "https://github.com/o/unknown/invitations"},
			"other/r":   {Repo: "other/r", Blocked: true},
		}
	})
	private, unknown := w.DebugState().RepoAccess["o/private"], w.DebugState().RepoAccess["o/unknown"]
	w.ProbeAccess(t.Context(), store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}})
	if status := w.RepoAccess(); len(status) != 2 || status[0] != private || status[1] != unknown {
		t.Fatalf("cleanup discarded access without authoritative discovery: %+v", status)
	}
}

func TestRepoAccessRoundStopsAfterGraphQLRateLimit(t *testing.T) {
	for _, code := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var probes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "/graphql":
					probes.Add(1)
					w.Header().Set("X-RateLimit-Resource", "graphql")
					w.WriteHeader(code)
					fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED"}]}`)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			now := time.Now()
			watcher := testWatcher(&now, &gh.Client{BaseURL: server.URL, HTTP: server.Client()})
			var repos []store.RepoConfig
			for i := range 3 * MaxPollConcurrency {
				repos = append(repos, store.RepoConfig{Name: fmt.Sprintf("o/r%d", i)})
			}
			watcher.ProbeRepoAccess(t.Context(), repos, nil, nil)
			if got := probes.Load(); got < 1 || got > MaxPollConcurrency {
				t.Fatalf("sent %d GraphQL probes, want at most %d in-flight requests", got, MaxPollConcurrency)
			}
		})
	}
}

func TestRepoAccessDoesNotInheritBlockAcrossReviewers(t *testing.T) {
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"new-reviewer"}`)
		case "/graphql":
			probes.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	now := time.Now()
	watcher := testWatcher(&now, &gh.Client{BaseURL: server.URL, HTTP: server.Client()})
	watcher.UpdateDebugState(func(st *DebugState) {
		st.RepoAccess = map[string]gh.RepoAccess{
			"o/r": {Repo: "o/r", Reviewer: "old-reviewer", Blocked: true, CheckedAt: now},
		}
	})
	watcher.ProbeRepoAccess(t.Context(), []store.RepoConfig{{Name: "o/r"}}, nil, nil)
	got := watcher.RepoAccess()[0]
	if probes.Load() != 1 || got.Reviewer != "new-reviewer" || got.WriteReview != gh.AccessUndetermined || got.Blocked {
		t.Fatalf("prior account's block leaked: probes=%d status=%+v", probes.Load(), got)
	}
}

func TestUndeterminedBlockedRecheckKeepsInvitationAndReviewer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	now := time.Now()
	watcher := testWatcher(&now, &gh.Client{BaseURL: server.URL, HTTP: server.Client()})
	const invite = "https://github.com/o/r/invitations"
	watcher.UpdateDebugState(func(st *DebugState) {
		st.RepoAccess = map[string]gh.RepoAccess{
			"o/r": {Repo: "o/r", Reviewer: "reviewer", InviteURL: invite, Blocked: true, CheckedAt: now},
		}
	})
	now = now.Add(BlockedAccessInterval)
	watcher.RecheckBlockedAccess(t.Context(), store.Config{})
	got := watcher.RepoAccess()[0]
	if got.WriteReview != gh.AccessUndetermined || !got.Blocked || got.Reviewer != "reviewer" || got.InviteURL != invite || !got.CheckedAt.Equal(now) {
		t.Fatalf("undetermined recheck lost diagnostics: %+v", got)
	}
}

func TestEffectiveWatchReposExplicitEntryWins(t *testing.T) {
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "O/a", Model: "model-a"}}}
	cfg.Watch.Owners = []string{"o"}
	watcher := New(Options{})
	watcher.UpdateDebugState(func(st *DebugState) {
		st.Discovered["o"] = []gh.Repo{{Name: "a", FullName: "o/a"}, {Name: "b", FullName: "o/b"}}
	})
	repos := watcher.EffectiveWatchRepos(cfg)
	if len(repos) != 2 {
		t.Fatalf("repos %#v", repos)
	}
	if repos[0].Name != "O/a" || repos[0].Model != "model-a" || !repos[0].Watch {
		t.Fatalf("explicit entry did not win: %#v", repos[0])
	}
	if repos[1].Name != "o/b" || !repos[1].Watch {
		t.Fatalf("discovered entry %#v", repos[1])
	}
}

type accessTransport func(*http.Request) (*http.Response, error)

func (f accessTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProbeAccessDelayedAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := gh.NewReadScheduler()
		defer s.Close()
		start := time.Now()
		transport := accessTransport(func(r *http.Request) (*http.Response, error) {
			body := `{"login":"me"}`
			if r.URL.Path == "/graphql" {
				body = `{"data":{"viewer":{"login":"me"},"repository":{"nameWithOwner":"o/r","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`
			}
			if time.Since(start) > 0 {
				deadline, ok := r.Context().Deadline()
				if !ok || time.Until(deadline) != 100*time.Millisecond {
					t.Errorf("HTTP budget %v", time.Until(deadline))
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		c := &gh.Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: transport}, Scheduler: s}
		if _, err := c.CurrentUser(t.Context()); err != nil {
			t.Fatal(err)
		}
		w := New(Options{GitHub: c, ReadTimeout: 100 * time.Millisecond})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		w.ProbeRepoAccess(ctx, []store.RepoConfig{{Name: "o/r"}}, nil, nil)
		got := w.RepoAccess()
		if len(got) != 1 || got[0].WriteReview != gh.AccessAvailable || time.Since(start) != 2*time.Second {
			t.Fatalf("after %v: %+v", time.Since(start), got)
		}
		t.Logf("identity and GraphQL admitted at +1s and +2s with 100ms each")
	})
}
