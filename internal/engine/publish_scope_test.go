package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/sink"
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
		{"missing author blocks author skip", "missing author", func(c *store.Config) {
			c.Routes = []store.RouteConfig{
				{Authors: []string{"@author"}, Action: store.RouteActionSkip},
				{Action: store.RouteActionReview},
			}
		}, ReasonScopeChanged},
		{"missing author blocks who me skip", "missing author", func(c *store.Config) {
			c.Routes = []store.RouteConfig{
				{Who: []string{store.RouteWhoMe}, Action: store.RouteActionSkip},
				{Action: store.RouteActionReview},
			}
		}, ReasonScopeChanged},
		{"missing author blocks auto_post override", "missing author", func(c *store.Config) {
			c.Routes = []store.RouteConfig{
				{Authors: []string{"@author"}, AutoPost: boolPtr(false)},
				{Action: store.RouteActionReview},
			}
		}, ReasonScopeChanged},
		{"missing role blocks role skip", "missing role", func(c *store.Config) {
			c.Routes = []store.RouteConfig{
				{Authors: []string{"MEMBER"}, Action: store.RouteActionSkip},
				{Action: store.RouteActionReview},
			}
		}, ReasonScopeChanged},
		{"earlier matched rule short-circuits missing author", "missing author", func(c *store.Config) {
			c.Routes = []store.RouteConfig{
				{Authors: []string{"MEMBER"}, Action: store.RouteActionReview},
				{Authors: []string{"@author"}, Action: store.RouteActionSkip},
			}
		}, "posted"},
		{"unrelated repo skips missing author", "missing author", func(c *store.Config) {
			c.Routes = []store.RouteConfig{
				{Repos: []string{"o/other"}, Authors: []string{"@author"}, Action: store.RouteActionSkip},
				{Action: store.RouteActionReview},
			}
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
			authorLogin := `"author"`
			authorAssoc := `"MEMBER"`
			switch tc.phase {
			case "unknown reviewers":
				reviewers = "null"
			case "missing author":
				authorLogin = `""`
			case "missing role":
				authorAssoc = `""`
				h.cfg.Routes = []store.RouteConfig{{Action: store.RouteActionReview}}
			}

			var reads, writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/o/r/pulls/1":
					reads.Add(1)
					fmt.Fprintf(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"user":{"login":%s},"author_association":%s,"requested_reviewers":%s}`, authorLogin, authorAssoc, reviewers)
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

func TestAutoPostBlocksExternalDiskAccountChange(t *testing.T) {
	for _, tc := range []struct {
		name      string
		phase     string
		wantReads int32
	}{
		{"before dispatch", "before", 0},
		{"during live read", "during", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.GitHub.User = "me"
			h.cfg.Watch.AutoPost, h.cfg.Watch.IncludeForks = true, true
			h.cfg.Watch.Owners = []string{"o"}
			h.cfg.Watch.Debounce = "1ms"
			h.engine.watcher = publishScopeWatcher{h.watcher}
			pull := openPull(1, "me", "abc")
			h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", pull)}

			var reads, writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/o/r/pulls/1":
					reads.Add(1)
					fmt.Fprint(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":[]}`)
				case "GET /user":
					fmt.Fprint(w, `{"login":"me","id":7}`)
				case "POST /repos/o/r/pulls/1/reviews":
					writes.Add(1)
					fmt.Fprint(w, `{"id":42,"submitted_at":"2026-01-02T03:04:05Z"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			h.engine.publisher = RunnerPublisher{
				Book:   h.book,
				GitHub: &gh.Client{User: "me", BaseURL: server.URL, HTTP: server.Client()},
				LoadForAutoPost: func() (store.Config, string, error) {
					diskUser := "me"
					if tc.phase == "before" || reads.Load() != 0 {
						diskUser = "reviewer-b"
					}
					return h.cfg, diskUser, nil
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
			if err != nil || reads.Load() != tc.wantReads || writes.Load() != 0 {
				t.Fatalf("reads=%d (want %d) writes=%d err=%v", reads.Load(), tc.wantReads, writes.Load(), err)
			}
			if view.Publish == nil || view.Publish.Status != "skipped" || view.Publish.Reason != ReasonAccountChanged {
				t.Fatalf("publication=%+v, want skipped (%s)", view.Publish, ReasonAccountChanged)
			}
			if d.Status != store.DraftOpen || d.PublishIntent != nil || d.Posted != nil {
				t.Fatalf("draft=%+v, want open without intent/receipt", d)
			}
		})
	}
}

func TestAutoPostCancelWinsOverReloadFailureDuringLiveRead(t *testing.T) {
	h := newHarness(t)
	h.cfg.GitHub.User = "me"
	h.cfg.Watch.AutoPost, h.cfg.Watch.IncludeForks = true, true
	h.cfg.Watch.Owners = []string{"o"}
	h.cfg.Watch.Debounce = "1ms"
	h.engine.watcher = publishScopeWatcher{h.watcher}
	pull := openPull(1, "me", "abc")
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", pull)}

	inGetPR := make(chan struct{})
	releaseGetPR := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseGetPR) }) }
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/o/r/pulls/1":
			reads.Add(1)
			close(inGetPR)
			select {
			case <-releaseGetPR:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"abc"},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":[]}`)
		case "GET /user":
			fmt.Fprint(w, `{"login":"me","id":7}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer release()
	h.engine.publisher = RunnerPublisher{
		Book:   h.book,
		GitHub: &gh.Client{User: "me", BaseURL: server.URL, HTTP: server.Client()},
		LoadForAutoPost: func() (store.Config, string, error) {
			if reads.Load() != 0 {
				return store.Config{}, "", errors.New("config temporarily broken")
			}
			return h.cfg, "me", nil
		},
	}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(time.Millisecond)
	a := h.awaitStarted()
	finished := h.finishAndWait(a.ID, ExecResult{Draft: draftFor("o", "r", 1, "abc")})
	select {
	case <-inGetPR:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for live GetPR")
	}
	if err := h.engine.Cancel(context.Background(), a.PR); err != nil {
		t.Fatalf("cancel during publish: %v", err)
	}
	release()
	h.waitPubsIdle()

	view, _ := h.engine.Attempt(a.ID)
	d, err := h.book.LoadDraft(finished.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Publish == nil || view.Publish.Status != "skipped" || view.Publish.Reason != ReasonCanceledHead || view.Publish.Error != "" || len(view.Publish.Warnings) != 0 {
		t.Fatalf("publication=%+v, want clean skipped (%s)", view.Publish, ReasonCanceledHead)
	}
	if d.Status != store.DraftStale {
		t.Fatalf("draft status=%s, want stale after cancel", d.Status)
	}
}

func TestAutoPostPartialAbandonPreservesReceiptWhenReloadFails(t *testing.T) {
	head := strings.Repeat("a", 40)
	intentID := "pub-partial-reload"
	var reads atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 77, "login": "Margo"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			reads.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"title":    "big PR",
				"state":    "open",
				"draft":    false,
				"html_url": "https://github.com/o/r/pull/7",
				"user":     map[string]any{"login": "alice"},
				"head":     map[string]any{"sha": head},
				"base":     map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":           100,
				"state":        "COMMENTED",
				"commit_id":    head,
				"html_url":     "https://github.com/o/r/pull/7#pullrequestreview-100",
				"submitted_at": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				"user":         map[string]any{"id": 77, "login": "Margo"},
				"body":         sink.PublishPartMarker(intentID),
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/100/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":                     1000,
				"pull_request_review_id": 100,
				"body":                   "<!-- margo {\"id\":\"f001\"} -->\ncomment",
				"user":                   map[string]any{"id": 77, "login": "Margo"},
			}})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer ts.Close()

	h := newHarness(t)
	draft := store.Draft{
		ID: "r-7-aaaaaaa-3", Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Status: store.DraftOpen,
		Findings: []finding.Finding{
			{ID: "f001", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 1, EndLine: 1, Title: "b1", Scenario: "s", Inline: true},
			{ID: "f002", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 2, EndLine: 2, Title: "b2", Scenario: "s", Inline: true},
		},
		PublishIntent: &store.PublishIntent{
			ID: intentID, StartedAt: time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC), Verdict: "changes-requested",
		},
	}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	pub := RunnerPublisher{
		Book:   h.book,
		GitHub: &gh.Client{BaseURL: ts.URL, Token: "tok", HTTP: ts.Client(), User: "Margo"},
		LoadForAutoPost: func() (store.Config, string, error) {
			if reads.Load() != 0 {
				return store.Config{}, "", errors.New("config unavailable during recovery")
			}
			return store.Config{GitHub: store.GitHubConfig{User: "Margo"}, Watch: store.WatchConfig{AutoPost: true}}, "Margo", nil
		},
	}

	got := pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if got.Status != "failed" || got.ReviewID != 100 || got.HTMLURL == "" || len(got.Warnings) == 0 {
		t.Fatalf("partial abandon on reload refusal should preserve receipt: %+v", got)
	}
	loaded, err := h.book.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent != nil || loaded.Posted == nil || !loaded.Posted.Partial || loaded.Posted.ReviewID != 100 {
		t.Fatalf("expected persisted partial receipt without pending intent, got draft=%+v err=%v", loaded, err)
	}
}

func TestAutoPostPartialAbandonFailureKeepsReconcileWhenDiskAccountChanged(t *testing.T) {
	head := strings.Repeat("a", 40)
	intentID := "pub-partial-pending"
	var reads atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 77, "login": "Margo"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			reads.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"title":    "big PR",
				"state":    "open",
				"draft":    false,
				"html_url": "https://github.com/o/r/pull/7",
				"user":     map[string]any{"login": "alice"},
				"head":     map[string]any{"sha": head},
				"base":     map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":           100,
				"state":        "COMMENTED",
				"commit_id":    head,
				"html_url":     "https://github.com/o/r/pull/7#pullrequestreview-100",
				"submitted_at": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				"user":         map[string]any{"id": 77, "login": "Margo"},
				"body":         sink.PublishPartMarker(intentID),
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/100/comments":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer ts.Close()

	h := newHarness(t)
	draft := store.Draft{
		ID: "r-7-aaaaaaa-4", Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Status: store.DraftOpen,
		Findings: []finding.Finding{
			{ID: "f001", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 1, EndLine: 1, Title: "b1", Scenario: "s", Inline: true},
			{ID: "f002", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 2, EndLine: 2, Title: "b2", Scenario: "s", Inline: true},
		},
		PublishIntent: &store.PublishIntent{
			ID: intentID, StartedAt: time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC), Verdict: "changes-requested",
		},
	}
	if err := h.book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	pub := RunnerPublisher{
		Book:   h.book,
		GitHub: &gh.Client{BaseURL: ts.URL, Token: "tok", HTTP: ts.Client(), User: "Margo"},
		LoadForAutoPost: func() (store.Config, string, error) {
			diskUser := "Margo"
			if reads.Load() != 0 {
				diskUser = "other-account"
			}
			return store.Config{GitHub: store.GitHubConfig{User: "Margo"}, Watch: store.WatchConfig{AutoPost: true}}, diskUser, nil
		},
	}

	got := pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if got.Status != "failed" || !got.Reconcile || !strings.Contains(strings.Join(got.Warnings, " "), "reconcile") {
		t.Fatalf("failed partial finalization must preserve Reconcile status: %+v", got)
	}
	loaded, err := h.book.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent == nil {
		t.Fatalf("pending publish intent should remain on draft: %+v err=%v", loaded, err)
	}
}
