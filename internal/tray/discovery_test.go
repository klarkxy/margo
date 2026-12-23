package tray

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (f *fakeClient) WatchRepos(context.Context) (api.WatchInventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.watchErr != nil {
		return api.WatchInventory{}, f.watchErr
	}
	if f.inventory == nil {
		return api.WatchInventory{}, &api.Error{Status: 404, Message: "old service"}
	}
	inv := *f.inventory
	if f.identityErr != nil {
		inv.Login = ""
	}
	return inv, nil
}
func (f *fakeClient) PreviewWatch(_ context.Context, _ store.Config, revision string) (api.WatchPreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.previewCalls++
	if f.previewErr != nil {
		return api.WatchPreview{}, f.previewErr
	}
	if f.inventory == nil {
		return api.WatchPreview{}, &api.Error{Status: 404}
	}
	p := f.preview
	p.Login = f.inventory.Login
	p.InventoryVersion = f.inventory.InventoryVersion
	p.Revision = revision
	return p, nil
}
func (f *fakeClient) RefreshWatch(context.Context) (api.WatchRefresh, error) {
	return api.WatchRefresh{RefreshID: "local", State: "queued"}, nil
}
func (f *fakeClient) AcceptRepoInvitation(_ context.Context, repo string) (api.AcceptInvitationResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acceptInviteCalls = append(f.acceptInviteCalls, repo)
	if f.acceptInviteErr != nil {
		return api.AcceptInvitationResult{}, f.acceptInviteErr
	}
	res := api.AcceptInvitationResult{Repo: repo}
	if f.acceptInviteRefresh != nil {
		cp := *f.acceptInviteRefresh
		res.Refresh = &cp
	}
	return res, nil
}

func discoveryF58(zero bool) *api.WatchInventory {
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	inv := &api.WatchInventory{InventoryVersion: "sample.7", ConfigRevision: "current", State: "complete", Login: "reviewer[bot]",
		Owners:  []api.WatchOwner{{Name: "klarkxy", State: "complete", LastCompleteAt: &at}},
		Summary: api.WatchSummary{Discovered: 58, InScope: 22, Success: 22}}
	for i := range 58 {
		r := api.WatchRepo{WatchMode: "inherit", Sources: []string{"owner"}, ReadPulls: "undetermined", WriteReview: "undetermined", Scan: "not_applicable"}
		switch {
		case i < 20:
			r.Name = fmt.Sprintf("klarkxy/archive-%02d", i+1)
			r.Flags = []string{"archived"}
			if i == 0 {
				r.Flags = append(r.Flags, "fork")
			}
			r.ScopeReason = "archived"
		case i < 36:
			r.Name = fmt.Sprintf("klarkxy/fork-%02d", i-20)
			if i == 20 {
				r.Name = "klarkxy/DeepSeek-Bot"
			}
			r.Flags = []string{"fork"}
			r.ScopeReason = "fork"
		default:
			n := 0
			if i < 39 && !zero {
				n = 1
			}
			r.Name = fmt.Sprintf("klarkxy/empty-%02d", i-39)
			if i < 40 {
				r.Name = "klarkxy/" + []string{"dsh-spaces", "ds-dot", "dsh-plugins", "margo"}[i-36]
			}
			r.InScope = true
			r.ReadPulls = "available"
			r.WriteReview = "available"
			r.Scan = "success"
			r.OpenCount = &n
			r.LastSuccessAt = &at
			r.ScopeReason = "owner"
		}
		inv.Repos = append(inv.Repos, r)
	}
	slices.SortFunc(inv.Repos, func(a, b api.WatchRepo) int { return strings.Compare(store.RepoKey(a.Name), store.RepoKey(b.Name)) })
	return inv
}

