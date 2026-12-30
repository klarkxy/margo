package tray

import (
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func TestInlineScopeNewRepositoryAndOwners(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	a, tt := newWindow(t, f)
	a.jumpSettings("watch")
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.T("overview.repoName"))
	for _, part := range []string{"org", "/", "unlisted"} {
		tt.Type(part)
		syncFrame(a, tt)
		if !tt.Focused(a.T("overview.repoName")) || a.cfg.dirty() || f.called("save config") {
			t.Fatal("typing a repository name moved focus or changed the scope")
		}
	}
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if a.repos.name != "org/unlisted" {
		t.Fatalf("discarded manual target %q", a.repos.name)
	}
	click(t, tt, a.T("repo.follow"))
	click(t, tt, a.T("repo.always"))
	waitForApplied(t, a, tt)
	added := store.FindRepo(a.cfg.base, "org/unlisted")
	if added == nil || added.EffectiveWatchMode() != store.RepoWatchInclude || !strings.Contains(a.settingsSummary("watch"), a.Tf("overview.included", 1)) {
		t.Fatalf("manual include did not apply: %+v %s", added, a.cfg.saveErr)
	}
	click(t, tt, a.T("repo.forks"))
	waitForApplied(t, a, tt)
	if !a.cfg.base.Watch.IncludeForks || !strings.Contains(settingsDisclosure(t, tt, a.T("overview.watch")).Description, a.T("overview.forks")) {
		t.Fatal("fork setting did not update the shared scope")
	}
	// The token field follows its label. Use the end of the field after its existing tokens.
	row, ok := tt.Find(a.T("repo.owners"))
	if !ok {
		t.Fatal("missing owner editor")
	}
	p := row.Center()
	p.X += 475
	tt.ClickAt(p)
	tt.Type("new-owner")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	waitForApplied(t, a, tt)
	if !slices.Contains(a.cfg.base.Watch.Owners, "new-owner") || !strings.Contains(a.settingsSummary("watch"), "new-owner") {
		t.Fatalf("owner not applied: %v %s %q", a.cfg.work.Watch.Owners, a.cfg.saveErr, tt.Texts())
	}
	if a.page != string(PageSettings) || a.repos.selected != "" || f.called("refresh watch") {
		t.Fatal("scope edit navigated or rescanned")
	}
}

func TestInlineRepoModeLinkAndResetKeepSeparateSettings(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	f.config.Config.Watch.Limits.TokensPerDay = 910000
	repo := &f.config.Config.Repos[0]
	repo.SetWatchMode(store.RepoWatchInclude)
	name := repo.Name
	a := newTestApp(f)
	a.drain()
	a.jumpRepos(repoFilterAll)
	tt := openTester(t, a.View, 1180, 1060, ui.TesterOptions{})
	settleFrames(tt)
	click(t, tt, name)
	click(t, tt, a.T("repo.resources"))
	settleFrames(tt)
	if !tt.HasExactText(a.T("repo.noBudget")) {
		t.Fatal("missing independent repository budget hint")
	}
	input, ok := tt.AccessByRole(ui.RoleTextField, a.T("field.tokens"))
	if !ok || strings.Contains(input.Placeholder, "910000") {
		t.Fatalf("global budget incorrectly inherited: %+v", input)
	}
	click(t, tt, a.T("repo.reset"))
	waitForApplied(t, a, tt)
	saved := store.FindRepo(a.cfg.base, name)
	if saved == nil || saved.HasReviewOverrides() || saved.EffectiveWatchMode() != store.RepoWatchInclude || !saved.Watch || a.cfg.base.Watch.Limits.TokensPerDay != 910000 {
		t.Fatalf("reset did not preserve monitoring and global budget: %+v, %s", saved, a.cfg.saveErr)
	}
	if tt.HasExactText(a.T("repo.reset")) {
		t.Fatal("reset still offered with no review overrides")
	}
	click(t, tt, a.T("repo.always"))
	settleFrames(tt)
	if a.page != string(PageSettings) || a.repos.name != name || !settingsDisclosure(t, tt, a.T("overview.watch")).Expanded {
		t.Fatal("repository mode did not open its preselected scope editor")
	}
	click(t, tt, a.T("repo.always"))
	click(t, tt, a.T("repo.excluded"))
	waitForApplied(t, a, tt)
	saved = store.FindRepo(a.cfg.base, name)
	if saved == nil || saved.EffectiveWatchMode() != store.RepoWatchExclude || saved.Watch || a.repos.selected != name {
		t.Fatalf("settings exclusion failed: %+v %s", saved, a.cfg.saveErr)
	}
}

