package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func boolPtr(v bool) *bool { return &v }

func TestEngineRepoAutoPostOverrideEnablesWhenGlobalFalse(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = false
	h.cfg.Watch.Debounce = "1ms"
	noChecks := false
	h.cfg.Watch.WaitForChecks = &noChecks
	h.cfg.Repos = []store.RepoConfig{
		{Name: "o/on", AutoPost: boolPtr(true)},
		{Name: "o/inherit"},
	}
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/on", Owner: "o", RepoName: "on", Pulls: []gh.Pull{openPull(1, "me", "h1"), openPull(2, "me", "h2")}},
				{Repo: "o/inherit", Owner: "o", RepoName: "inherit", Pulls: []gh.Pull{openPull(3, "me", "h3")}},
			},
		},
	}
	h.cfg.Concurrency = 1
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	posted := map[string]bool{}
	var onCompleteDraftID string
	for range 3 {
		a := h.awaitStarted()
		d := draftFor(a.PR.Owner, a.PR.Repo, a.PR.Number, a.Head)
		if a.PR.Repo == "on" && a.PR.Number == 2 {
			d.IncompleteDirections = []string{"1. security"}
		}
		v := h.finishAndWait(a.ID, ExecResult{Model: "m", Draft: d})
		if a.PR.Repo == "on" && a.PR.Number == 1 {
			onCompleteDraftID = v.DraftID
		}
		if a.PR.Repo == "on" && a.PR.Number == 2 {
			if v.Publish == nil || v.Publish.Status != "skipped" || len(v.Publish.Warnings) == 0 {
				t.Fatalf("incomplete draft on repo auto_post=true: publish = %+v, want skipped with warning", v.Publish)
			}
		}
	}

	select {
	case id := <-h.publisher.posts:
		posted[id] = true
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for auto-post on repo with auto_post=true")
	}
	if !posted[onCompleteDraftID] {
		t.Fatalf("posted drafts = %v, want %s", posted, onCompleteDraftID)
	}
	h.barrier()
	select {
	case extra := <-h.publisher.posts:
		t.Fatalf("unexpected extra auto-post: %s", extra)
	default:
	}
}

