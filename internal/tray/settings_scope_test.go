package tray

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestGlobalOverridesNavigateWithoutWriting(t *testing.T) {
	f := sampleClient()
	cfg := &f.config.Config
	cfg.Owners = []store.OwnerConfig{{Name: "Acme", AutoPost: new(false)}}
	cfg.Routes = nil
	cfg.Repos = nil
	a, tt := newWindow(t, f)
	a.jumpSettings("post")
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.Tf("scope.exceptions", 1))
	click(t, tt, "Acme")
	settleFrames(tt)
	if a.page != string(PageRepos) || a.repos.selected != "Acme" || a.cfg.dirty() || f.called("save config") {
		t.Fatalf("override opened %q on %s", a.repos.selected, a.page)
	}
}

func TestReviewDefaultPickerPreservesExplicitRules(t *testing.T) {
	f := sampleClient()
	cfg := &f.config.Config
	cfg.Watch.AutoPost = false
	cfg.Routes = []store.RouteConfig{{Name: "skip bots", Authors: []string{"@bot"}, Action: store.RouteActionSkip}}
	cfg.Owners = []store.OwnerConfig{{Name: "Acme", AutoReview: new(false)}}
	a, tt := newWindow(t, f)
	a.jumpRules(rulesList)
	syncFrame(a, tt)
	settleFrames(tt)
	drop, ok := tt.AccessByRole(ui.RolePopUpButton, a.T("rule.defaults"))
	if !ok {
		t.Fatal("missing review default picker")
	}
	tt.ClickAt(drop.Bounds.Center())
	settleFrames(tt)
	click(t, tt, a.T("overview.all"))
	waitForApplied(t, a, tt)
	got := a.cfg.base
	if len(got.Routes) != 2 || got.Routes[0].Name != "skip bots" || !store.IsReviewDefault(got.Routes[1]) {
		t.Fatalf("unexpected rules %+v", got.Routes)
	}
	for _, tc := range []struct{ repo, author, want string }{
		{"other/app", "alice", store.RouteActionReview},
		{"acme/app", "alice", store.RouteActionSkip},
		{"other/app", "bot", store.RouteActionSkip},
	} {
		d := store.EvaluateReviewRulesFor(got, store.RouteContext{RepoName: tc.repo, Author: tc.author})
		if d.Action != tc.want {
			t.Errorf("%+v got %+v", tc, d)
		}
	}
}

func TestLegacyBareRepoDoesNotEditOwner(t *testing.T) {
	a := &App{}
	a.cfg.work.Owners = []store.OwnerConfig{{Name: "acme", Model: "owner"}}
	a.cfg.work.Repos = []store.RepoConfig{{Name: "acme", Model: "invalid"}}
	if a.isOwnerTarget("acme") || a.currentReview("acme").Model != "invalid" {
		t.Fatal("legacy repository opened as owner")
	}
	a.storeReview(store.RepoConfig{Name: "acme", Model: "changed"})
	if a.cfg.work.Owners[0].Model != "owner" {
		t.Fatal("edited unrelated owner")
	}
}

func TestReviewDefaultsShowSharedFields(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	for _, o := range []store.OwnerConfig{{Name: "acme", TokensPerDay: 100}, {Name: "acme", GeneratedGlobs: []string{"generated/**"}}} {
		a.cfg.work.Owners = []store.OwnerConfig{o}
		if a.reviewDefaults("acme/app").source == "" {
			t.Fatalf("missing owner source for %+v", o)
		}
	}
}
