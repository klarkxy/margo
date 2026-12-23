package tray

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type watchConfirmation struct {
	cfg            store.Config
	revision       string
	editRev        uint64
	apply          bool
	preview        api.WatchPreview
	impact         repoImpact
	current, after []string
}

// Keep the local gate conservative even if the server has no inventory
// for a new owner yet. Turning auto-post off never needs a working preview.
func watchMayExpand(base, next store.Config) bool {
	return store.AutoPostMayExpand(base, next)
}

func (m *Model) prepareAutoPostConfirmation() func(context.Context) error {
	cfg := m.cfgBase
	cfg.Repos = store.CloneRepos(m.cfgBase.Repos)
	cfg.Routes = store.CloneRoutes(m.cfgBase.Routes)
	cfg.Watch.AutoPost = true
	return m.prepareWatchConfirmation(cfg, false)
}

func (m *Model) watchPreview(ctx context.Context, scope watchConfirmation) (watchConfirmation, error) {
	inv, err := m.client.WatchRepos(ctx)
	if err != nil {
		return scope, err
	}
	p, err := m.client.PreviewWatch(ctx, scope.cfg, scope.revision)
	if err != nil {
		return scope, err
	}
	if strings.TrimSpace(p.Login) == "" || !strings.EqualFold(p.Login, inv.Login) {
		return scope, errors.New(m.Text("cfgIdentityUnavailable"))
	}
	if p.InventoryVersion == "" || p.InventoryVersion != inv.InventoryVersion || p.Revision != scope.revision ||
		scope.revision == "" || inv.ConfigRevision != scope.revision {
		return scope, errors.New(m.Text("discoveryChanged"))
	}
	scope.preview = p
	if inv.Repos != nil {
		scope.current = []string{}
	}
	added := map[string]string{}
	for _, r := range inv.Repos {
		if r.InScope {
			scope.current = append(scope.current, r.Name)
			added[store.RepoKey(r.Name)] = r.Name
		}
	}
	if inv.Repos == nil || p.Added == nil || p.Removed == nil {
		return scope, nil
	}
	scope.after = []string{}
	for _, name := range p.Removed {
		delete(added, store.RepoKey(name))
	}
	for _, name := range p.Added {
		added[store.RepoKey(name)] = name
	}
	for _, name := range added {
		scope.after = append(scope.after, name)
	}
	slices.Sort(scope.after)
	return scope, nil
}

func (m *Model) prepareWatchConfirmation(cfg store.Config, apply bool) func(context.Context) error {
	if m.confirmReload || m.confirmAutoPost != nil {
		return nil
	}
	scope := watchConfirmation{cfg: cfg, revision: m.cfgRevision, editRev: m.cfgEditRev, apply: apply}
	if apply {
		scope.impact = m.changeImpact(m.pendingConfigFields())
		scope.impact[impactOther] = nil
		for _, rows := range scope.impact {
			for i := range rows {
				rows[i].undo = nil
				if rows[i].field == "watch.owners" {
					rows[i].note = ""
				}
			}
		}
	} else {
		scope.impact[impactPublish] = []impactRow{{
			field: "watch.auto_post",
			draftChange: draftChange{object: m.Text("impactDefault"), title: m.Text("cfgAutoPost"),
				from: m.Text("cfgOff"), to: m.Text("cfgOn")},
		}}
	}
	confirmation := &autoPostConfirmation{scope: scope}
	m.confirmAutoPost = confirmation
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
		defer cancel()
		result, err := m.watchPreview(ctx, scope)
		m.mu.Lock()
		defer m.mu.Unlock()
		confirmation.scope = result
		confirmation.login = result.preview.Login
		confirmation.previewErr = err
		confirmation.done = true
		return err
	}
}

func sameWatchConfirmationScope(a, b api.WatchPreview) bool {
	return a.Revision == b.Revision &&
		a.InventoryVersion == b.InventoryVersion &&
		strings.EqualFold(a.Login, b.Login) &&
		slices.Equal(a.Added, b.Added) &&
		slices.Equal(a.Removed, b.Removed) &&
		slices.Equal(a.UnknownOwners, b.UnknownOwners) &&
		slices.Equal(a.PolicyChanges, b.PolicyChanges) &&
		a.RequiresConfirmation == b.RequiresConfirmation
}

