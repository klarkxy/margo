package tray

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestWatchSummaryIgnoresInvalidUnicodeRepoName(t *testing.T) {
	a := NewApp(sampleClient())
	a.cfg.loaded = true
	a.cfg.work = store.Config{
		Repos: []store.RepoConfig{
			{Name: "acme/\u212ait", WatchMode: store.RepoWatchExclude},
		},
	}
	got := a.settingsSummary("watch")
	if strings.Contains(got, a.Tf("overview.excluded", 1)) {
		t.Fatalf("invalid Unicode repo counted as excluded: %q", got)
	}
	if got != a.T("overview.noWatch") {
		t.Fatalf("watch summary = %q, want %q", got, a.T("overview.noWatch"))
	}
}