func TestInlineWatchModePreservesOverridesAndCancelsInvalidTargets(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	a, tt := newWindow(t, f)
	before := store.CloneRepoConfig(f.config.Config.Repos[0])
	a.jumpWatchSettings(strings.ToLower(before.Name))
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.T("repo.follow"))
	click(t, tt, a.T("repo.excluded"))
	waitForApplied(t, a, tt)
	before.SetWatchMode(store.RepoWatchExclude)
	got := store.FindRepo(a.cfg.base, before.Name)
	if got == nil || !store.EqualRepoConfig(before, *got) {
		t.Fatalf("scope change altered overrides: %+v %s", got, a.cfg.saveErr)
	}
	rev := a.cfg.revision
	click(t, tt, a.T("overview.repoName"))
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Type("invalid/name/extra")
	tt.Key(0, ui.KeyTab)
	syncFrame(a, tt)
	if !tt.HasExactText(a.T("repo.invalid")) || a.cfg.revision != rev || a.cfg.dirty() {
		t.Fatal("invalid repository was accepted")
	}
}

func TestInlinePublishDefaultPreservesOverrides(t *testing.T) {
	f := sampleClient()
	on := true
	f.config.Config.Repos[0].AutoPost = &on
	f.config.Config.Routes[0].AutoPost = &on
	a, tt := newWindow(t, f)
	a.jumpSettings("post")
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.T("field.auto"))
	waitForApplied(t, a, tt)
	base := a.cfg.base
	if base.Watch.AutoPost || base.Repos[0].AutoPost == nil || !*base.Repos[0].AutoPost || base.Routes[0].AutoPost == nil || !*base.Routes[0].AutoPost || a.settingsSummary("post") != a.T("overview.some") {
		t.Fatalf("default switch cleared an override or failed to apply: %s %q", a.cfg.saveErr, tt.Texts())
	}
	click(t, tt, a.T("set.stopAuto"))
	waitForApplied(t, a, tt)
	if a.cfg.base.AnyAutoPostEnabled() || a.cfg.work.AnyAutoPostEnabled() || a.settingsSummary("post") != a.T("trial.local") {
		t.Fatal("stop all did not clear explicit overrides")
	}
}

