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
	a, tt := newWindow(t, f)
	a.jumpSettings("models")
	syncFrame(a, tt)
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
	syncFrame(a, tt)
	click(t, tt, a.T("common.add"))
	click(t, tt, a.T("common.done"))
	if !slices.Equal(a.cfg.work.Pools["rotation"].Models, []string{"deepseek/deepseek-reasoner"}) {
		t.Fatal("pool not added", a.cfg.work.Pools)
	}
	waitForApplied(t, a, tt)
	if a.cfg.dirty() || !slices.Equal(a.cfg.base.Pools["rotation"].Models, []string{"deepseek/deepseek-reasoner"}) {
		t.Fatal("confirmed pool did not apply")
	}
	a.jumpSettings("models")
	syncFrame(a, tt)
	if tt.HasText(a.T("model.test")) {
		t.Fatal("provider maintenance should be in More")
	}
	click(t, tt, a.T("common.more"))
	syncFrame(a, tt)
	click(t, tt, a.T("model.test"))
	a.models.provider.model = "deepseek-chat"
	syncFrame(a, tt)
	click(t, tt, a.T("model.run"))
	framesUntil(t, tt, func() bool { return !a.isBusy("provider.probe") })
	if !f.called("probe deepseek deepseek-chat") {
		t.Fatal("wrong probe target")
	}
	click(t, tt, a.T("common.close"))
	click(t, tt, a.T("common.more"))
	click(t, tt, a.T("model.key"))
	a.models.provider.secret = "sample-sensitive-text"
	syncFrame(a, tt)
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
	a, tt := newWindow(t, f)
	draft := EventDraftReady{Repo: "example/chat", Number: 7}
	a.OpenNotification(draft)
	framesUntil(t, tt, func() bool { return tt.HasText(a.T("severity.critical") + "   1") })
	tt.Advance(time.Second)
	click(t, tt, a.T("pr.include"))
	if !slices.Equal(a.prs.detail.drops(), []string{"c1"}) {
		t.Fatal("exclusion did not stick")
	}
	a.OpenNotification(EventReviewError{Repo: "acme/web-app", Number: 4616})
	tt.Frame()
	a.OpenNotification(draft)
	framesUntil(t, tt, func() bool { return a.prs.detail.draft.ID == "draft-chat-7" })
	if !slices.Equal(a.prs.detail.drops(), []string{"c1"}) {
		t.Fatal("selection lost after returning")
	}
}

