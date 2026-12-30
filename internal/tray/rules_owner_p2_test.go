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

func TestSettingsSearchRulesMatchesPeopleEditor(t *testing.T) {
	a := NewApp(sampleClient())
	groups := a.sections()
	var rulesGroup settingsSection
	for _, g := range groups {
		if g.id == "rules" {
			rulesGroup = g
			break
		}
	}
	query := strings.ToLower(a.T("repo.rules"))
	matches := func(keys string) bool {
		for _, k := range strings.Fields(keys) {
			if strings.Contains(strings.ToLower(k), query) || strings.Contains(strings.ToLower(a.T(k)), query) {
				return true
			}
		}
		return false
	}
	got := rulesGroup.matchingFields(matches)
	if len(got) != 2 {
		t.Fatalf("repo.rules search matched %d fields, want 2 (rules + people)", len(got))
	}
}

func TestLateRulePreviewIgnoredAfterLeavingPage(t *testing.T) {
	release := make(chan struct{})
	f := sampleClient()
	a, tt := newWindow(t, f)
	a.client = &blockingPreviewClient{fakeClient: f, release: release}
	a.jumpRepos(repoFilterAll)
	a.repos.tab = 1
	settleFrames(tt)
	a.previewRules()
	a.navigate(PageUsage)
	settleFrames(tt)
	close(release)
	framesUntil(t, tt, func() bool { return !a.isBusy("rule.preview") })
	settleFrames(tt)
	if a.repos.rule.showPreview {
		t.Fatal("late rule preview opened after leaving repositories page")
	}
}
