package tray

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestVerifyDisabledDuringInvitation(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	a.jumpSettings("github")
	a.busy["invitation"] = true
	syncFrame(a, tt)
	tt.Frame()
	if a.canCheckAccount() {
		t.Fatal("verify enabled during invitation")
	}
	label := a.T("gh.verify")
	if _, ok := tt.Find(label); !ok {
		t.Fatal("missing verify control")
	}
	_ = tt.Click(label)
	tt.Frame()
	if a.isBusy("github.action") || a.snap.authSequence != 0 || tt.Focused(label) {
		t.Fatal("verify control accepted input during invitation")
	}
	delete(a.busy, "invitation")
	if !a.canCheckAccount() {
		t.Fatal("verify stayed disabled after invitation")
	}
	syncFrame(a, tt)
	click(t, tt, label)
	framesUntil(t, tt, func() bool { return a.snap.authSequence != 0 && !a.isBusy("github.action") })
}

func init() {
	extraShots["github-invitation"] = func(a *App) {
		a.page = string(PageSettings)
		a.settings.jump = "github"
		a.busy["invitation"] = true
	}
}

func defaultAccountFixture() (*App, *identityClient) {
	f := &identityClient{fakeClient: sampleClient()}
	f.useAccount("")
	f.auth.VerifiedLogin = "alice"
	f.inventory.Login = "alice"
	f.prs, f.drafts = nil, nil
	return NewApp(f), f
}

func TestHiddenFirstPollSeedsDefaultAccount(t *testing.T) {
	a, f := defaultAccountFixture()
	if events := refreshIdentity(t, a); len(events) > 0 || a.identity() != "alice" || !a.snap.InventoryLoaded || !a.notify.seeded {
		t.Fatalf("hidden baseline: login=%q inventory=%v events=%v", a.identity(), a.snap.InventoryLoaded, events)
	}
	f.inventory.InventoryVersion, f.status.InventoryVersion = "inv-2", "inv-2"
	f.drafts = []store.DraftSummary{{ID: "fresh", Owner: "example", Repo: "core", Number: 44, Status: store.DraftOpen}}
	if events := refreshIdentity(t, a); len(events) != 1 {
		t.Fatalf("new draft missed: %v", events)
	}
	if events := refreshIdentity(t, a); len(events) != 0 {
		t.Fatalf("duplicate: %v", events)
	}
}

func TestHiddenInventoryFailureRequiresIdentity(t *testing.T) {
	a, f := defaultAccountFixture()
	a.SetWindowVisible(true)
	refreshIdentity(t, a)
	a.SetWindowVisible(false)
	f.auth.VerifiedLogin = "bob"
	f.inventory.Login = "bob"
	f.inventory.InventoryVersion, f.status.InventoryVersion = "inv-2", "inv-2"
	f.drafts = []store.DraftSummary{{ID: "other", Owner: "example", Repo: "core", Number: 44, Status: store.DraftOpen}}
	f.inventoryErr = errors.New("watch timeout")
	f.authErr = errors.New("auth timeout")
	for range 2 {
		if events := refreshIdentity(t, a); len(events) > 0 || !a.snap.accountPending || a.snap.InventoryLoaded || a.canAct() || len(a.last.Items) > 0 {
			t.Fatalf("failed identity read admitted work: pending=%v events=%v", a.snap.accountPending, events)
		}
	}
	f.inventoryErr = nil
	if events := refreshIdentity(t, a); len(events) > 0 || !a.snap.accountPending {
		t.Fatalf("cached auth admitted new inventory: %v", events)
	}
	f.authErr = nil
	for range 2 {
		if events := refreshIdentity(t, a); len(events) != 0 {
			t.Fatalf("announced another account's baseline: %v", events)
		}
	}
	if a.identity() != "bob" || !a.canAct() || len(a.snap.Items) != 1 {
		t.Fatalf("did not retry unchanged inventory: %q, pending=%v", a.identity(), a.snap.accountPending)
	}
	f.inventoryErr = &api.Error{Status: http.StatusNotFound}
	f.status.InventoryVersion = "inv-3"
	if events := refreshIdentity(t, a); len(events) != 0 || !a.canAct() || a.snap.InventoryLoaded {
		t.Fatal("missing legacy inventory did not discard old permissions or blocked work")
	}
}