func (m *Model) enableAutoPost() {
	state := m.autoPostState()
	if !state.done || state.enabling || state.enableDone {
		return
	}
	confirmation := m.confirmAutoPost
	scope := state.scope
	var err error
	switch {
	case m.cfgRecovery && !scope.apply:
		err = errors.New(m.Text("cfgAutoPostRecovery"))
	case m.cfgDirty && !scope.apply || m.configSaveInFlight():
		err = errors.New(m.Text("cfgAutoPostApplyFirst"))
	case state.previewErr != nil:
		err = state.previewErr
	case state.login == "" || scope.editRev != m.cfgEditRev || scope.revision != m.cfgRevision:
		err = errors.New(m.Text("discoveryChanged"))
	}
	m.mu.Lock()
	confirmation.enableErr = err
	confirmation.enabling = err == nil
	confirmation.enableDone = err != nil
	m.mu.Unlock()
	if err != nil {
		return
	}

	// Recheck under cfgOpMu immediately before the revision-guarded PUT.
	// Only immutable copies cross the goroutine boundary.
	guard := func(ctx context.Context, expected string) error {
		// Keep the existing live identity check separate from the read-only preview.
		login, err := m.client.GitHubIdentity(ctx)
		if err != nil || !strings.EqualFold(login, scope.preview.Login) {
			return errors.New(m.Text("cfgIdentityUnavailable"))
		}
		next, err := m.watchPreview(ctx, watchConfirmation{cfg: scope.cfg, revision: expected})
		if err != nil {
			return err
		}
		if expected != scope.revision || !sameWatchConfirmationScope(next.preview, scope.preview) || !reflect.DeepEqual(next.current, scope.current) || !reflect.DeepEqual(next.after, scope.after) {
			return errors.New(m.Text("discoveryChanged"))
		}
		return nil
	}
	save := m.prepareConfigSaveChecked(scope.cfg, scope.revision, scope.apply, guard)
	m.Run(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := save(ctx)
		m.mu.Lock()
		confirmation.enabling = false
		confirmation.enableDone = true
		confirmation.enableErr = err
		m.mu.Unlock()
		return err
	})
}

func (m *Model) scopeDetails(c *ui.Context, scope watchConfirmation) {
	colors := pal(c)
	cfg := scope.cfg
	routes := store.EffectiveRoutes(cfg)
	count := func(names []string) string {
		if names == nil {
			return m.Text("impactUnknown")
		}
		return fmt.Sprint(len(names))
	}
	list := func(key string, names []string) {
		if names == nil && key != "cfgOwners" {
			ui.Text(c, m.Text(key)+" · "+m.Text("impactUnknown")).FillWidth().FontSize(13).TextColor(colors.Warning)
			return
		}
		ui.Text(c, fmt.Sprintf("%s (%d): %s", m.Text(key), len(names), orDefault(strings.Join(names, ", "), m.Text("cfgScopeNone")))).FillWidth().FontSize(13).TextColor(colors.Text)
	}

	var autoPostOn, autoPostOff, ruleAutoPostOn, ruleAutoPostOff []string
	ruleSummaries := []string{}
	for _, r := range cfg.Repos {
		if r.AutoPost == nil {
			continue
		}
		name := strings.TrimSpace(r.Name)
		if name == "" {
			continue
		}
		if *r.AutoPost {
			autoPostOn = append(autoPostOn, name)
		} else {
			autoPostOff = append(autoPostOff, name)
		}
	}
	for i, r := range routes {
		label := strings.TrimSpace(r.Name)
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
		}
		if r.Action != "" {
			ruleSummaries = append(ruleSummaries, fmt.Sprintf("#%d %s (%s)", i+1, label, m.ruleActionLabel(r.Action)))
		}
		if r.AutoPost != nil {
			if *r.AutoPost {
				ruleAutoPostOn = append(ruleAutoPostOn, fmt.Sprintf("#%d %s", i+1, label))
			} else {
				ruleAutoPostOff = append(ruleAutoPostOff, fmt.Sprintf("#%d %s", i+1, label))
			}
		}
	}
	sortNames := func(names []string) {
		slices.SortFunc(names, func(a, b string) int {
			return strings.Compare(strings.ToLower(a), strings.ToLower(b))
		})
	}
	sortNames(autoPostOn)
	sortNames(autoPostOff)

	ui.Column(c).FillWidth().Gap(6).Children(func() {
		p := scope.preview
		ui.Text(c, fmt.Sprintf(m.Text("impactCounts"), count(p.Added), count(p.Removed))).FillWidth().Bold().TextColor(colors.Text)
		if len(p.UnknownOwners) > 0 {
			ui.Text(c, m.Text("discoveryUnknownOwners")+" · "+strings.Join(p.UnknownOwners, ", ")+" · "+m.Text("impactDiscover")).FillWidth().TextColor(colors.Warning)
		} else if p.UnknownOwners == nil {
			list("discoveryUnknownOwners", nil)
		}
		m.renderImpact(c, scope.impact, false)
		ui.Text(c, m.Text("discoveryScopeImpact")).FillWidth().FontSize(12).TextColor(colors.TextMuted)
		ui.Text(c, m.Text("cfgAutoPostWarning")).FillWidth().TextColor(colors.Text)
		list("ruleActiveSummary", ruleSummaries)
		if len(ruleAutoPostOn) > 0 {
			list("ruleAutoPostOnList", ruleAutoPostOn)
		}
		if len(ruleAutoPostOff) > 0 {
			list("ruleAutoPostOffList", ruleAutoPostOff)
		}
		list("cfgOwners", cfg.Watch.Owners)
		if len(cfg.Watch.Owners) > 0 {
			ui.Text(c, m.Text("cfgAutoPostDiscovered")).TextColor(colors.Text)
		}
		if len(autoPostOn) > 0 {
			list("repoAutoPostOnList", autoPostOn)
		}
		if len(autoPostOff) > 0 {
			list("repoAutoPostOffList", autoPostOff)
		}
		list("discoveryAdded", scope.preview.Added)
		list("discoveryRemoved", scope.preview.Removed)
		list("discoveryCurrent", scope.current)
		list("discoveryAfter", scope.after)
	})
}