func TestEngineRepoAutoPostOverrideSuppressesWhenGlobalTrue(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.AutoPost = true
	h.cfg.Watch.Debounce = "1ms"
	noChecks := false
	h.cfg.Watch.WaitForChecks = &noChecks
	h.cfg.Repos = []store.RepoConfig{
		{Name: "o/off", AutoPost: boolPtr(false)},
		{Name: "o/inherit"},
	}
	h.watcher.results = []watch.Result{
		{
			Me:      "me",
			Outcome: &watch.PollOutcome{},
			Repos: []watch.RepoPulls{
				{Repo: "o/off", Owner: "o", RepoName: "off", Pulls: []gh.Pull{openPull(1, "me", "h1")}},
				{Repo: "o/inherit", Owner: "o", RepoName: "inherit", Pulls: []gh.Pull{openPull(2, "me", "h2")}},
			},
		},
	}
	h.cfg.Concurrency = 1
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)

	var inheritDraftID string
	for range 2 {
		a := h.awaitStarted()
		d := draftFor(a.PR.Owner, a.PR.Repo, a.PR.Number, a.Head)
		v := h.finishAndWait(a.ID, ExecResult{Model: "m", Draft: d})
		if a.PR.Repo == "inherit" {
			inheritDraftID = v.DraftID
		}
	}

	select {
	case id := <-h.publisher.posts:
		if id != inheritDraftID {
			t.Fatalf("posted draft = %q, want inherit draft %q", id, inheritDraftID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for auto-post on repo inheriting global true")
	}
	h.barrier()
	select {
	case extra := <-h.publisher.posts:
		t.Fatalf("repo with auto_post=false should not auto-post, got %s", extra)
	default:
	}
}

func TestRunnerPublisherAutoPostEnforcesPerRepoOverride(t *testing.T) {
	h := newHarness(t)
	ghCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ghCalled = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	ghClient := &gh.Client{User: "me", Token: "tok", BaseURL: srv.URL, HTTP: srv.Client()}

	completeOff := draftFor("o", "off", 1, "h1")
	if err := h.book.SaveDraft(completeOff); err != nil {
		t.Fatal(err)
	}
	offID := completeOff.ID
	incompleteOn := draftFor("o", "on", 2, "h2")
	incompleteOn.IncompleteDirections = []string{"1. correctness"}
	if err := h.book.SaveDraft(incompleteOn); err != nil {
		t.Fatal(err)
	}
	onIncompleteID := incompleteOn.ID

	// 1. Global true + repo auto_post=false -> skipped before GitHub call.
	cfgGlobalOnRepoOff := store.DefaultConfig()
	cfgGlobalOnRepoOff.GitHub.User = "me"
	cfgGlobalOnRepoOff.Watch.AutoPost = true
	cfgGlobalOnRepoOff.Repos = []store.RepoConfig{{Name: "o/off", AutoPost: boolPtr(false)}}
	pub := RunnerPublisher{
		GitHub:      ghClient,
		Book:        h.book,
		LoadForPost: func() (store.Config, error) { return cfgGlobalOnRepoOff, nil },
	}
	if res := pub.AutoPost(context.Background(), offID, nil); res.Status != "skipped" {
		t.Fatalf("global=true repo=false AutoPost = %+v, want skipped", res)
	}
	if ghCalled {
		t.Fatal("GitHub API should not be called when repo auto_post=false")
	}

	// 2. Global false + repo auto_post=true + incomplete draft -> passes repo gate and hits incomplete guard.
	cfgGlobalOffRepoOn := store.DefaultConfig()
	cfgGlobalOffRepoOn.GitHub.User = "me"
	cfgGlobalOffRepoOn.Watch.AutoPost = false
	cfgGlobalOffRepoOn.Repos = []store.RepoConfig{{Name: "o/on", AutoPost: boolPtr(true)}}
	pub.LoadForPost = func() (store.Config, error) { return cfgGlobalOffRepoOn, nil }
	res := pub.AutoPost(context.Background(), onIncompleteID, nil)
	if res.Status != "skipped" || len(res.Warnings) == 0 {
		t.Fatalf("global=false repo=true incomplete AutoPost = %+v, want skipped with incomplete warning", res)
	}
	// Same config against o/off (inherits global false) -> skipped silently without warning.
	if res := pub.AutoPost(context.Background(), offID, nil); res.Status != "skipped" || len(res.Warnings) != 0 {
		t.Fatalf("global=false repo=inherit AutoPost = %+v, want silent skipped", res)
	}

	// 3. No Book + global false + repo auto_post=true -> skipped defensively.
	pubNoBook := RunnerPublisher{
		GitHub:      ghClient,
		Book:        nil,
		LoadForPost: func() (store.Config, error) { return cfgGlobalOffRepoOn, nil },
	}
	if res := pubNoBook.AutoPost(context.Background(), onIncompleteID, nil); res.Status != "skipped" {
		t.Fatalf("nil Book global=false AutoPost = %+v, want skipped", res)
	}
	if ghCalled {
		t.Fatal("GitHub API should never have been called")
	}
}

func TestWatchPreviewRepoAutoPost(t *testing.T) {
	t.Run("enabling repo auto_post when global false requires confirmation", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.AutoPost = false
		cfg.Watch.Owners = []string{"o"}
		snap := Snapshot{
			config: cfg,
			Watch: WatchInventory{
				ConfigRevision: "v",
				Repos:          []WatchRepo{{Name: "o/r", InScope: true}},
			},
		}
		next := cfg
		next.Repos = []store.RepoConfig{{Name: "o/r", AutoPost: boolPtr(true)}}
		p, err := snap.PreviewWatch(next, "v")
		if err != nil {
			t.Fatal(err)
		}
		if !p.RequiresConfirmation || !slices.Contains(p.PolicyChanges, "repos.auto_post") {
			t.Fatalf("preview = %+v, want RequiresConfirmation=true and repos.auto_post in PolicyChanges", p)
		}
	})

	t.Run("disabling repo auto_post when global true does not require confirmation", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.AutoPost = true
		cfg.Watch.Owners = []string{"o"}
		snap := Snapshot{
			config: cfg,
			Watch: WatchInventory{
				ConfigRevision: "v",
				Repos:          []WatchRepo{{Name: "o/r", InScope: true}},
			},
		}
		next := cfg
		next.Repos = []store.RepoConfig{{Name: "o/r", AutoPost: boolPtr(false)}}
		p, err := snap.PreviewWatch(next, "v")
		if err != nil {
			t.Fatal(err)
		}
		if p.RequiresConfirmation || !slices.Contains(p.PolicyChanges, "repos.auto_post") {
			t.Fatalf("preview = %+v, want RequiresConfirmation=false and repos.auto_post in PolicyChanges", p)
		}
	})

	t.Run("removing repo auto_post=false while global true requires confirmation", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.AutoPost = true
		cfg.Watch.Owners = []string{"o"}
		cfg.Repos = []store.RepoConfig{{Name: "o/r", AutoPost: boolPtr(false)}}
		snap := Snapshot{
			config: cfg,
			Watch: WatchInventory{
				ConfigRevision: "v",
				Repos:          []WatchRepo{{Name: "o/r", InScope: true}},
			},
		}
		next := cfg
		next.Repos = []store.RepoConfig{{Name: "o/r"}}
		p, err := snap.PreviewWatch(next, "v")
		if err != nil {
			t.Fatal(err)
		}
		if !p.RequiresConfirmation || !slices.Contains(p.PolicyChanges, "repos.auto_post") {
			t.Fatalf("preview = %+v, want RequiresConfirmation=true and repos.auto_post in PolicyChanges", p)
		}
	})

	t.Run("expanding watch criteria while repo auto_post=true requires confirmation", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.AutoPost = false
		cfg.Watch.Who = "mine"
		cfg.Repos = []store.RepoConfig{
			{Name: "o/on", Watch: true, WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)},
			{Name: "o/excluded", WatchMode: store.RepoWatchExclude, AutoPost: boolPtr(true)},
		}
		snap := Snapshot{
			config: cfg,
			Watch: WatchInventory{
				ConfigRevision: "v",
				Repos: []WatchRepo{
					{Name: "o/on", InScope: true},
					{Name: "o/excluded", InScope: false},
				},
			},
		}

		for _, tc := range []struct {
			name   string
			mutate func(*store.Config)
			want   bool
		}{
			{"expand who", func(c *store.Config) { c.Watch.Who = "all" }, true},
			{"add author role", func(c *store.Config) { c.Watch.Authors = []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR"} }, true},
			{"change github user", func(c *store.Config) { c.GitHub.User = "other-bot" }, true},
			{"un-exclude repo with auto_post=true", func(c *store.Config) {
				c.Repos = store.CloneRepos(c.Repos)
				c.Repos[1].SetWatchMode(store.RepoWatchInclude)
			}, true},
			{"opt out another repo", func(c *store.Config) {
				c.Repos = append(store.CloneRepos(c.Repos), store.RepoConfig{Name: "o/off", AutoPost: boolPtr(false)})
			}, false},
			{"model-only override does not report repos.auto_post", func(c *store.Config) {
				c.Repos = append(store.CloneRepos(c.Repos), store.RepoConfig{Name: "o/other", Model: "m"})
			}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				next := cfg
				tc.mutate(&next)
				p, err := snap.PreviewWatch(next, "v")
				if err != nil {
					t.Fatal(err)
				}
				if p.RequiresConfirmation != tc.want {
					t.Fatalf("preview.RequiresConfirmation = %v, want %v (preview=%+v)", p.RequiresConfirmation, tc.want, p)
				}
				if tc.name == "model-only override does not report repos.auto_post" && slices.Contains(p.PolicyChanges, "repos.auto_post") {
					t.Fatalf("unexpected repos.auto_post in PolicyChanges: %v", p.PolicyChanges)
				}
			})
		}
	})

	t.Run("adding owner of inherit auto_post repo requires confirmation before discovery", func(t *testing.T) {
		cfg := store.DefaultConfig()
		cfg.Watch.AutoPost = false
		cfg.Repos = []store.RepoConfig{{
			Name:      "new-org/service",
			WatchMode: store.RepoWatchInherit,
			AutoPost:  boolPtr(true),
		}}
		snap := Snapshot{
			config: cfg,
			Watch:  WatchInventory{ConfigRevision: "v"},
		}
		next := cfg
		next.Watch.Owners = []string{"new-org"}
		p, err := snap.PreviewWatch(next, "v")
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Added) != 0 {
			t.Fatalf("pending discovery must not list the repo as added: %+v", p)
		}
		if !p.RequiresConfirmation || !slices.Contains(p.PolicyChanges, "watch.owners") {
			t.Fatalf("preview = %+v, want RequiresConfirmation for the new owner", p)
		}

		unrelated := cfg
		unrelated.Watch.Owners = []string{"other-org"}
		p, err = snap.PreviewWatch(unrelated, "v")
		if err != nil {
			t.Fatal(err)
		}
		if p.RequiresConfirmation {
			t.Fatalf("unrelated owner should not require confirmation: %+v", p)
		}
	})
}
