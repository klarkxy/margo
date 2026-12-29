package tray

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type identityClient struct {
	*fakeClient
	inventoryErr, pullsErr, draftsErr, authErr, configErr error
	pullsVersion                                          string
	reading, release                                      chan struct{}
}

func (f *identityClient) Config(ctx context.Context) (api.ConfigSnapshot, error) {
	v, _ := f.fakeClient.Config(ctx)
	return v, f.configErr
}

func (f *identityClient) WatchRepos(ctx context.Context) (api.WatchInventory, error) {
	v, _ := f.fakeClient.WatchRepos(ctx)
	return v, f.inventoryErr
}

func (f *identityClient) Workbench(ctx context.Context) ([]api.WorkbenchPull, string, error) {
	v, version, _ := f.fakeClient.Workbench(ctx)
	if f.pullsVersion != "" {
		version = f.pullsVersion
	}
	if f.reading != nil {
		close(f.reading)
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	return v, version, f.pullsErr
}

func (f *identityClient) Drafts(ctx context.Context) ([]store.DraftSummary, error) {
	v, _ := f.fakeClient.Drafts(ctx)
	return v, f.draftsErr
}

func (f *identityClient) GitHubAuth(ctx context.Context, verify, discover bool) (api.GitHubAuthStatus, error) {
	v, _ := f.fakeClient.GitHubAuth(ctx, verify, discover)
	return v, f.authErr
}

func (f *identityClient) useAccount(login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.config.ActiveGitHubUser, f.config.Config.GitHub.User = login, login
	f.auth = api.GitHubAuthStatus{ConfiguredUser: login, ActiveUser: login, VerifiedLogin: login}
}

func refreshIdentity(t *testing.T, a *App) []Event {
	t.Helper()
	ev, err := a.Refresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	a.drain()
	return ev
}

func identityFixture(t *testing.T) (*App, *identityClient) {
	t.Helper()
	f := &identityClient{fakeClient: sampleClient()}
	f.inventory.Login = "Margorita"
	f.inventory.Refresh = &api.WatchRefresh{RefreshID: "old-scan", State: "running"}
	f.inventory.Repos = append(f.inventory.Repos, api.WatchRepo{Name: "old/private", Sources: []string{"invitation"}, WriteReview: "pending_invitation"})
	f.status.RepoAccess = []gh.RepoAccess{{Repo: "old/private", Reviewer: "margorita"}}
	f.status.WatchedRepos = []string{"old/private"}
	a := NewApp(f)
	a.SetWindowVisible(true)
	refreshIdentity(t, a)
	if !a.snap.InventoryLoaded || len(a.snap.Inventory.Repos) == 0 || len(a.snap.Items) == 0 {
		t.Fatal("case variant of login lost its current inventory")
	}
	a.repos.selected, a.repos.invite, a.repos.inviteIdentity, a.repos.inviteRepo = "old/private", true, a.identity(), "old/private"
	a.repos.inviteVersion = a.snap.Inventory.InventoryVersion
	a.prs.selected, a.prs.target = "old/private#1", "old/private#1"
	a.prs.history.rows = []PRItem{{Key: "old/private#1"}}
	a.prs.detail = &prDetails{key: a.prs.selected}
	a.prs.manual = manualForm{open: true, repo: "old/private", number: "1"}
	a.prs.dialog = reviewDialog{open: true, action: "publish", identity: a.identity()}
	a.cfg.confirm = &saveProposal{open: true, identity: a.identity()}
	return a, f
}

func assertOldAccountGone(t *testing.T, a *App) {
	t.Helper()
	for _, s := range []*Snapshot{a.snap, a.last} {
		if s.InventoryLoaded || s.Inventory.Login != "" || s.Inventory.Refresh != nil || len(s.Inventory.Owners)+len(s.Inventory.Repos) != 0 ||
			len(s.Status.RepoAccess)+len(s.Status.WatchedRepos) != 0 || len(s.PRs)+len(s.Drafts)+len(s.Items) != 0 {
			t.Fatal("previous account data survived in UI or poll cache")
		}
	}
	if a.repos.invite || a.repos.inviteRepo != "" || a.repos.selected != "" || a.prs.detail != nil || a.prs.manual.open ||
		a.prs.dialog.open || a.prs.selected != "" || a.prs.target != "" || len(a.prs.history.rows) > 0 || a.cfg.confirm != nil || a.canAct() {
		t.Fatal("old selection, pending action or approval survived")
	}
}

func TestDiscoveryAccountSwitch(t *testing.T) {
	a, f := identityFixture(t)
	f.useAccount("second")
	a.accountAction("switch", "second")
	settle(t, a, func() bool { return !a.isBusy("github.action") })
	assertOldAccountGone(t, a)
	if a.identity() != "second" {
		t.Fatal("new login not applied")
	}
	// The service's discovery still reports the previous identity.
	if events := refreshIdentity(t, a); len(events) != 0 {
		t.Fatal("announced previous account")
	}
	assertOldAccountGone(t, a)
	f.inventory = api.WatchInventory{Login: "SECOND", InventoryVersion: "inv-2", Repos: []api.WatchRepo{{Name: "second/only"}}}
	f.status.InventoryVersion, f.status.RepoAccess, f.status.WatchedRepos = "inv-2", nil, nil
	f.prs, f.drafts = nil, nil
	refreshIdentity(t, a)
	if !a.snap.InventoryLoaded || len(a.snap.Inventory.Repos) != 1 || a.snap.Inventory.Repos[0].Name != "second/only" || !a.canAct() {
		t.Fatal("failed to recover with current discovery")
	}
	f.useAccount("")
	a.accountAction("switch", "")
	settle(t, a, func() bool { return !a.isBusy("github.action") })
	assertOldAccountGone(t, a)
	if a.identity() != "" {
		t.Fatal("default credentials inherited old login")
	}
}

func TestAccountRefreshStraddlesSwitch(t *testing.T) {
	a, f := identityFixture(t)
	f.reading, f.release = make(chan struct{}), make(chan struct{})
	f.drafts = append(f.drafts, store.DraftSummary{ID: "old-draft", Owner: "old", Repo: "private", Number: 1, Status: store.DraftOpen})
	result := make(chan []Event, 1)
	go func() {
		events, _ := a.Refresh(t.Context())
		result <- events
	}()
	select {
	case <-f.reading:
	case <-time.After(3 * time.Second):
		t.Fatal("poll did not start")
	}
	f.useAccount("second")
	a.accountAction("switch", "second")
	settle(t, a, func() bool { return !a.isBusy("github.action") })
	close(f.release)
	if events := <-result; len(events) != 0 {
		t.Fatal("stale refresh sent notifications")
	}
	a.drain()
	if a.identity() != "second" {
		t.Fatal("old refresh reverted explicit switch")
	}
	assertOldAccountGone(t, a)
}

func TestAccountChangeOnPollAndReconnect(t *testing.T) {
	for _, change := range []string{"external", "reconnect", "default"} {
		t.Run(change, func(t *testing.T) {
			a, f := identityFixture(t)
			a.cfg.work.Effort = "high"
			switch change {
			case "external":
				f.useAccount("second") // cached authentication is still fresh
			case "default":
				f.useAccount("")
			case "reconnect":
				f.offline = true
				if _, err := a.Refresh(t.Context()); err == nil {
					t.Fatal("expected disconnect")
				}
				f.offline = false // coalesce disconnect and reconnect before a frame
			}
			f.inventoryErr, f.pullsErr, f.draftsErr = errors.New("inventory unavailable"), errors.New("pulls unavailable"), errors.New("drafts unavailable")
			refreshIdentity(t, a)
			assertOldAccountGone(t, a)
			if !a.cfg.dirty() || a.cfg.work.Effort != "high" {
				t.Fatal("lost unrelated unsaved settings")
			}
		})
	}
}

func TestAccountLegacyReadsAndDeniedInventory(t *testing.T) {
	a, f := identityFixture(t)
	f.status.Workbench, f.status.InventoryVersion, f.inventory.InventoryVersion = false, "", ""
	f.authErr = &api.Error{Status: http.StatusNotFound}
	a.requestReload(func(r *reloadFlags) { r.inventory, r.auth = true, true })
	refreshIdentity(t, a)
	if len(a.snap.Items) == 0 || len(a.snap.Inventory.Repos) == 0 || !a.canAct() {
		t.Fatal("legacy reads need no version or auth endpoint")
	}
	f.inventoryErr = &api.Error{Status: http.StatusForbidden}
	a.requestReload(func(r *reloadFlags) { r.inventory = true })
	refreshIdentity(t, a)
	if a.snap.InventoryLoaded || len(a.snap.Inventory.Repos) > 0 || a.repos.invite || len(a.snap.Status.RepoAccess) > 0 {
		t.Fatal("denied inventory retained previous permissions or invitation")
	}
}

func TestAccountInvitationRequiresMatchingInventory(t *testing.T) {
	for _, change := range []string{"confirm", "switch", "new version", "read failure", "wrong login", "reconnect"} {
		t.Run(change, func(t *testing.T) {
			a, f := identityFixture(t)
			a.prs = prsPage{}
			a.cfg.confirm = nil
			a.repos.clearInvite()
			accept := "accept old/private " + f.auth.VerifiedLogin
			a.navigate(PageRepos)
			tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
			settleFrames(tt)
			click(t, tt, a.T("repo.accept"))
			if !a.repos.invite || f.called(accept) {
				t.Fatal("expected confirmation before the invitation is submitted")
			}
			switch change {
			case "confirm":
				click(t, tt, a.T("common.confirm"))
				settle(t, a, func() bool { return !a.isBusy("invitation") })
				if !f.called(accept) {
					t.Fatal("matching invitation did not reach the fake service")
				}
				return
			case "switch":
				f.useAccount("another")
				a.accountAction("switch", "another")
				settle(t, a, func() bool { return !a.isBusy("github.action") })
			case "new version":
				f.inventory.InventoryVersion, f.status.InventoryVersion = "inv-2", "inv-2"
			case "read failure":
				f.inventoryErr = errors.New("unavailable")
			case "wrong login":
				f.inventory.Login = "other"
			case "reconnect":
				f.offline = true
				_, _ = a.Refresh(t.Context())
				f.offline = false
			}
			a.requestReload(func(r *reloadFlags) { r.inventory = true })
			_, _ = a.Refresh(t.Context())
			if a.canAcceptInvite(a.repos.inviteRepo, a.repos.inviteIdentity, a.repos.inviteVersion) {
				t.Fatal("stale confirmation still allowed while a new frame was queued")
			}
			if change == "switch" {
				// An explicit account switch already drained and reactively
				// closed the dialog; verify the switched final state explicitly.
				if _, shown := tt.Find(a.T("common.confirm")); shown || a.repos.invite || a.repos.inviteRepo != "" || a.identity() != "another" {
					t.Fatalf("account switch did not clear invitation dialog: shown=%v invite=%v repo=%q identity=%q", shown, a.repos.invite, a.repos.inviteRepo, a.identity())
				}
				tt.Frame()
			} else {
				// Click where the confirm button was, before the queued refresh
				// has had a frame to remove it.
				click(t, tt, a.T("common.confirm"))
			}
			if _, shown := tt.Find(a.T("common.confirm")); a.repos.invite || shown || a.isBusy("invitation") || f.called(accept) {
				t.Fatal("obsolete invitation stayed actionable")
			}
		})
	}
}

func TestAccountDelayedUIWorkCannotCrossReconnection(t *testing.T) {
	a, f := identityFixture(t)
	old := a.snap
	ready, release := make(chan struct{}), make(chan struct{})
	applied := false
	a.query("history", func(ctx context.Context) error {
		close(ready)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}, func(error) { applied = true })
	<-ready
	f.offline = true
	_, _ = a.Refresh(t.Context())
	f.offline = false
	refreshIdentity(t, a)
	close(release)
	settle(t, a, func() bool { return !a.isBusy("history") })
	if applied || a.prs.dialog.open || a.prs.manual.open || a.repos.invite || a.cfg.confirm != nil {
		t.Fatal("same login on new service revived obsolete actions")
	}
	if a.applyAccount("check", api.GitHubAuthStatus{VerifiedLogin: "late"}, old.accountEpoch) {
		t.Fatal("accepted delayed authentication result")
	}
	if !a.snap.InventoryLoaded || !a.canAct() || len(a.snap.Items) == 0 {
		t.Fatal("reconnect did not publish fresh same-account data")
	}
}

func TestAccountRejectsOldPullGenerationAndRecovers(t *testing.T) {
	a, f := identityFixture(t)
	f.pullsVersion = "old"
	refreshIdentity(t, a)
	if !a.snap.PRsStale || a.canAct() || len(a.snap.Items)+len(a.snap.Drafts)+len(a.snap.PRs) != 0 {
		t.Fatal("mismatched pulls or synthetic draft rows remained actionable")
	}
	f.pullsVersion = ""
	refreshIdentity(t, a)
	if !a.canAct() || len(a.snap.Items) == 0 {
		t.Fatal("consistent poll did not recover")
	}
}

func TestAccountCaseOnlyRetainsConfirmation(t *testing.T) {
	a, f := identityFixture(t)
	f.useAccount("MARGORITA")
	a.requestReload(func(r *reloadFlags) { r.auth, r.inventory = true, true })
	refreshIdentity(t, a)
	if !a.repos.invite || !a.prs.manual.open || !a.snap.InventoryLoaded || !a.canAct() {
		t.Fatal("case-only account spelling discarded current work")
	}
}

func TestAccountHiddenReconnectResumesNotifications(t *testing.T) {
	a, f := identityFixture(t)
	a.SetWindowVisible(false)
	f.offline = true
	_, _ = a.Refresh(t.Context())
	f.offline = false
	f.useAccount("second")
	f.status.RepoAccess, f.status.WatchedRepos = nil, nil
	f.status.InventoryVersion = "inv-2"
	f.inventory = api.WatchInventory{Login: "second", InventoryVersion: "inv-2"}
	f.prs, f.drafts = nil, nil
	if events := refreshIdentity(t, a); len(events) != 0 {
		t.Fatal("replayed old events at reconnect")
	}
	f.drafts = []store.DraftSummary{{ID: "fresh", Owner: "new", Repo: "only", Number: 5, Status: store.DraftOpen}}
	events := refreshIdentity(t, a)
	if len(events) != 1 || a.identity() != "second" || len(a.snap.Items) != 1 || a.snap.Items[0].Key != "new/only#5" {
		t.Fatal("account isolation permanently blocked hidden notifications")
	}
}

func TestAccountDefaultDoesNotTakePreviousInventory(t *testing.T) {
	a, f := identityFixture(t)
	f.useAccount("")
	a.accountAction("switch", "")
	settle(t, a, func() bool { return !a.isBusy("github.action") })
	refreshIdentity(t, a)
	assertOldAccountGone(t, a)
	f.auth.VerifiedLogin = "default-user"
	f.inventory = api.WatchInventory{Login: "default-user", InventoryVersion: "inv-2"}
	f.status.InventoryVersion = "inv-2"
	f.status.RepoAccess, f.status.WatchedRepos = nil, nil
	f.prs, f.drafts = nil, nil
	refreshIdentity(t, a)
	refreshIdentity(t, a)
	if a.identity() != "default-user" || !a.snap.InventoryLoaded || !a.canAct() {
		t.Fatal("verified default account could not recover")
	}
}

func TestAccountReconnectWithoutIdentityEvidence(t *testing.T) {
	a, f := identityFixture(t)
	f.offline = true
	_, _ = a.Refresh(t.Context())
	f.offline = false
	f.authErr, f.configErr = errors.New("no auth"), errors.New("no config")
	// Even successful data responses can still belong to the old service.
	refreshIdentity(t, a)
	assertOldAccountGone(t, a)
	if a.identity() != "" {
		t.Fatal("reused active user from the previous service")
	}
	// A legacy service with a current configured user can display new PRs
	// without either optional endpoint or a version stamp.
	f.useAccount("second")
	f.status.RepoAccess, f.status.WatchedRepos = nil, nil
	f.status.Workbench, f.status.InventoryVersion = false, ""
	f.configErr = nil
	f.authErr, f.inventoryErr = &api.Error{Status: 404}, &api.Error{Status: 404}
	f.prs, f.drafts = nil, []store.DraftSummary{{ID: "second", Owner: "second", Repo: "repo", Number: 2, Status: store.DraftOpen}}
	refreshIdentity(t, a)
	refreshIdentity(t, a)
	if a.identity() != "second" || !a.canAct() || len(a.snap.Items) != 1 || a.snap.Items[0].Key != "second/repo#2" {
		t.Fatal("missing optional routes blocked fresh legacy data")
	}
}

func TestAccountSplitConfigCannotRestoreOldPermissions(t *testing.T) {
	a, f := identityFixture(t)
	f.config.Config.GitHub.User = "new-user"
	for range 2 {
		refreshIdentity(t, a)
		assertOldAccountGone(t, a)
	}
	a.loadHistory(true)
	if a.isBusy("history") {
		t.Fatal("unconfirmed account requested previous PR history")
	}
}

func TestAccountChangeWhileHidden(t *testing.T) {
	a, f := identityFixture(t)
	a.SetWindowVisible(false)
	f.useAccount("second")
	f.status = api.Status{Workbench: true, InventoryVersion: "inv-2"}
	f.inventory = api.WatchInventory{InventoryVersion: "inv-2", Login: "second", Repos: []api.WatchRepo{{Name: "second/app"}}}
	f.prs, f.drafts = nil, []store.DraftSummary{{ID: "new", Owner: "second", Repo: "app", Number: 1, Status: store.DraftOpen}}
	// Neither poll is applied to a frame until the window is shown again.
	for range 2 {
		if events, err := a.Refresh(t.Context()); err != nil || len(events) != 0 {
			t.Fatalf("mixed identity notification: %v, %v", events, err)
		}
	}
	a.SetWindowVisible(true)
	a.drain()
	if a.identity() != "second" || a.prs.dialog.open || a.repos.invite || !a.snap.InventoryLoaded ||
		len(a.snap.Items) != 1 || a.snap.Items[0].Key != "second/app#1" {
		t.Fatal("hidden snapshots coalesced across logins without invalidating the old frame")
	}
}

func TestAccountUnownedInventoryDuringSwitch(t *testing.T) {
	a, f := identityFixture(t)
	f.useAccount("second")
	a.accountAction("switch", "second")
	settle(t, a, func() bool { return !a.isBusy("github.action") })
	f.status.RepoAccess = nil
	f.inventory.Login = ""
	refreshIdentity(t, a)
	assertOldAccountGone(t, a)
}
