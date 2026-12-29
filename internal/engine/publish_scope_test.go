package engine

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// Keep the discovery facts fixed while the configuration changes between polls.
type publishScopeWatcher struct{ *fakeWatcher }

func (w publishScopeWatcher) Scope(cfg store.Config, repo string) policy.RepoScope {
	scope := w.fakeWatcher.Scope(cfg, repo)
	scope.Watched = watch.ResolveRepoScope(cfg, repo, watch.RepoFacts{Listed: true, Fork: true}).InScope
	return scope
}

func TestAutoPostRechecksCurrentScope(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		change      func(*store.Config)
		want        string
	}{
		{"global disabled", "during", func(c *store.Config) { c.Watch.AutoPost = false }, ReasonAutoPostDisabled},
		{"owner removed", "before", func(c *store.Config) { c.Watch.Owners = nil }, string(policy.ReasonNotWatched)},
		{"fork excluded", "before", func(c *store.Config) { c.Watch.IncludeForks = false }, string(policy.ReasonNotWatched)},
		{"repo excluded", "before", func(c *store.Config) {
			c.Repos = []store.RepoConfig{{Name: "O/R", WatchMode: store.RepoWatchExclude}}
		}, string(policy.ReasonNotWatched)},
		{"review rule revoked", "before", func(c *store.Config) {
			c.Routes = []store.RouteConfig{{Authors: []string{"@author"}, Action: store.RouteActionSkip}}
		}, string(policy.ReasonRuleSkip)},
		{"legacy authors narrowed", "during", func(c *store.Config) { c.Watch.Authors = []string{"OWNER"} }, string(policy.ReasonNoRuleMatched)},
		{"rule disables global", "during", func(c *store.Config) {
			c.Routes = []store.RouteConfig{{Repos: []string{"o/r"}, AutoPost: boolPtr(false)}}
		}, ReasonAutoPostDisabled},
		{"unrelated rule still enabled", "before", func(c *store.Config) {
			c.Repos = []store.RepoConfig{{Name: "o/r", AutoPost: boolPtr(false)}}
			c.Routes = []store.RouteConfig{{Repos: []string{"o/other"}, AutoPost: boolPtr(true)}}
		}, ReasonAutoPostDisabled},
		{"account changed", "during", func(c *store.Config) { c.GitHub.User = "other" }, ReasonAccountChanged},
		{"lower priority rule cannot grant", "before", func(c *store.Config) {
			c.Watch.AutoPost = false
			c.Routes = []store.RouteConfig{
				{Action: store.RouteActionReview},
				{Action: store.RouteActionReview, AutoPost: boolPtr(true)},
			}
		}, ReasonAutoPostDisabled},
		{"reload failed", "during", nil, "failed"},
		{"missing live reviewers", "unknown reviewers", func(c *store.Config) { c.Watch.Who = "requested" }, ReasonScopeChanged},
		{"uncertain override", "unknown reviewers", func(c *store.Config) {
			c.Routes = []store.RouteConfig{{Who: []string{"!requested"}, AutoPost: boolPtr(false)}}
		}, ReasonScopeChanged},
		{"unrelated unknown override", "unknown reviewers", func(c *store.Config) {
			c.Routes = []store.RouteConfig{{Repos: []string{"o/other"}, Who: []string{"!requested"}, AutoPost: boolPtr(false)}}
		}, "posted"},
		{"matching rule overrides repo", "during", func(c *store.Config) {
			c.Repos = []store.RepoConfig{{Name: "o/r", AutoPost: boolPtr(false)}}
			c.Routes = []store.RouteConfig{{Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview, AutoPost: boolPtr(true)}}
		}, "posted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.GitHub.User = "me"
			h.cfg.Watch.AutoPost, h.cfg.Watch.IncludeForks = true, true
			h.cfg.Watch.Owners = []string{"o"}
			h.cfg.Watch.Debounce = "1ms"
			h.engine.watcher = publishScopeWatcher{h.watcher}
			pull := openPull(1, "me", "abc")
			pull.ReviewersKnown, pull.RequestedReviewers = true, []string{"me"}
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", pull)}
			reviewers := `[{"login":"me"}]`
			if tc.phase == "unknown reviewers" {
				reviewers = "null"
			}

			var reads, writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/o/r/pulls/1":
					reads.Add(1)
					fmt.Fprintf(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":%s}`, reviewers)
				case "GET /user":
					fmt.Fprint(w, `{"login":"me","id":7}`)
				case "POST /repos/o/r/pulls/1/reviews":
					writes.Add(1)
					fmt.Fprint(w, `{"id":42,"submitted_at":"2026-01-02T03:04:05Z"}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			h.engine.publisher = RunnerPublisher{
				Book: h.book, GitHub: &gh.Client{User: "me", BaseURL: server.URL, HTTP: server.Client()},
				LoadForPost: func() (store.Config, error) {
					cfg := h.cfg
					// Changes can precede dispatch or land during the live PR read.
					if tc.phase == "before" || reads.Load() != 0 {
						if tc.change == nil {
							return store.Config{}, errors.New("config unavailable")
						}
						tc.change(&cfg)
					}
					return cfg, nil
				},
			}
			h.start()
			defer h.stop()
			h.releasePoll()
			h.advance(time.Millisecond)
			a := h.awaitStarted()
			finished := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc")})
			h.waitPubsIdle()
			view, _ := h.engine.Attempt(a.ID)
			d, err := h.book.LoadDraft(finished.DraftID)
			if err != nil || reads.Load() != 1 || view.Publish == nil || d.Posting || d.PublishIntent != nil {
				t.Fatalf("reads=%d publication=%+v intent=%+v err=%v", reads.Load(), view.Publish, d.PublishIntent, err)
			}
			if tc.want == "posted" {
				if writes.Load() != 1 || view.Publish.Status != "posted" || d.Posted == nil || d.Posted.ReviewID != 42 {
					t.Fatalf("writes=%d publication=%+v receipt=%+v", writes.Load(), view.Publish, d.Posted)
				}
				return
			}
			if writes.Load() != 0 || d.Status != store.DraftOpen || d.Posted != nil {
				t.Fatalf("writes=%d draft=%s publication=%+v", writes.Load(), d.Status, view.Publish)
			}
			if tc.want == "failed" {
				if view.Publish.Status != "failed" || view.Publish.Error == "" {
					t.Fatalf("missing configuration error: %+v", view.Publish)
				}
			} else if view.Publish.Status != "skipped" || view.Publish.Reason != tc.want {
				t.Fatalf("publication=%+v, want skipped for %s", view.Publish, tc.want)
			}
		})
	}
}
