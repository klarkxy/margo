package tray

import (
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestRepoWatchTarget(t *testing.T) {
	for raw, want := range map[string]string{" Acme ": "Acme", "https://github.com/acme/": "acme", "https://GitHub.com/Acme/web/": "Acme/web", "acme/web": "acme/web", "https://github.com/acme/web/issues": "", "https://github.com.example/acme/web": "", "acme//web": "", "invalid owner": "", "acme/..": "", "https://github.com/ acme/web": ""} {
		if got := watchTarget(raw); got != want {
			t.Errorf("%q => %q, want %q", raw, got, want)
		}
	}
}

func TestRepoOwnerReviewRoundTrip(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	on, off := true, false
	a.cfg.work.Owners = []store.OwnerConfig{{Name: "Acme", IncludeForks: &on}}
	a.cfg.work.Watch.AutoPost = true
	a.cfg.work.Language = "ja"
	a.cfg.work.GeneratedGlobs = []string{"global/**"}
	r := store.RepoConfig{Name: "Acme", Model: "gateway/model", Effort: "medium", Intensity: "heavy", Plan: "groups", Timeout: "5m", IdleTimeout: "45s", MaxLines: 700, InlineMinSeverity: "info", TokensPerDay: 1234, GeneratedGlobs: []string{"owner/**"}, AutoPost: &off, AutoReview: &on}
	a.storeReview(r)
	if got := a.currentReview("acme"); !store.EqualRepoConfig(got, r) {
		t.Fatalf("owner review lost fields: %+v", got)
	}
	d := a.reviewDefaults("ACME/web")
	if d.model != r.Model || d.effort != r.Effort || d.intensity != r.Intensity || d.plan != r.Plan || d.language != "ja" || d.lines != "700" || d.severity != "info" || d.timeout != "5m" || d.idle != "45s" || d.globs != "global/**, owner/**" || d.ownerBudget != 1234 || d.post != a.T("common.off") || d.review != a.T("common.on") || !strings.Contains(d.source, "Acme") {
		t.Fatalf("defaults: %+v", d)
	}
	if a.reviewDefaults("Acme").ownerBudget != 0 || a.reviewDefaults("other/web").model == r.Model {
		t.Fatal("owner leaked into an unrelated scope")
	}
	draft := a.currentReview("acme")
	draft.GeneratedGlobs[0] = "changed"
	*draft.AutoPost = true
	if !store.EqualRepoConfig(a.currentReview("acme"), r) {
		t.Fatal("draft mutated saved owner")
	}
	a.storeReview(store.RepoConfig{Name: "Acme"})
	if o := store.FindOwner(a.cfg.work, "acme"); o == nil || o.HasReviewOverrides() || o.IncludeForks == nil || !*o.IncludeForks {
		t.Fatalf("reset damaged discovery: %+v", o)
	}
	a.updateOwner("acme", func(o *store.OwnerConfig) { o.IncludeForks = nil })
	if len(a.cfg.work.Owners) != 0 {
		t.Fatal("empty owner retained")
	}
}

func TestRepoOwnerSelectionAndReset(t *testing.T) {
	f := sampleClient()
	off := false
	f.config.Config.Watch.AutoPost = false
	f.config.Config.Watch.Owners = []string{"acme", "pending"}
	f.config.Config.Owners = []store.OwnerConfig{{Name: "Acme", IncludeForks: &off, AutoReview: &off, TokensPerDay: 5000}}
	a := newTestApp(f)
	a.drain()
	a.jumpWatchSettings("")
	tt := openTester(t, a.View, 1180, 960, ui.TesterOptions{})
	settleFrames(tt)
	if !tt.HasExactText("pending") {
		t.Fatalf("empty owner not visible: %q", tt.Texts())
	}
	click(t, tt, a.Tf("repo.toggle", "acme"))
	if tt.HasExactText("Acme/Web-App") || a.repos.selected != "" {
		t.Fatalf("collapse selected an object or left children visible: %q", tt.Texts())
	}
	click(t, tt, a.Tf("repo.toggle", "acme"))
	click(t, tt, "Acme/Web-App")
	click(t, tt, a.T("repo.resources"))
	if !tt.HasExactText(a.Tf("common.inherit", a.T("common.off"))) || !tt.HasText(a.Tf("repo.sharedLimit", 5000)) {
		t.Fatalf("missing owner values: %q", tt.Texts())
	}
	click(t, tt, a.T("repo.resources"))
	click(t, tt, "acme")
	if a.repos.selected != "acme" || !tt.HasExactText(a.T("repo.discoverOwner")) || a.cfg.dirty() {
		t.Fatalf("selection=%q, UI=%q", a.repos.selected, tt.Texts())
	}
	click(t, tt, a.T("repo.reset"))
	waitForApplied(t, a, tt)
	o := store.FindOwner(a.cfg.base, "Acme")
	if o == nil || o.HasReviewOverrides() || o.IncludeForks == nil || *o.IncludeForks || !a.cfg.base.Watch.HasOwner("acme") {
		t.Fatalf("reset owner: %+v", o)
	}
	click(t, tt, a.T("repo.discoverOwner"))
	waitForApplied(t, a, tt)
	if slices.Contains(a.cfg.base.Watch.Owners, "acme") || store.FindOwner(a.cfg.base, "acme") == nil || store.FindRepo(a.cfg.base, "acme/web-app") == nil {
		t.Fatal("disabling discovery damaged stored scopes")
	}
}