func TestInlineContinuousTypingAndRetryReset(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.MaxJobs = 2
	a, tt := newWindow(t, f)
	a.jumpSettings("schedule")
	syncFrame(a, tt)
	field := a.T("set.concurrent")
	focusSetting(t, tt, field)
	tt.Key(ui.Ctrl, ui.KeyA)
	for _, digit := range []string{"1", "2"} {
		tt.Type(digit)
		syncFrame(a, tt)
		summary := settingsDisclosure(t, tt, a.T("overview.when")).Description
		if !tt.Focused(field) || f.called("save config") || !strings.Contains(summary, a.Tf("overview.delay", "5m", a.cfg.work.Concurrency)) {
			t.Fatalf("editing changed focus, committed early, or showed stale summary %q", summary)
		}
	}
	tt.Key(0, ui.KeyTab)
	waitForApplied(t, a, tt)
	if a.cfg.base.Concurrency != 12 || a.cfg.base.Watch.MaxJobs != 2 {
		t.Fatal("wrong concurrency applied")
	}
	click(t, tt, a.T("set.search"))
	tt.Type(a.T("set.retries"))
	focusSetting(t, tt, a.T("set.retries"))
	rev := a.cfg.revision
	tt.Type("bad")
	if tt.TextInputState().Text != "" {
		t.Fatal("invalid retry input retained")
	}
	tt.Type("0")
	syncFrame(a, tt)
	if a.cfg.work.Watch.MaxRetries == nil || *a.cfg.work.Watch.MaxRetries != 0 || a.cfg.revision != rev || !tt.Focused(a.T("set.retries")) {
		t.Fatal("retry zero was lost, applied too early, or unfocused")
	}
	tt.Key(0, ui.KeyEnter)
	waitForApplied(t, a, tt)
	if a.cfg.base.Watch.MaxRetries == nil || *a.cfg.base.Watch.MaxRetries != 0 {
		t.Fatal("zero retries did not apply")
	}
	click(t, tt, a.T("common.reset"))
	waitForApplied(t, a, tt)
	if a.cfg.base.Watch.MaxRetries != nil || a.cfg.revision != rev+"+1+1" {
		t.Fatalf("retry reset did not apply exactly once: %s", a.cfg.revision)
	}
}

func TestInlineRuleOrderPeopleAndCancel(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	f.config.Config.Routes = append(f.config.Config.Routes, store.DefaultRoutes()...)
	a, tt := newWindow(t, f)
	a.jumpSettings("rules")
	syncFrame(a, tt)
	settleFrames(tt)
	click(t, tt, a.T("rule.down"))
	waitForApplied(t, a, tt)
	if a.cfg.base.Routes[0].Action != store.RouteActionReview {
		t.Fatal("rule reorder did not apply")
	}
	click(t, tt, a.T("common.edit"))
	focusSetting(t, tt, a.T("rule.name"))
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Type("discarded rule")
	click(t, tt, a.T("common.cancel"))
	if a.cfg.dirty() || a.cfg.base.Routes[0].Name == "discarded rule" {
		t.Fatal("cancel leaked a dialog edit")
	}
	click(t, tt, a.T("rule.addPerson"))
	focusSetting(t, tt, a.T("rule.author"))
	tt.Type("new-reviewer")
	click(t, tt, a.T("common.done"))
	waitForApplied(t, a, tt)
	if len(a.cfg.base.People) != 1 || a.cfg.base.People[0].Login != "new-reviewer" || a.page != string(PageSettings) || a.settingsSummary("rules") != a.Tf("overview.ruleCount", 2, 1) {
		t.Fatalf("person edit did not update summary: %s %q", a.cfg.saveErr, tt.Texts())
	}
}

func TestInlineKnownRepositorySelection(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	a := newTestApp(f)
	a.drain()
	a.jumpSettings("watch")
	tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
	settleFrames(tt)
	click(t, tt, a.T("overview.repoName"))
	tt.Type("arch")
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyEnter)
	settleFrames(tt)
	if a.repos.name != "example/archive" || a.cfg.dirty() || f.called("save config") {
		t.Fatalf("selection=%q, expected the known repository without writing", a.repos.name)
	}
	mode, ok := tt.AccessByRole(ui.RolePopUpButton, a.T("repo.mode"))
	if !ok || mode.Disabled || mode.Offscreen {
		t.Fatalf("selected mode not usable: %+v", mode)
	}
	tt.ClickAt(mode.Bounds.Center())
	settleFrames(tt)
	click(t, tt, a.T("repo.follow"))
	waitForApplied(t, a, tt)
	if row := store.FindRepo(a.cfg.base, "example/archive"); row != nil && row.EffectiveWatchMode() != "" {
		t.Fatalf("known repository still excluded: %+v", row)
	}
	if a.cfg.dirty() || !f.called("save config") {
		t.Fatal("transition to follow did not commit")
	}
}