func TestMissingInventoryKeepsStatusEvidence(t *testing.T) {
	a, f := defaultAccountFixture()
	refreshIdentity(t, a)
	f.inventoryErr = &api.Error{Status: http.StatusNotFound}
	f.status.InventoryVersion = "inv-2"
	f.status.RepoAccess = []gh.RepoAccess{{Repo: "org/app", Reviewer: "bob"}}
	f.drafts = []store.DraftSummary{{Owner: "org", Repo: "app", Number: 1, ID: "other", Status: store.DraftOpen}}
	for range 2 {
		if events := refreshIdentity(t, a); len(events) != 0 || !a.snap.accountPending || a.canAct() {
			t.Fatal("legacy 404 overrode conflicting reviewer")
		}
	}
	f.status.RepoAccess[0].Reviewer = "alice"
	if events := refreshIdentity(t, a); len(events) != 1 || !a.canAct() {
		t.Fatalf("matching legacy status failed to recover: %v", events)
	}
}

func TestExplicitAuthOutranksOldPoll(t *testing.T) {
	for _, action := range []string{"web", "cancel", "check", "remove"} {
		for _, queued := range []bool{false, true} {
			name := action + "/in-flight"
			if queued {
				name = action + "/queued"
			}
			t.Run(name, func(t *testing.T) {
				a, f := identityFixture(t)
				epoch := a.snap.accountEpoch
				old := a.snap.Auth
				updated := old
				updated.GHAvailable = !old.GHAvailable
				switch action {
				case "web":
					updated.WebLogin = gh.WebLoginSnapshot{State: gh.WebLoginAwaiting, SessionID: "current", UserCode: "new-code"}
				case "cancel":
					old.WebLogin = gh.WebLoginSnapshot{State: gh.WebLoginAwaiting, SessionID: "previous", UserCode: "old-code"}
					updated.WebLogin = gh.WebLoginSnapshot{State: gh.WebLoginCanceled}
				case "remove":
					old.Accounts = append(old.Accounts, api.GitHubManagedAccount{Login: "other"})
				}
				f.auth = old
				a.requestReload(func(r *reloadFlags) { r.auth = true })
				complete := make(chan error, 1)
				if queued {
					_, err := a.Refresh(t.Context())
					complete <- err
				} else {
					f.reading, f.release = make(chan struct{}), make(chan struct{})
					go func() { _, err := a.Refresh(t.Context()); complete <- err }()
					select {
					case <-f.reading:
					case <-time.After(3 * time.Second):
						t.Fatal("blocked poll did not start")
					}
				}
				if !a.applyAccount(action, updated, epoch) {
					t.Fatal("explicit action rejected")
				}
				if !queued {
					close(f.release)
				}
				if err := <-complete; err != nil {
					t.Fatal(err)
				}
				a.drain()
				f.reading = nil
				f.authErr = errors.New("temporarily unavailable")
				f.drafts = append(f.drafts, store.DraftSummary{ID: "new", Owner: "example", Repo: "core", Number: 1, Status: store.DraftOpen})
				a.requestReload(func(r *reloadFlags) { r.auth = true })
				if events := refreshIdentity(t, a); len(events) != 1 {
					t.Errorf("reset notification baseline: %v", events)
				}
				for _, s := range []*Snapshot{a.snap, a.last} {
					if s.accountEpoch != epoch || s.Auth.WebLogin != updated.WebLogin || s.Auth.GHAvailable != updated.GHAvailable || len(s.Auth.Accounts) != len(updated.Accounts) || !a.prs.manual.open {
						t.Fatalf("stale or reset %s result: epoch=%d state=%s", action, s.accountEpoch, s.Auth.WebLogin.State)
					}
				}
			})
		}
	}
}

func TestHiddenVersionRecoveryKeepsSameLoginNotifications(t *testing.T) {
	a, f := defaultAccountFixture()
	refreshIdentity(t, a)
	f.status.InventoryVersion = "inv-2"
	f.inventory.InventoryVersion = "inv-2"
	f.inventoryErr = errors.New("transient read")
	f.drafts = []store.DraftSummary{{ID: "new", Owner: "example", Repo: "core", Number: 8, Status: store.DraftOpen}}
	if ev := refreshIdentity(t, a); len(ev) != 0 || !a.snap.accountPending || a.canAct() {
		t.Fatal("admitted a version without discovery")
	}
	f.inventoryErr = nil
	if ev := refreshIdentity(t, a); len(ev) != 1 || a.snap.accountPending {
		t.Fatalf("same-account recovery failed: %v", ev)
	}
	if ev := refreshIdentity(t, a); len(ev) != 0 {
		t.Fatal("duplicate event after recovery")
	}
}

