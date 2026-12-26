package watch

import (
	"encoding/json"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestForkOptInAndFollowUpRoundTrip(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"project"}
	cfg.Watch.AutoPost = true
	cfg.Watch.FollowUp = new(bool)
	facts := RepoFacts{Listed: true, Fork: true}
	if ResolveRepoScope(cfg, "project/fork", facts).InScope {
		t.Fatal("default included forks")
	}
	next := cfg
	next.Watch.IncludeForks = true
	if !store.AutoPostMayExpand(cfg, next) {
		t.Fatal("fork enrollment must require confirmation")
	}
	b, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	var saved store.Config
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.FollowUpEnabled() || !saved.Watch.IncludeForks {
		t.Fatalf("watch preferences lost %s", b)
	}
	if !ResolveRepoScope(saved, "project/fork", facts).InScope {
		t.Fatal("opted-in fork not watched")
	}
	if ResolveRepoScope(saved, "other/fork", facts).InScope {
		t.Fatal("unconfigured owner in scope")
	}
	if ResolveRepoScope(saved, "project/old", RepoFacts{Listed: true, Fork: true, Archived: true}).InScope {
		t.Fatal("archived fork in scope")
	}
	saved.Repos = []store.RepoConfig{{Name: "project/fork", WatchMode: store.RepoWatchExclude}}
	if ResolveRepoScope(saved, "project/fork", facts).InScope {
		t.Fatal("explicit exclusion ignored")
	}
}
