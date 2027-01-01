package tray

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type blockingPreviewClient struct {
	*fakeClient
	release <-chan struct{}
}

func (c *blockingPreviewClient) PreviewWatch(ctx context.Context, cfg store.Config, rev string) (api.WatchPreview, error) {
	<-c.release
	return c.fakeClient.PreviewWatch(ctx, cfg, rev)
}

func TestLateRulePreviewIgnoredAfterLeavingPage(t *testing.T) {
	release := make(chan struct{})
	f := sampleClient()
	a, tt := newWindow(t, f)
	a.client = &blockingPreviewClient{fakeClient: f, release: release}
	a.jumpRules(rulesList)
	syncFrame(a, tt)
	settleFrames(tt)
	a.previewRules()
	a.navigate(PageUsage)
	settleFrames(tt)
	close(release)
	framesUntil(t, tt, func() bool { return !a.isBusy("rule.preview") })
	settleFrames(tt)
	if a.repos.rule.showPreview {
		t.Fatal("late rule preview opened after leaving rules page")
	}
}

func TestRulesPageAndLegacyLink(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	for _, section := range a.sections() {
		if section.id == "rules" {
			t.Fatal("duplicate rule editor in global settings")
		}
	}
	a.jumpSettings("rules")
	syncFrame(a, tt)
	settleFrames(tt)
	if Page(a.page) != PageRules || !tt.HasExactText(a.T("rule.add")) {
		t.Fatalf("legacy link did not open rule list: %q", tt.Texts())
	}
	click(t, tt, a.T("rule.preview"))
	framesUntil(t, tt, func() bool { return a.repos.rule.showPreview })
	click(t, tt, a.T("common.close"))
	click(t, tt, a.T("rule.test"))
	if !tt.HasExactText(a.T("rule.run")) || tt.HasExactText(a.T("rule.add")) {
		t.Fatal("trial is not separate from editing")
	}
}

func TestRuleTrialSourceOpensAuthor(t *testing.T) {
	f := sampleClient()
	f.config.Config.People = []store.PersonConfig{{Login: "alice", Model: "gateway/model"}}
	a, tt := newWindow(t, f)
	a.jumpRules(rulesTrial)
	e := &a.repos.rule
	e.ref, e.author = "acme/web-app", "alice"
	cfg := cloneConfig(a.cfg.work)
	e.resultConfig = &cfg
	e.result = []store.EffectiveSetting{{Key: "model", Value: "gateway/model", Source: "people[0] (alice)"}}
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, "@alice")
	settleFrames(tt)
	if a.rulesTab != rulesAuthors || !e.person || e.user.Login != "alice" || !tt.HasExactText(a.T("common.done")) {
		t.Fatalf("wrong editor: %q", tt.Texts())
	}
}

func TestPRSourceOpensMatchedRule(t *testing.T) {
	a, tt := newWindow(t, sampleGuidedClient())
	click(t, tt, a.T("common.more"))
	click(t, tt, a.T("trial.effective"))
	trial := waitTrial(t, a, tt)
	click(t, tt, a.T("trial.sources"))
	settleFrames(tt)
	st := settingOf(trial.effects[0].After, "review.decision")
	label, _ := a.sourceTarget(st, trial.key)
	click(t, tt, label)
	settleFrames(tt)
	if a.trial != nil || Page(a.page) != PageRules || !a.repos.rule.edit || a.repos.rule.index != 1 || !tt.HasExactText(a.T("rule.edit")) {
		t.Fatalf("did not open matching decision rule: %+v %q", st, tt.Texts())
	}
}

func TestRuleSourceDestinations(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	a.cfg.work.Owners = []store.OwnerConfig{{Name: "acme"}}
	for _, tc := range []struct{ key, source, want string }{
		{"timeout", "owners[0] (acme)", "acme"},
		{"review.auto_post", "owners[0].auto_post", "acme"},
		{"repo.watch_mode", "watch.owners", "acme"},
		{"timeout", "repos[0] (acme/web-app)", a.cfg.work.Repos[0].Name},
		{"model", "config", "defaultModel"},
		{"effort", "default", "review"},
		{"review.auto_post", "watch.auto_post", "post"},
		{"watch.job_timeout", "config", "advanced"},
		{"effort", "pools[\"daily\"]", "models"},
	} {
		label, visit := a.sourceTarget(store.EffectiveSetting{Key: tc.key, Source: tc.source}, "acme/web-app#1")
		if label == "" || visit == nil {
			t.Fatalf("missing link for %s", tc.source)
		}
		visit()
		if store.ValidRepoName(tc.want) || strings.EqualFold(tc.want, "acme") {
			if Page(a.page) != PageRepos || !strings.EqualFold(a.repos.selected, tc.want) {
				t.Fatalf("%s opened %q", tc.source, a.repos.selected)
			}
		} else if Page(a.page) != PageSettings || a.settings.jump != tc.want {
			t.Fatalf("%s opened %q", tc.source, a.settings.jump)
		}
	}
	for _, source := range []string{"people[-1]", "owners[20]", "author_unknown", "flag"} {
		if _, visit := a.sourceTarget(store.EffectiveSetting{Source: source}, ""); visit != nil {
			t.Fatalf("unexpected link for %q", source)
		}
	}
}

func TestRuleTrialDraftChangesHideSourceLinks(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	a.jumpRules(rulesTrial)
	e := &a.repos.rule
	e.ref, e.author = "acme/web-app", "reviewer"
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.T("rule.run"))
	framesUntil(t, tt, func() bool { return !a.isBusy("rule.test") && e.resultConfig != nil })
	settleFrames(tt)
	if !tt.HasExactText(a.T("field.model")) {
		t.Fatalf("no effective model: %q", tt.Texts())
	}
	a.cfg.work.Model = "gateway/new"
	syncFrame(a, tt)
	settleFrames(tt)
	if !tt.HasExactText(a.T("rule.changed")) || tt.HasExactText(a.T("field.model")) {
		t.Fatalf("stale result remained visible: %q", tt.Texts())
	}
}

func TestRuleTrialOwnerTimeout(t *testing.T) {
	f := sampleGuidedClient()
	f.config.Config.Repos[0].Timeout = ""
	f.config.Config.Owners = []store.OwnerConfig{{Name: "acme", Timeout: "17m"}}
	a, tt := newWindow(t, f)
	click(t, tt, a.T("common.more"))
	click(t, tt, a.T("trial.effective"))
	trial := waitTrial(t, a, tt)
	if trial.repoBase != "17m" {
		t.Fatalf("repository trial missed inherited timeout: %q", trial.repoBase)
	}
	click(t, tt, a.T("trial.repo"))
	waitTrial(t, a, tt)
	if trial.duration != "22m" {
		t.Fatalf("trial duration %q", trial.duration)
	}
}