func TestDiscovery_T21(t *testing.T) {
	for _, zero := range []bool{false, true} {
		inv := discoveryF58(zero)
		for _, tc := range []struct {
			filter         int
			q              string
			total, matches int
		}{
			{inventoryWatched, "", 22, 22}, {inventoryAll, "", 58, 58}, {inventoryExcluded, "", 36, 36},
			{inventoryWatched, " MARGO ", 22, 1}, {inventoryWatched, "deepseek", 22, 0}, {inventoryAll, "deepseek", 58, 1}, {inventoryWatched, "", 22, 22},
		} {
			got := selectInventory(inv.Repos, tc.filter, tc.q)
			if got.filtered != tc.total || len(got.rows) != tc.matches || got.forks != 16 || got.archived != 20 || got.excluded != 36 || got.issues != 0 {
				t.Fatalf("%+v got %+v", tc, got)
			}
		}
		count := 0
		for _, r := range inv.Repos {
			if r.Scan == "success" && r.OpenCount != nil && *r.OpenCount == 0 {
				count++
			}
		}
		if !zero && count != 19 || zero && count != 22 {
			t.Fatalf("confirmed zero=%d", count)
		}
	}
}

func TestDiscovery_T22(t *testing.T) {
	m := NewModel(&fakeClient{})
	var views []engine.PRView
	for i, reason := range []policy.Reason{policy.ReasonWhoMismatch, policy.ReasonChecksPending, policy.ReasonAuthorNotAllowed, policy.ReasonDebounce, policy.ReasonDraftPR, policy.ReasonFailed} {
		v := engine.PRView{Key: state.NewPRKey("o", "r", i+1), State: "open", Reason: reason}
		if reason == policy.ReasonFailed {
			v.Last = &engine.AttemptView{ID: "failed", Outcome: state.OutcomeFailed, Error: "fixture", FinishedAt: time.Now()}
		}
		views = append(views, v)
	}
	groups := m.groupsFor(nil, views, nil)
	if len(groups) != 1 || len(groups[0].Items) != len(views) {
		t.Fatalf("groups=%+v", groups)
	}
	for _, item := range groups[0].Items {
		if item.Tracked || item.View.Tracked || item.View.Reason != views[item.Number-1].Reason {
			t.Fatal("observation changed")
		}
	}
	if a := attentionItems(groups, nil); len(a) != 1 || a[0].Number != 6 {
		t.Fatalf("attention=%+v", a)
	}
}

func TestDiscovery_T23(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"klarkxy"}
	inv := discoveryF58(false)
	f := &fakeClient{cfg: cfg, inventory: inv, hasCfg: true, preview: api.WatchPreview{Added: []string{}, Removed: []string{}}}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	repos, _ := m.manualChoices(cfg)
	if len(repos) != 58 {
		t.Fatal(len(repos))
	}
	if err := m.prepareAutoPostConfirmation()(t.Context()); err != nil {
		t.Fatal(err)
	}
	scope := m.autoPostState().scope
	if len(scope.current) != 22 || !slices.Contains(scope.after, "klarkxy/margo") {
		t.Fatal(scope.current)
	}
	for i, r := range repos {
		if r.InScope != (i < 22) || r.InScope != slices.Contains(scope.current, r.Name) {
			t.Fatal(r)
		}
	}
	ref := normalizePRRef("https://github.com/outside/project/pull/13", "klarkxy/margo")
	if err := m.Enqueue(t.Context(), "outside/project", 13, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ref, "outside/project") || len(f.reviewRequests) != 1 || f.postCalls != 0 || f.saveCalls != 0 || len(f.cfg.Repos) != 0 {
		t.Fatal("manual target changed scope or posted")
	}
}