func TestDefaultAccountRejectsStaleDedicatedAuth(t *testing.T) {
	a, f := identityFixture(t)
	f.config.Config.GitHub.User, f.config.ActiveGitHubUser = "", ""
	f.status.InventoryVersion, f.inventory.InventoryVersion = "inv-2", "inv-2"
	for range 2 {
		refreshIdentity(t, a)
		if !a.snap.accountPending || a.canAct() || a.snap.InventoryLoaded {
			t.Fatal("accepted previous dedicated credentials as default")
		}
	}
	f.auth = api.GitHubAuthStatus{VerifiedLogin: "reviewer"}
	refreshIdentity(t, a)
	if !a.canAct() || !a.snap.InventoryLoaded {
		t.Fatal("matching default account failed to recover")
	}
}

type delayedConfigPreview struct {
	*identityClient
	started, release chan struct{}
}

func (c *delayedConfigPreview) PreviewWatch(ctx context.Context, cfg store.Config, rev string) (api.WatchPreview, error) {
	v, err := c.fakeClient.PreviewWatch(ctx, cfg, rev)
	close(c.started)
	select {
	case <-c.release:
	case <-ctx.Done():
		return api.WatchPreview{}, ctx.Err()
	}
	return v, err
}

func TestAccountConfigRecheckCannotAuthorizeNewConnection(t *testing.T) {
	a, f := identityFixture(t)
	c := &delayedConfigPreview{identityClient: f, started: make(chan struct{}), release: make(chan struct{})}
	a.client = c
	f.preview = api.WatchPreview{Login: a.identity(), InventoryVersion: a.snap.Inventory.InventoryVersion, RequiresConfirmation: true}
	a.cfg.work.Timeout = "30m"
	p := saveProposal{config: cloneConfig(a.cfg.work), revision: a.cfg.revision, identity: a.identity(), preview: f.preview}
	a.commitConfig(p, false)
	select {
	case <-c.started:
	case <-time.After(3 * time.Second):
		t.Fatal("approval not rechecked")
	}
	reconnectIdentity(t, a, f)
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if f.called("save config") || a.cfg.work.Timeout != "30m" || a.cfg.pendingSave != nil {
		t.Fatal("reused old approval or lost pending edit")
	}
}

type delayedIdentityClient struct {
	*identityClient
	saved   chan struct{}
	preview chan struct{}
	release chan struct{}
}

func (f *delayedIdentityClient) SaveConfig(ctx context.Context, cfg store.Config, rev string) (api.ConfigSnapshot, error) {
	v, err := f.fakeClient.SaveConfig(ctx, cfg, rev)
	close(f.saved)
	select {
	case <-f.release:
	case <-ctx.Done():
		return api.ConfigSnapshot{}, ctx.Err()
	}
	return v, err
}

func (f *delayedIdentityClient) PreviewBatchRetry(ctx context.Context, filter engine.BatchFilter) (engine.BatchPreview, error) {
	v, err := f.fakeClient.PreviewBatchRetry(ctx, filter)
	close(f.preview)
	select {
	case <-f.release:
	case <-ctx.Done():
		return engine.BatchPreview{}, ctx.Err()
	}
	return v, err
}

func reconnectIdentity(t *testing.T, a *App, f *identityClient) {
	t.Helper()
	f.offline = true
	if _, err := a.Refresh(t.Context()); err == nil {
		t.Fatal("expected disconnect")
	}
	f.offline = false
	refreshIdentity(t, a)
}