func TestDefaultModelSelectionAppliesWithoutSave(t *testing.T) {
	for _, how := range []string{"keyboard", "mouse"} {
		t.Run(how, func(t *testing.T) {
			f := sampleClient()
			a, tt := newWindow(t, f)
			a.jumpSettings("defaultModel")
			syncFrame(a, tt)
			settleFrames(tt)
			label := a.T("field.model")
			option := f.config.Config.Pools["daily"].Models[0]
			click(t, tt, label)
			tt.Type("chat")
			tt.Frame()
			if f.called("save config") || a.cfg.dirty() {
				t.Fatal("typing a filter changed the default")
			}
			if how == "keyboard" {
				tt.Key(0, ui.KeyEnter)
				tt.Frame()
			} else {
				click(t, tt, option)
			}
			if !tt.Focused(label) || a.cfg.work.Model != option {
				t.Fatalf("choice was not applied in the focused field: got %q, want %q", a.cfg.work.Model, option)
			}
			waitForApplied(t, a, tt)
			if !f.called("save config") || a.cfg.dirty() || a.cfg.base.Model != option {
				t.Fatalf("save did not persist: %s", a.cfg.saveErr)
			}
			tt.Key(0, ui.KeyTab)
			tt.Frame()
			waitForApplied(t, a, tt)
			if a.cfg.revision != "rev-1+1" {
				t.Fatalf("blur duplicated the write: %q", a.cfg.revision)
			}
		})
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
	if a.cfg.savedAt.IsZero() || a.cfg.saveErr != "" || a.cfg.work.AnyAutoPostEnabled() || a.snap.Config.Config.AnyAutoPostEnabled() {
		t.Fatalf("stop retry did not succeed: %q", a.cfg.saveErr)
	}
	// A delayed read and save may share a clock tick. Only a strictly
	// newer read can supersede the successful stop.
	for _, fetched := range []time.Time{first.FetchedAt, a.cfg.savedAt} {
		stale := *first
		stale.FetchedAt = fetched
		a.publish(&stale)
		a.drain()
		if a.cfg.work.AnyAutoPostEnabled() || a.snap.Config.Config.AnyAutoPostEnabled() {
			t.Fatalf("old read reversed stop (read minus save: %v)", fetched.Sub(a.cfg.savedAt))
		}
	}
	newer := *first
	newer.FetchedAt = a.cfg.savedAt.Add(time.Nanosecond)
	newer.Config.Revision = "rev-newer"
	a.publish(&newer)
	a.drain()
	if a.cfg.revision != newer.Config.Revision || a.snap.Config.Revision != newer.Config.Revision {
		t.Fatal("newer config read was ignored after stop")
	}
}

func TestApprovalInvalidatedByScopeChange(t *testing.T) {
	f := sampleClient()
	f.config.Config.Watch.AutoPost = false
	f.preview = api.WatchPreview{InventoryVersion: "one", Login: "reviewer", RequiresConfirmation: true}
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

func TestScopeProjectionFollowsDraft(t *testing.T) {
	f := sampleClient()
	f.inventory.Repos = append(f.inventory.Repos, engine.WatchRepo{Name: "example/fork", Sources: []string{"owner"}, Flags: []string{"fork"}})
	a := newTestApp(f)
	a.drain()
	_, before := a.repoRows()
	a.cfg.work.Watch.IncludeForks = true
	_, after := a.repoRows()
	if before[repoFilterWatched]+1 != after[repoFilterWatched] {
		t.Fatalf("scope did not update %v -> %v", before, after)
	}
	if a.cfg.base.Watch.IncludeForks {
		t.Fatal("preview changed saved scope")
	}
	a.cfg.discard()
	if _, restored := a.repoRows(); before != restored {
		t.Fatal("discard did not restore scope")
	}
	row := store.RepoConfig{Name: "example/cli", MaxLines: 42}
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

func TestSettingsOmitsDirectionCapRow(t *testing.T) {
	app, tester := newWindow(t, sampleClient())
	app.jumpSettings("review")
	syncFrame(app, tester)
	if !tester.HasText(app.T("field.intensity")) || !tester.HasText(app.T("field.plan")) {
		t.Fatal("missing review intensity or plan setting")
	}
	for _, removed := range []string{"审查方向上限", "Review direction cap", "レビュー項目数の上限"} {
		if tester.HasText(removed) {
			t.Fatalf("unexpected direction cap row %q in settings", removed)
		}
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
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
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

func TestQuotaAlertOpensLimitsWithOptionalAssistant(t *testing.T) {
	f := sampleClient()
	f.status.Alerts = []api.Alert{{Code: "dayQuota"}}
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	alerts := a.collectAlerts()
	if len(alerts) != 1 || alerts[0].text != a.T("alert.dayQuota") {
		t.Fatalf("alerts = %+v", alerts)
	}
	alerts[0].run()
	syncFrame(a, tt)
	if a.page != string(PageSettings) || !tt.HasText(a.T("field.tokens")) {
		t.Fatal("quota alert did not open limit controls")
	}
	click(t, tt, a.T("nav.assistant"))
	if a.page != string(PageAssistant) || a.assistant.focus.Section != "limits" || a.assistant.input != "" {
		t.Fatalf("unexpected quota context or prefill: %+v input=%q", a.assistant.focus, a.assistant.input)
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
	a, tt := newWindow(t, f)
	a.jumpSettings("github")
	syncFrame(a, tt)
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
