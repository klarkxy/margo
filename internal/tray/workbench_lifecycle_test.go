package tray

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestModelPoolAndProviderActions(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(f)
	a.jumpSettings("models")
	tt.Frame()
	tt.Frame()
	if !poolReferenced(a.cfg.work, "daily") {
		t.Fatal("default pool could be removed")
	}
	click(t, tt, a.T("model.fetch"))
	framesUntil(t, tt, func() bool { return !a.isBusy("provider.discover") })
	if !slices.Contains(a.modelOptions(false), "deepseek/deepseek-reasoner") {
		t.Fatal("missing fetched model")
	}
	click(t, tt, a.T("model.newPool"))
	if !a.models.poolOpen {
		t.Fatal("no pool dialog")
	}
	a.models.name = "rotation"
	a.models.member = "deepseek/deepseek-reasoner"
	tt.Frame()
	click(t, tt, a.T("common.add"))
	click(t, tt, a.T("common.done"))
	if !slices.Equal(a.cfg.work.Pools["rotation"].Models, []string{"deepseek/deepseek-reasoner"}) {
		t.Fatal("pool not added", a.cfg.work.Pools)
	}
	if a.cfg.base.Pools["rotation"].Models != nil {
		t.Fatal("edit changed base")
	}
	click(t, tt, a.T("common.discard"))
	a.jumpSettings("models")
	tt.Frame()
	click(t, tt, a.T("model.test"))
	a.models.provider.model = "deepseek-chat"
	tt.Frame()
	click(t, tt, a.T("model.run"))
	framesUntil(t, tt, func() bool { return !a.isBusy("provider.probe") })
	if !f.called("probe deepseek deepseek-chat") {
		t.Fatal("wrong probe target")
	}
	click(t, tt, a.T("common.close"))
	click(t, tt, a.T("model.key"))
	a.models.provider.secret = "sample-sensitive-text"
	tt.Frame()
	if strings.Contains(strings.Join(tt.Texts(), " "), a.models.provider.secret) {
		t.Fatal("unmasked key")
	}
	click(t, tt, a.T("common.cancel"))
	if a.models.provider.secret != "" || f.called("set key deepseek") {
		t.Fatal("key was retained or stored")
	}
	if got := modelRef("gateway", "org/model/group"); got != "gateway/org/model/group" {
		t.Fatalf("lost model qualifier: %q", got)
	}
}

func TestDraftExclusionsSurviveNavigation(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(f)
	draft := EventDraftReady{Repo: "klarkxy/dorothy", Number: 7}
	a.OpenNotification(draft)
	framesUntil(t, tt, func() bool { return tt.HasText(a.T("severity.critical") + "   1") })
	click(t, tt, a.T("severity.critical")+"   1")
	tt.Advance(time.Second)
	click(t, tt, a.T("pr.include"))
	if !slices.Equal(a.prs.detail.drops(), []string{"c1"}) {
		t.Fatal("exclusion did not stick")
	}
	a.OpenNotification(EventReviewError{Repo: "fei-craft/ds-bot", Number: 4616})
	tt.Frame()
	a.OpenNotification(draft)
	framesUntil(t, tt, func() bool { return a.prs.detail.draft.ID == "draft-dorothy-7" })
	if !slices.Equal(a.prs.detail.drops(), []string{"c1"}) {
		t.Fatal("selection lost after returning")
	}
}

func TestTypedSettingsAndDeferredSave(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(f)
	a.jumpSettings("schedule")
	tt.Frame()
	tt.Frame()
	a.settings.search = a.T("set.retries")
	tt.Frame()
	if !tt.HasText(a.T("set.retries")) {
		t.Fatal("missing retry field")
	}
	// The first matching text is the field label. Focus its editor to the right.
	r, ok := tt.Find(a.T("set.retries"))
	if !ok {
		t.Fatal("missing field")
	}
	tt.ClickAt(r.X+220, r.Y+r.H/2)
	tt.Type("0")
	tt.Frame()
	if a.cfg.work.Watch.MaxRetries == nil || *a.cfg.work.Watch.MaxRetries != 0 || !a.cfg.dirty() {
		t.Fatalf("explicit zero not retained %q", tt.Texts())
	}
	if f.called("save config") {
		t.Fatal("typing saved configuration")
	}
	click(t, tt, a.T("common.save"))
	framesUntil(t, tt, func() bool { return !a.isBusy("config.save") })
	if !f.called("save config") || a.cfg.dirty() {
		t.Fatalf("save did not persist: %s", a.cfg.saveErr)
	}
}

func TestConfigDelayedReadsAndFailedStop(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	first := a.snap
	f.saveErr = errors.New("write denied")
	a.disablePosting()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if !a.cfg.base.AnyAutoPostEnabled() || !a.cfg.work.AnyAutoPostEnabled() || a.cfg.saveErr == "" {
		t.Fatal("failed stop displayed as successful")
	}
	f.saveErr = nil
	a.disablePosting()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	a.publish(first)
	a.drain()
	if a.cfg.work.AnyAutoPostEnabled() || a.snap.Config.Config.AnyAutoPostEnabled() {
		t.Fatal("old read reversed stop")
	}
}