func TestDiscovery_T24(t *testing.T) {
	base := store.DefaultConfig()
	base.Watch.AutoPost = true
	base.Watch.Owners = []string{"klarkxy"}
	base.Repos = []store.RepoConfig{{Name: "klarkxy/DeepSeek-Bot", WatchMode: store.RepoWatchExclude}}
	for _, mutate := range []func(*store.Config){
		func(c *store.Config) { c.Repos = nil },
		func(c *store.Config) { c.Watch.Owners = []string{"klarkxy", "new-org"} },
		func(c *store.Config) { c.Watch.Authors = []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR"} },
		func(c *store.Config) { c.Watch.Who = "all" },
		func(c *store.Config) {
			c.Repos = []store.RepoConfig{{Name: "outside/new", WatchMode: store.RepoWatchInclude}}
		},
	} {
		next := base
		mutate(&next)
		if !watchMayExpand(base, next) {
			t.Fatalf("missed expansion: %+v", next.Watch)
		}
		next.Watch.AutoPost = false
		if watchMayExpand(base, next) {
			t.Fatal("disabling auto-post must stay possible")
		}
	}
	for _, scenario := range []string{"form", "identity", "credentials", "revision", "inventory", "diff", "cancel", "old-service"} {
		t.Run(scenario, func(t *testing.T) {
			f := &fakeClient{githubLogin: "reviewer[bot]", cfg: base, hasCfg: true, inventory: discoveryF58(false), preview: api.WatchPreview{Added: []string{"klarkxy/DeepSeek-Bot"}, Removed: []string{}, UnknownOwners: []string{"new-org"}, RequiresConfirmation: true}}
			m := NewModel(f)
			m.SetActivePage(PageRepos)
			m.SetWindowVisible(true)
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.syncConfigFormUI()
			m.cfgForm.WatchOwners = "klarkxy,new-org"
			m.cfgForm.Repos = nil
			m.stageConfigEdit()
			if scenario == "old-service" {
				f.inventory = nil
			}
			redraw := make(chan struct{}, 8)
			m.Redraw = func() { redraw <- struct{}{} }
			wait := func() {
				t.Helper()
				select {
				case <-redraw:
				case <-time.After(4 * time.Second):
					t.Fatal("action timeout")
				}
			}
			m.saveForm()
			wait()
			c := m.autoPostState()
			if !c.done || f.saveCalls != 0 {
				t.Fatal("save bypassed preview")
			}
			if scenario != "old-service" && (len(c.scope.after) != 23 || !slices.Contains(c.scope.preview.UnknownOwners, "new-org")) {
				t.Fatalf("missing preview changes: %+v, %v", c.scope.preview, c.previewErr)
			}
			switch scenario {
			case "form":
				m.cfgForm.WatchOwners = "another"
				m.markConfigEdited()
			case "identity":
				f.inventory.Login = "another"
			case "credentials":
				f.githubLogin = "other-account"
			case "revision":
				f.inventory.ConfigRevision = "other"
			case "inventory":
				f.inventory.InventoryVersion = "sample.8"
			case "diff":
				f.preview.Added = []string{"outside/new"}
			case "old-service":
				if !missingWatchRoute(c.previewErr) {
					t.Fatalf("missing route: %v", c.previewErr)
				}
			case "cancel":
				v := ui.NewTester(m.View, 480, 620)
				if err := v.Click(m.Text("cancel")); err != nil {
					t.Fatal(err)
				}
				if m.confirmAutoPost != nil {
					t.Fatal("retained cancelled confirmation")
				}
			}
			if scenario != "cancel" {
				m.enableAutoPost()
				if scenario != "form" && scenario != "old-service" {
					wait()
				}
				if m.autoPostState().enableErr == nil {
					t.Fatal("obsolete preview remained valid")
				}
			}
			if f.saveCalls != 0 || f.postCalls != 0 || !m.cfgDirty {
				t.Fatal("cancel or stale confirmation wrote data or cleared the draft")
			}
		})
	}
}

func TestDiscovery_T25(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Watch.Owners = []string{"klarkxy"}
			f := &fakeClient{status: api.Status{Language: lang}, cfg: cfg, hasCfg: true, inventory: discoveryF58(false)}
			m := NewModel(f)
			m.SetWindowVisible(true)
			m.SetActivePage(PageRepos)
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.syncConfigFormUI()
			m.repoQuery = "deepseek"
			m.cfgForm.WatchOwners = "edited"
			m.stageConfigEdit()
			v := ui.NewTester(m.View, 480, 720)
			if !v.HasText(m.Text("discoveryRefresh")) || !v.HasText(m.Text("discoverySearchAll")) {
				t.Fatal(v.Texts())
			}
			if err := v.Click(m.Text("discoverySearchAll")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if !v.HasText("klarkxy/DeepSeek-Bot") || !v.HasText(m.Text("discoveryKnown")+" 58") {
				t.Fatal(v.Texts())
			}
			if err := m.rediscover(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.inventory.Refresh = &api.WatchRefresh{RefreshID: "local", State: "complete"}
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.cfgForm.WatchOwners != "edited" || m.repoQuery != "deepseek" || m.inventoryFilter != inventoryAll || m.refreshProgress().State != "complete" {
				t.Fatal("refresh overwrote draft, search or selection")
			}
			seen := map[string]bool{}
			for _, d := range []discoveryRead{
				{inventory: api.WatchInventory{State: "loading"}},
				{inventory: api.WatchInventory{State: "complete"}},
				{inventory: api.WatchInventory{State: "partial"}},
				{inventory: api.WatchInventory{State: "failed"}},
				{inventory: api.WatchInventory{State: "partial", Summary: api.WatchSummary{Blocked: 22, InScope: 22}}},
				{inventory: api.WatchInventory{Paused: true}},
				{err: api.ErrNotRunning},
			} {
				label := m.discoveryState(d)
				if label == "" || seen[label] {
					t.Fatalf("ambiguous state %q", label)
				}
				seen[label] = true
			}
			for _, code := range []int{401, 403, 500} {
				f.watchErr = &api.Error{Status: code, Message: fmt.Sprintf("service %d", code)}
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				v.Frame()
				if !v.HasText(f.watchErr.Error()) || v.HasText(m.Text("discoveryLegacy")) || v.HasText(m.Text("discoveryEmpty")) {
					t.Fatal(v.Texts())
				}
			}
			f.watchErr = &api.Error{Status: 404, Message: "old service"}
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if !v.HasText(m.Text("discoveryLegacy")) || v.HasText(m.Text("discoveryRefresh")) {
				t.Fatal(v.Texts())
			}
		})
	}
}