func TestAccountLiveSnapshotInvalidation(t *testing.T) {
	for _, cause := range []string{"queued-switch", "stale-pulls", "offline"} {
		t.Run(cause, func(t *testing.T) {
			a, f := identityFixture(t)
			f.live = sampleLiveWorkers()
			a.frameHints.live = true
			a.publishHints()
			refreshIdentity(t, a)
			old := a.snap
			if !old.LiveLoaded || len(old.Live.Workers) == 0 || !old.MetricsLoaded {
				t.Fatal("missing initial live or usage sample")
			}
			check := func() {
				t.Helper()
				for _, s := range []*Snapshot{a.snap, a.last} {
					if s.LiveLoaded || len(s.Live.Workers)+len(s.Live.PRs) != 0 || !s.PRsStale {
						t.Fatalf("invalidated work retained live data: loaded=%v, workers=%d", s.LiveLoaded, len(s.Live.Workers))
					}
					if !s.MetricsLoaded || !s.metricsAt.Equal(old.metricsAt) {
						t.Fatal("invalidating pulls discarded or re-dated the usage sample")
					}
				}
			}
			switch cause {
			case "queued-switch":
				// An old frame can already be queued when the switch completes.
				if _, err := a.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				f.useAccount("second")
				if !a.applyAccount("switch", f.auth, old.accountEpoch) {
					t.Fatal("switch rejected")
				}
				a.drain()
				check()
				// The old frame's live hint remains until the next UI frame.
				refreshIdentity(t, a)
				if !a.snap.accountPending || a.identity() != "second" {
					t.Fatal("old inventory accepted after the switch")
				}
			case "stale-pulls":
				f.pullsVersion = "older"
				refreshIdentity(t, a)
			case "offline":
				f.offline = true
				if _, err := a.Refresh(t.Context()); !errors.Is(err, errOffline) {
					t.Fatalf("status error: %v", err)
				}
				a.drain()
				if !errors.Is(a.snap.LiveErr, errOffline) {
					t.Fatal("lost the live disconnect error")
				}
			}
			check()
			if !old.LiveLoaded || len(old.Live.Workers) == 0 {
				t.Fatal("mutated a previously published snapshot")
			}
		})
	}
}

func TestAccountSwitchWithQueuedReview(t *testing.T) {
	f := &identityClient{fakeClient: sampleClient()}
	f.live = sampleLiveWorkers()
	a, tt := newWindow(t, f.fakeClient)
	a.openPR("example/core", 414)
	syncFrame(a, tt)
	refreshIdentity(t, a)
	syncFrame(a, tt)
	click(t, tt, a.T("pr.directionDetails"))
	running, ok := a.selectedPR()
	if !ok || !tt.HasText("read_file") || !a.hints.live {
		t.Fatal("missing original review")
	}
	a.askReview(running, "stop")
	previous := a.prs.dialog
	if !a.reviewValid(previous) {
		t.Fatal("stop confirmation was not initially valid")
	}

	// The new account queued work on the same PR while the old attempt drains.
	f.useAccount("second")
	f.status.InventoryVersion, f.inventory.InventoryVersion, f.inventory.Login = "inv-2", "inv-2", "second"
	p := &f.prs[0]
	old := *p.Running
	old.ReviewLogin = "reviewer"
	p.Running = &old
	p.Current = &engine.RunStatus{State: "candidate"}
	p.Request = &state.Request{ID: "queued", BatchAccount: "second"}
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a.reviewValid(previous) || a.canAct() {
		t.Fatal("old frame allowed cancellation after the new snapshot was queued")
	}
	tt.Frame()
	if tt.HasText("read_file") || a.hints.live || a.prs.dialog.open || !a.snap.accountPending {
		t.Fatal("previous review survived account transition")
	}
	refreshIdentity(t, a)
	a.openPR("example/core", 414)
	syncFrame(a, tt)
	queued, ok := a.selectedPR()
	if !ok || queued.Kind != kindQueued || queued.View.Request == nil || queued.View.Request.ID != "queued" ||
		queued.View.Running != nil || a.hints.live || a.snap.LiveLoaded || tt.HasText("read_file") || !a.canAct() {
		t.Fatal("queued request was lost or inherited the previous live review")
	}
	a.executeReview(previous)
	if a.isBusy("pr.action") || f.called("cancel "+previous.key) {
		t.Fatal("old confirmation canceled the replacement request")
	}
}

