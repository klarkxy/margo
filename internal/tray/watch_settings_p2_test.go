package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestStoreRepoPrunesEmptySavedEntry(t *testing.T) {
	a := NewApp(sampleClient())
	a.cfg.loaded = true
	a.cfg.base = store.Config{
		Repos: []store.RepoConfig{{Name: "acme/unlisted", Model: "gateway/model"}},
	}
	a.cfg.work = cloneConfig(a.cfg.base)
	a.storeRepo(store.RepoConfig{Name: "acme/unlisted"})
	if len(a.cfg.work.Repos) != 0 {
		t.Fatalf("expected empty saved repo to be pruned, got %+v", a.cfg.work.Repos)
	}
}

func TestRepoConflictSyncsToRemainingValidRepo(t *testing.T) {
	f := sampleClient()
	f.config.Config.Repos = []store.RepoConfig{
		{Name: "acme/\u212a"},
		{Name: "acme/k", Watch: true, Model: "gateway/model"},
	}
	a, tt := newWindow(t, f)
	a.jumpWatchSettings("acme/\u212a")
	settleFrames(tt)
	if !tt.HasText(a.T("repo.duplicate")) {
		t.Fatalf("expected duplicate warning for acme/Kelvin")
	}
	click(t, tt, a.T("common.remove"))
	settleFrames(tt)
	if a.repos.name != "acme/k" {
		t.Fatalf("selection = %q, want acme/k", a.repos.name)
	}
	if tt.HasText(a.T("repo.duplicate")) {
		t.Fatalf("conflict view remained open for sole valid repo")
	}
	if len(a.cfg.work.Repos) != 1 || a.cfg.work.Repos[0].Name != "acme/k" {
		t.Fatalf("repos = %+v, want only acme/k", a.cfg.work.Repos)
	}
}