func TestDiscovery_T21ModePreview(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"klarkxy"}
	f := &fakeClient{cfg: cfg, hasCfg: true, inventory: discoveryF58(false)}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.NewRepoName = "klarkxy/DeepSeek-Bot"
	if m.cfgForm.NewRepoMode != 0 || m.inheritedRepoReason(m.cfgForm.NewRepoName) != "fork" {
		t.Fatal("inherit preview must respect fork filtering")
	}
	m.cfgForm.NewRepoMode = 1
	if err := m.addRepoDraft(); err != nil {
		t.Fatal(err)
	}
	if got := m.cfgForm.Repos[0].EffectiveWatchMode(); got != store.RepoWatchExclude {
		t.Fatalf("watch mode %q", got)
	}
	m.undoMode(repoRows(m.cfgForm, nil)[0], "")
	if len(m.cfgForm.Repos) != 0 || f.saveCalls != 0 {
		t.Fatal("staged undo left a rule or saved")
	}
}

func TestWatchMayExpandRepoAutoPost(t *testing.T) {
	baseGlobalOff := store.DefaultConfig()
	baseGlobalOff.Watch.AutoPost = false
	baseGlobalOff.Watch.Owners = []string{"org"}
	baseGlobalOff.Repos = []store.RepoConfig{
		{Name: "org/a", WatchMode: store.RepoWatchInclude},
		{Name: "org/b", WatchMode: store.RepoWatchExclude, AutoPost: boolPtr(true)},
	}

	// Enabling repo auto_post while global is off requires confirmation.
	next := baseGlobalOff
	next.Repos = store.CloneRepos(baseGlobalOff.Repos)
	next.Repos[0].AutoPost = boolPtr(true)
	if !watchMayExpand(baseGlobalOff, next) {
		t.Fatal("turning repo auto_post on while global is off must require confirmation")
	}

	// Turning repo auto_post off while global is off does not require confirmation.
	next = baseGlobalOff
	next.Repos = store.CloneRepos(baseGlobalOff.Repos)
	next.Repos[1].AutoPost = nil
	if watchMayExpand(baseGlobalOff, next) {
		t.Fatal("turning repo auto_post off must not require confirmation")
	}

	// Expanding watch mode on an opt-in repo while global is off requires confirmation.
	next = baseGlobalOff
	next.Repos = store.CloneRepos(baseGlobalOff.Repos)
	next.Repos[1].SetWatchMode(store.RepoWatchInclude)
	if !watchMayExpand(baseGlobalOff, next) {
		t.Fatal("un-excluding an auto_post=true repo must require confirmation")
	}

	// Adding an owner that owns an auto_post=true repo requires confirmation, unrelated owner does not.
	baseOwner := store.DefaultConfig()
	baseOwner.Repos = []store.RepoConfig{{Name: "new-org/app", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)}}
	nextMatch := baseOwner
	nextMatch.Watch.Owners = []string{"new-org"}
	if !watchMayExpand(baseOwner, nextMatch) {
		t.Fatal("adding owner for auto_post=true repo must require confirmation")
	}
	nextOther := baseOwner
	nextOther.Watch.Owners = []string{"other-org"}
	if watchMayExpand(baseOwner, nextOther) {
		t.Fatal("adding unrelated owner while global auto_post is off should not require confirmation")
	}

	// Global on: turning repo auto_post off does not require confirmation, clearing explicit false does.
	baseGlobalOn := store.DefaultConfig()
	baseGlobalOn.Watch.AutoPost = true
	baseGlobalOn.Repos = []store.RepoConfig{
		{Name: "org/a", WatchMode: store.RepoWatchInclude},
		{Name: "org/b", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false)},
	}
	nextOptOut := baseGlobalOn
	nextOptOut.Repos = store.CloneRepos(baseGlobalOn.Repos)
	nextOptOut.Repos[0].AutoPost = boolPtr(false)
	if watchMayExpand(baseGlobalOn, nextOptOut) {
		t.Fatal("opting repo out of global auto_post must not require confirmation")
	}
	nextClearOptOut := baseGlobalOn
	nextClearOptOut.Repos = store.CloneRepos(baseGlobalOn.Repos)
	nextClearOptOut.Repos[1].AutoPost = nil
	if !watchMayExpand(baseGlobalOn, nextClearOptOut) {
		t.Fatal("clearing repo auto_post=false while global is on must require confirmation")
	}
}