func TestAccountPendingBlocksActionsWithFreshPulls(t *testing.T) {
	a, f := identityFixture(t)
	a.openPR("example/core", 414)
	it, _ := a.selectedPR()
	a.askReview(it, "stop")
	q := a.prs.dialog
	a.previewRetry([]string{"att-fail"})
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if !a.canAct() || !a.reviewValid(q) || !a.batchValid(a.prs.batch) {
		t.Fatal("expected valid single and batch actions before the transition")
	}

	// Isolate the identity gate from the stale flag normally set by forgetPulls.
	ready := a.snap
	pending := *ready
	pending.accountPending = true
	a.snap = &pending
	a.executeReview(q)
	a.retryBatch("commit")
	settle(t, a, func() bool { return !a.isBusy("pr.action") && !a.isBusy("batch") })
	if a.canAct() || a.reviewValid(q) || a.batchValid(a.prs.batch) || f.called("cancel "+q.key) || f.called("batch commit") {
		t.Fatalf("pending account admitted work with fresh pulls: %v", f.calls)
	}

	a.snap = ready
	if !a.canAct() || !a.reviewValid(q) || !a.batchValid(a.prs.batch) {
		t.Fatal("actions stayed blocked after the same account was confirmed")
	}
}

func TestAccountBatchPreviewCannotOutliveReconnect(t *testing.T) {
	a, f := identityFixture(t)
	c := &delayedIdentityClient{identityClient: f, preview: make(chan struct{}), release: make(chan struct{})}
	a.client = c
	a.previewRetry([]string{"att-fail"})
	select {
	case <-c.preview:
	case <-time.After(3 * time.Second):
		t.Fatal("no preview")
	}
	reconnectIdentity(t, a, f)
	close(c.release)
	settle(t, a, func() bool { return !a.isBusy("batch") })
	if a.prs.batch.open || a.prs.batch.preview.ID != "" {
		t.Fatal("obsolete preview revived")
	}
}

func TestAccountConfigReceiptAcrossReconnect(t *testing.T) {
	for _, mode := range []string{"stop", "save", "external", "offline", "queued", "edited"} {
		t.Run(mode, func(t *testing.T) {
			a, f := identityFixture(t)
			c := &delayedIdentityClient{identityClient: f, saved: make(chan struct{}), release: make(chan struct{})}
			a.client = c
			a.cfg.work.Timeout = "30m"
			if mode == "save" || mode == "edited" {
				a.saveConfig()
			} else {
				a.disablePosting()
			}
			select {
			case <-c.saved:
			case <-time.After(3 * time.Second):
				t.Fatalf("save not sent: %s", a.cfg.saveErr)
			}
			if mode == "edited" {
				a.cfg.work.Effort = "high"
			}
			if mode == "external" {
				f.config.Revision = "r3"
				f.config.Config.Effort = "high"
			}
			if mode == "queued" {
				posted := make(chan struct{}, 1)
				a.Redraw = func() {
					select {
					case posted <- struct{}{}:
					default:
					}
				}
				close(c.release)
				select {
				case <-posted:
				case <-time.After(3 * time.Second):
					t.Fatal("callback not queued")
				}
			}
			f.offline = true
			_, _ = a.Refresh(t.Context())
			if mode != "offline" {
				f.offline = false
				refreshIdentity(t, a)
			} else {
				a.drain()
			}
			if mode != "queued" {
				close(c.release)
			}
			settle(t, a, func() bool { return !a.isBusy("config.save") })
			if mode == "offline" {
				if a.snap.ConfigLoaded || a.cfg.revision != "rev-1" {
					t.Fatal("trusted old write without current read")
				}
				f.offline = false
			}
			refreshIdentity(t, a)
			if mode == "external" {
				if a.cfg.remoteRev != "r3" || a.cfg.revision != "rev-1" || a.configReady() || a.cfg.work.Timeout != "30m" {
					t.Fatal("replaced a genuine external conflict")
				}
				return
			}
			if a.cfg.revision != "rev-1+1" || !a.configReady() || a.cfg.remoteRev != "" || a.cfg.work.Timeout != "30m" {
				t.Fatalf("unreconciled receipt: rev=%q remote=%q timeout=%q", a.cfg.revision, a.cfg.remoteRev, a.cfg.work.Timeout)
			}
			if mode == "edited" {
				if !a.cfg.dirty() || a.cfg.base.Timeout != "30m" || a.cfg.work.Effort != "high" || a.cfg.base.Effort == "high" {
					t.Fatal("late receipt overwrote newer edits")
				}
			} else if mode == "save" {
				if a.cfg.dirty() || a.cfg.base.Timeout != "30m" {
					t.Fatal("normal save not acknowledged")
				}
			} else if !a.cfg.dirty() || a.cfg.base.Timeout != "" || a.cfg.work.AnyAutoPostEnabled() || a.cfg.base.AnyAutoPostEnabled() {
				t.Fatal("stop lost edits or restored posting")
			}
		})
	}
}