func TestApprovalInvalidatedByScopeChange(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	f.preview = api.WatchPreview{InventoryVersion: "one", Login: "margorita", RequiresConfirmation: true}
	a := newTestApp(f)
	a.drain()
	a.cfg.work.Watch.AutoPost = true
	a.saveConfig()
	settle(t, a, func() bool { return a.cfg.confirm != nil })
	f.preview.InventoryVersion = "two"
	a.commitConfig(*a.cfg.confirm, false)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if f.called("save config") || !a.cfg.dirty() || a.cfg.saveErr == "" {
		t.Fatal("posted after scope changed")
	}
}

func TestScopeProjectionAndRemovingLastLocalOverride(t *testing.T) {
	f := sampleClient()
	f.inventory.Repos = append(f.inventory.Repos, engine.WatchRepo{Name: "klarkxy/fork", Sources: []string{"owner"}, Flags: []string{"fork"}})
	a := newTestApp(f)
	a.drain()
	_, before := a.repoRows()
	a.cfg.work.Watch.IncludeForks = true
	_, after := a.repoRows()
	if before[repoFilterWatched]+1 != after[repoFilterWatched] {
		t.Fatalf("scope did not update %v -> %v", before, after)
	}
	a.cfg.work.Watch.IncludeForks = false
	row := store.RepoConfig{Name: "klarkxy/doro", MaxLines: 42}
	a.storeRepo(row)
	if store.FindRepo(a.cfg.work, row.Name) == nil {
		t.Fatal("no override")
	}
	row.MaxLines = 0
	a.storeRepo(row)
	if a.cfg.dirty() {
		t.Fatal("reset left a shadow repository")
	}
}

type olderClient struct{ *fakeClient }

func (f olderClient) Timeline(context.Context, state.PRKey, string) (api.Timeline, error) {
	return api.Timeline{}, &api.Error{Status: http.StatusNotFound}
}

func TestOlderServiceAndUnknownNotificationTarget(t *testing.T) {
	f := sampleClient()
	f.status.Workbench = false
	a := NewApp(olderClient{f})
	a.SetWindowVisible(true)
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(a.View, 1180, 760)
	framesUntil(t, tt, func() bool { return a.prs.detail != nil && !a.prs.detail.loading })
	if !tt.HasText(a.T("alert.oldDesktop")) {
		t.Fatal("missing service compatibility notice")
	}
	if len(a.prs.detail.timeline.Events) != 2 || a.prs.detail.timelineErr != nil {
		t.Fatal("per-PR fallback lost history")
	}
	a.OpenNotification(EventReviewError{Repo: "o/r", Number: 771})
	tt.Frame()
	if a.prs.selected != "o/r#771" {
		t.Fatalf("notification retargeted to %q", a.prs.selected)
	}
	a.OpenInbox()
	tt.Frame()
	if a.prs.filter != prFilterAttention {
		t.Fatal("menu inbox did not select attention")
	}
}

func TestSettingsDirectionLimitsFollowService(t *testing.T) {
	f := sampleClient()
	f.status.DirectionLimits = map[string]api.DirectionRange{"light": {Min: 2, Max: 5}, "heavy": {Min: 4, Max: 9}}
	a, tt := newWindow(f)
	a.navigate(PageSettings)
	tt.Frame()
	if !tt.HasText("2 – 5") {
		t.Fatal("missing service default")
	}
	a.cfg.work.Intensity = "heavy"
	tt.Frame()
	if !tt.HasText("4 – 9") || tt.HasText("2 – 5") {
		t.Fatal("unsaved intensity used the wrong limits")
	}
	a.cfg.work.Intensity = "medium"
	tt.Frame()
	if !tt.HasText(a.T("set.automatic")) {
		t.Fatal("no fallback for older service")
	}
}

func TestStatusCompatibilityIncludesStateFormat(t *testing.T) {
	f := sampleClient()
	f.status.FormatVersion = state.FormatVersion + 1
	a := newTestApp(f)
	a.drain()
	if a.canAct() || a.configReady() {
		t.Fatal("newer data format was writable")
	}
	alerts := a.collectAlerts()
	if len(alerts) == 0 || alerts[0].text != a.T("alert.format") {
		t.Fatal("no data format warning")
	}
}
func TestTimeDisplayAndReceiptLinks(t *testing.T) {
	if got := fmtDuration(179900 * time.Millisecond); got != "3m" {
		t.Fatal(got)
	}
	ref := "https://github.com/o/r/pull/21"
	if !reviewLink(ref+"#review", ref) || reviewLink("https://github.com/o/r/pull/22#review", ref) || reviewLink("file:///local", ref) {
		t.Fatal("review link not scoped to selected PR")
	}
}

func TestGitHubAccountActionsAreExplicit(t *testing.T) {
	f := sampleClient()
	f.auth.Accounts = append(f.auth.Accounts, api.GitHubManagedAccount{Login: "other", Source: "keyring"})
	a, tt := newWindow(f)
	a.jumpSettings("github")
	tt.Frame()
	tt.Frame()
	click(t, tt, a.T("gh.switch"))
	if !a.settings.github.confirm || f.called("select other") {
		t.Fatal("account changed without confirmation")
	}
	click(t, tt, a.T("common.cancel"))
	if f.called("select other") {
		t.Fatal("cancel switched account")
	}
	a.accountAction("switch", "other")
	settle(t, a, func() bool { return !a.isBusy("github.action") })
	if !f.called("select other") {
		t.Fatal("missing account switch")
	}
}
