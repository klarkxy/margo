package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func assertSuccessfulPoll(t *testing.T, svc *Service, want time.Time) {
	t.Helper()
	if got := svc.Health(); got.LastSuccessfulPollAt == nil || !got.LastSuccessfulPollAt.Equal(want) {
		t.Fatalf("last successful poll = %v, want %v", got.LastSuccessfulPollAt, want)
	}
}

func TestPollHealthEmptyPausedFailedAndRecovered(t *testing.T) {
	f := newFixture(t, "mine")
	cfg := store.DefaultConfig()
	loadErr := errors.New("invalid settings")
	var fail bool
	f.svc.loadConfig = func() (store.Config, error) {
		if fail {
			return cfg, loadErr
		}
		return cfg, nil
	}
	if got := f.svc.Health(); got.Readiness != Starting || got.LastSuccessfulPollAt != nil || got.PollSummary != nil {
		t.Fatalf("initial health = %+v", got)
	}
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if got := f.svc.Health(); got.LastSuccessfulPollAt != nil || got.PollSummary != nil || f.count.Load() != 0 {
		t.Fatalf("paused before first poll: %+v, requests=%d", got, f.count.Load())
	}
	if err := f.db.SetPaused(false); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	last := f.now()
	assertSuccessfulPoll(t, f.svc, last)
	f.advance(time.Minute)
	fail = true
	if err := f.svc.PollOnce(context.Background()); !errors.Is(err, loadErr) {
		t.Fatalf("poll returned %v, want %v", err, loadErr)
	}
	if got := f.svc.Health().PollSummary; got == nil || *got != (PollSummary{FailureKind: "settings"}) {
		t.Fatalf("settings failure summary = %+v", got)
	}
	fail = false
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	assertSuccessfulPoll(t, f.svc, last)
	if got := f.svc.Health().PollSummary; got == nil || got.FailureKind != "settings" {
		t.Fatalf("pause cleared prior summary: %+v", got)
	}
	if err := f.db.SetPaused(false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = f.svc.PollOnce(ctx)
	assertSuccessfulPoll(t, f.svc, last)
	if got := f.svc.Health().PollSummary; got == nil || got.FailureKind != "settings" {
		t.Fatalf("canceled poll replaced prior summary: %+v", got)
	}
	f.poll(t)
	assertSuccessfulPoll(t, f.svc, f.now())
	if got := f.svc.Health().PollSummary; got != nil {
		t.Fatalf("successful empty poll did not clear summary: %+v", got)
	}
}

func TestPollHealthPartialFailuresAndCloseFailure(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(store.SetCacheDirForTest(cache))
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	path := filepath.Join(cache, "state", "margo.db")
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}
	raw, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER refuse_close BEFORE UPDATE ON pulls WHEN NEW.state = 'closed'
		BEGIN SELECT RAISE(FAIL, 'cannot close'); END`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if err := db.UpsertPull(store.Pull{Repo: "o/close", Number: i, State: "open"}); err != nil {
			t.Fatal(err)
		}
	}
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/users/team":
			if fail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"type":"Organization"}`)
		case "/repos/o/bad/pulls":
			if fail.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprint(w, "[]")
		default:
			fmt.Fprint(w, "[]")
		}
	}))
	defer server.Close()
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/ok", Watch: true}, {Name: "o/bad", Watch: true}, {Name: "o/CLOSE", Watch: true}}}
	cfg.Watch.Owners = []string{"team", "TEAM"}
	closeLogs := 0
	svc := New(Options{
		DB: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, LoadConfig: func() (store.Config, error) { return cfg, nil },
		Logf: func(format string, args ...any) {
			if strings.HasPrefix(strings.ToLower(fmt.Sprintf(format, args...)), "poll o/close:") {
				closeLogs++
			}
		},
	})
	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatalf("partial failure changed PollOnce contract: %v", err)
	}
	health := svc.Health()
	if health.LastSuccessfulPollAt != nil || health.PollSummary == nil || *health.PollSummary != (PollSummary{FailedOwners: 1, FailedRepos: 2}) {
		t.Fatalf("partial failure: %+v, summary=%+v", health, health.PollSummary)
	}
	if closeLogs != 1 {
		t.Fatalf("logged close failure %d times, want 1", closeLogs)
	}
	if _, err := raw.Exec(`DROP TRIGGER refuse_close`); err != nil {
		t.Fatal(err)
	}
	fail.Store(false)
	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := svc.Health(); got.LastSuccessfulPollAt == nil || got.PollSummary != nil {
		t.Fatalf("partial failure recovery: %+v", got)
	}
}

func TestPollHealthRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		repos, failed, skipped int
		remaining, repoQuota   string
		wantReset, retryAfter  bool
		rejectStatus           int
		rejectMessage          string
	}{
		{name: "single core gate", repos: 1, remaining: "9", wantReset: true, skipped: 1},
		{name: "single typed without reset", repos: 1, rejectStatus: http.StatusTooManyRequests, failed: 1},
		{name: "single typed with retry-after", repos: 1, retryAfter: true, rejectStatus: http.StatusTooManyRequests, failed: 1},
		{name: "multi initial core gate at ten", repos: 3, remaining: "10", wantReset: true, skipped: 3},
		{name: "multi gate after first repo", repos: 3, remaining: "11", wantReset: true, repoQuota: "9", skipped: 2},
		{name: "multi typed without reset", repos: 3, rejectStatus: http.StatusTooManyRequests, failed: 1},
		{name: "secondary forbidden with unrelated core reset", repos: 1, repoQuota: "42", rejectStatus: http.StatusForbidden, rejectMessage: "You have exceeded a secondary RATE LIMIT", failed: 1},
		{name: "secondary too many requests with unrelated core reset", repos: 3, repoQuota: "42", rejectStatus: http.StatusTooManyRequests, failed: 1},
		{name: "primary forbidden with core reset", repos: 1, repoQuota: "0", rejectStatus: http.StatusForbidden, wantReset: true, failed: 1},
		{name: "secondary forbidden with retry-after", repos: 1, repoQuota: "42", rejectStatus: http.StatusForbidden, retryAfter: true, failed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "mine")
			var throttled atomic.Bool
			var requests atomic.Int32
			reset := f.now().Add(time.Hour)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/user":
					if throttled.Load() && tc.remaining != "" {
						w.Header().Set("X-RateLimit-Remaining", tc.remaining)
						w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
					}
					fmt.Fprint(w, `{"login":"me"}`)
					return
				case r.URL.Path == "/graphql":
					var query struct {
						Variables struct{ Name string }
					}
					if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
						t.Errorf("decode access probe: %v", err)
						http.Error(w, "invalid access probe", http.StatusBadRequest)
						return
					}
					fmt.Fprintf(w, `{"data":{"viewer":{"login":"me"},"repository":{"nameWithOwner":%q,"isPrivate":true,"viewerPermission":"READ"}}}`, "o/"+query.Variables.Name)
					return
				case strings.HasSuffix(r.URL.Path, "/pulls"):
					requests.Add(1)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if throttled.Load() && r.URL.Path == "/repos/o/r0/pulls" {
					if tc.repoQuota != "" {
						w.Header().Set("X-RateLimit-Remaining", tc.repoQuota)
						w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
					}
					if tc.rejectStatus != 0 {
						if tc.retryAfter {
							w.Header().Set("Retry-After", "60")
						}
						w.WriteHeader(tc.rejectStatus)
						fmt.Fprintf(w, `{"message":%q}`, tc.rejectMessage)
						return
					}
				}
				fmt.Fprint(w, "[]")
			}))
			defer server.Close()
			cfg := store.Config{}
			for i := range tc.repos {
				cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: fmt.Sprintf("o/r%d", i), Watch: true})
			}
			f.svc.loadConfig = func() (store.Config, error) { return cfg, nil }
			f.svc.setGitHub(&gh.Client{BaseURL: server.URL, HTTP: server.Client()})
			f.poll(t)
			last := f.now()
			f.advance(time.Minute)
			f.svc.w.UpdateDebugState(func(st *watch.DebugState) {
				st.User = ""
			})
			throttled.Store(true)
			requests.Store(0)
			f.poll(t)
			assertSuccessfulPoll(t, f.svc, last)
			got := f.svc.Health().PollSummary
			if got == nil || !got.RateLimited || got.FailedRepos != tc.failed || got.SkippedRepos != tc.skipped {
				t.Fatalf("rate summary = %+v", got)
			}
			if n := requests.Load(); int(n) != tc.repos-tc.skipped {
				t.Fatalf("repo requests = %d, want %d", n, tc.repos-tc.skipped)
			}
			switch {
			case tc.wantReset:
				if got.RateLimitResetAt == nil || !got.RateLimitResetAt.Equal(reset) {
					t.Fatalf("reset = %v, want %v", got.RateLimitResetAt, reset)
				}
			case tc.retryAfter:
				if got.RateLimitResetAt == nil || !got.RateLimitResetAt.Equal(f.now().Add(time.Minute)) {
					t.Fatalf("Retry-After reset = %v", got.RateLimitResetAt)
				}
			default:
				if got.RateLimitResetAt != nil {
					t.Fatalf("invented a reset: %v", got.RateLimitResetAt)
				}
			}
			throttled.Store(false)
			f.advance(2 * time.Hour)
			f.poll(t)
			assertSuccessfulPoll(t, f.svc, f.now())
			if got := f.svc.Health().PollSummary; got != nil {
				t.Fatalf("rate-limit recovery did not clear summary: %+v", got)
			}
		})
	}
}
