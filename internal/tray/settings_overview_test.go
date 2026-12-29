package tray

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
)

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
