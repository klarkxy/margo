package watch

import (
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscovery_T06ConflictIsNotAWinnerOrRemoval(t *testing.T) {
	w := New(Options{})
	w.discovered["acme"] = []gh.Repo{{Name: "r"}, {Name: "good"}}
	w.discoveryAuthoritative["acme"] = true
	cfg := store.Config{Repos: []store.RepoConfig{{Name: " Acme/R ", Watch: true}, {Path: "a"}, {Name: "acme/r", WatchMode: "exclude"}, {Path: "b"}}}
	cfg.Watch.Owners = []string{"acme", "@invalid", "other,third"}
	for range 2 {
		d := ResolveRepoScope(cfg, " ACME/r ", RepoFacts{Listed: true})
		if d.InScope || d.ScopeReason != "config_conflict" || !slices.Equal(d.ConfigIndices, []int{0, 2}) || w.Scope(cfg, "acme/r").Watched {
			t.Fatalf("scope: %+v", d)
		}
		if got := w.WatchedRepoNames(cfg); !slices.Equal(got, []string{"acme/good"}) {
			t.Fatal(got)
		}
		if got := WatchedOwners(cfg); !slices.Equal(got, []string{"acme"}) {
			t.Fatal(got)
		}
		if store.FindRepo(cfg, "acme/r") != nil || len(store.RepoIndices(cfg, "")) != 0 {
			t.Fatal("ambiguous repo lookup")
		}
		vanished, unwatched := w.ClassifyOpenRepos(cfg, nil, map[string]bool{"acme/r": true})
		if len(vanished)+len(unwatched) != 0 {
			t.Fatal("conflict treated as removal")
		}
		cfg.Repos[0], cfg.Repos[2] = cfg.Repos[2], cfg.Repos[0]
	}
}

func TestDiscovery_T08ScopeAndRoundTrip(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	for _, owner := range []bool{true, false} {
		for _, r := range []store.RepoConfig{{WatchMode: "include"}, {WatchMode: "exclude"}, {WatchMode: "inherit"}, {Watch: true}, {Watch: false}} {
			r.Name = " Acme/R "
			r.Path = "/path"
			r.Effort = "high"
			cfg := store.Config{Repos: []store.RepoConfig{r}}
			if owner {
				cfg.Watch.Owners = []string{"ACME"}
			}
			if err := store.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			cfg, err := store.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			w := New(Options{})
			if w.Scope(cfg, "acme/r").Watched != (r.Watch || r.WatchMode == "include") {
				t.Fatalf("pending: %+v", r)
			}
			w.discovered["acme"] = []gh.Repo{{Name: "r"}}
			want := r.Watch || r.WatchMode == "include" || owner && r.WatchMode != "exclude"
			targets := w.EffectiveWatchRepos(cfg)
			if w.Scope(cfg, "ACME/R").Watched != want || (len(targets) == 1) != want || len(targets) > 1 {
				t.Fatalf("owner=%v %+v: %+v", owner, r, targets)
			}
			if want && (targets[0].Path != "/path" || targets[0].Effort != "high" || targets[0].Name != "Acme/R") {
				t.Fatal(targets)
			}
		}
	}
}

func TestDiscovery_T08ScopeReasons(t *testing.T) {
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"a"}}}
	for _, tc := range []struct {
		facts  RepoFacts
		reason string
		in     bool
	}{
		{RepoFacts{Listed: true, Fork: true, Disabled: true, Archived: true}, "disabled", false},
		{RepoFacts{Listed: true, Fork: true, Archived: true}, "archived", false},
		{RepoFacts{Listed: true, Fork: true}, "fork", false},
		{RepoFacts{Listed: true}, "owner", true},
		{RepoFacts{Blocked: true, PreviouslyInScope: true}, "retained_blocked", true},
		{RepoFacts{Blocked: true, Invitation: true}, "invitation_only", false},
		{RepoFacts{Blocked: true, PreviouslyInScope: true, Invitation: true}, "invitation_only", false},
		{RepoFacts{Blocked: true, PreviouslyInScope: true, RenamedTo: "a/b", History: true}, "not_listed", false},
		{RepoFacts{Blocked: true, PreviouslyInScope: true, ExcludedFromOwnerWatch: true, History: true}, "not_listed", false},
		{RepoFacts{}, "pending_discovery", false},
	} {
		got := ResolveRepoScope(cfg, "a/r", tc.facts)
		if got.InScope != tc.in || got.ScopeReason != tc.reason {
			t.Fatalf("got %+v, want %+v", got, tc)
		}
	}
}
