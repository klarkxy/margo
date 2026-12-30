package tray

import (
	"strings"
	"testing"
)

func TestSettingsSearchGitHubAccountsIncludesAccountList(t *testing.T) {
	a := NewApp(sampleClient())
	groups := a.sections()
	var ghGroup settingsSection
	for _, g := range groups {
		if g.id == "github" {
			ghGroup = g
			break
		}
	}
	matches := func(keys string) bool {
		for _, k := range strings.Fields(keys) {
			if strings.Contains(strings.ToLower(k), "github.accounts") {
				return true
			}
		}
		return false
	}
	got := ghGroup.matchingFields(matches)
	if len(got) != 2 {
		t.Fatalf("github.accounts matched %d fields, want 2 (accounts list + connect)", len(got))
	}
}