func TestRepoAutoPostConfirmationDialogAndScopeDetails(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = false
	cfg.Watch.Owners = []string{"klarkxy"}
	f := &fakeClient{
		githubLogin: "reviewer[bot]",
		cfg:         cfg,
		hasCfg:      true,
		inventory:   discoveryF58(false),
		preview:     api.WatchPreview{RequiresConfirmation: true},
	}
	m := NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.Repos = []store.RepoConfig{
		{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(true)},
		{Name: "klarkxy/ds-dot", WatchMode: store.RepoWatchInclude, AutoPost: boolPtr(false)},
	}
	m.stageConfigEdit()

	m.saveForm()
	waitPhaseB(t, func() bool { return m.autoPostState().done })
	if f.saveCalls != 0 {
		t.Fatal("repo auto_post opt-in bypassed confirmation preview")
	}

	v := ui.NewTester(m.View, 900, 760)
	texts := strings.Join(v.Texts(), "\n")
	if !strings.Contains(texts, m.Text("repoAutoPostOnList")) || !strings.Contains(texts, "klarkxy/margo") {
		t.Fatalf("confirmation dialog missing repo opt-in list: %s", texts)
	}
	if !strings.Contains(texts, m.Text("repoAutoPostOffList")) || !strings.Contains(texts, "klarkxy/ds-dot") {
		t.Fatalf("confirmation dialog missing repo opt-out list: %s", texts)
	}

	m.enableAutoPost()
	waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
	if err := m.autoPostState().enableErr; err != nil {
		t.Fatalf("enableAutoPost failed: %v", err)
	}
	v.Frame()
	if m.confirmAutoPost != nil {
		t.Fatal("confirmation dialog did not close after saving repo-level auto_post with global off")
	}
	saved := f.cfgSnapshot()
	if saved.Watch.AutoPost || !saved.EffectiveAutoPost("klarkxy/margo") || saved.EffectiveAutoPost("klarkxy/ds-dot") {
		t.Fatalf("unexpected saved auto_post config: %+v", saved)
	}
}
