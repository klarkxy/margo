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
	if !next.AnyAutoPostEnabled() {
		return false
	}
	a, ae := store.ResolveWatch(base)
	b, be := store.ResolveWatch(next)
	// Narrowing from all to mine/requested is not an expansion; the server
	// PreviewWatch uses the same monotonic rule.
	if ae != nil || be != nil || a.Who != b.Who && a.Who != "all" || !strings.EqualFold(base.GitHub.User, next.GitHub.User) {
		return true
	}
	for _, role := range b.Authors {
		if !slices.Contains(a.Authors, role) {
			return true
		}
	}
	for _, r := range next.Repos {
		if r.AutoPost != nil && *r.AutoPost && !base.EffectiveAutoPost(r.Name) {
			return true
		}
	}
	modes := func(repos []store.RepoConfig) map[string]string {
		result := map[string]string{}
		for _, r := range repos {
			key := store.RepoKey(r.Name)
			if key == "" {
				continue
			}
			if _, duplicate := result[key]; duplicate {
				return nil
			}
			result[key] = r.EffectiveWatchMode()
		}
		return result
	}
	was, now := modes(base.Repos), modes(next.Repos)
	if was == nil || now == nil {
		return true
	}
	if next.Watch.AutoPost {
		if !base.Watch.AutoPost {
			return true
		}
		for _, owner := range next.Watch.Owners {
			if !base.Watch.HasOwner(owner) {
				return true
			}
		}
		for _, r := range base.Repos {
			if r.AutoPost != nil && !*r.AutoPost && next.EffectiveAutoPost(r.Name) {
				return true
			}
		}
		for key, mode := range was {
			if mode == store.RepoWatchExclude && now[key] != mode {
				return true
			}
		}
		for key, mode := range now {
			if mode == store.RepoWatchInclude && was[key] != mode {
				return true
			}
		}
		return false
	}
	for _, r := range next.Repos {
		if r.AutoPost == nil || !*r.AutoPost {
			continue
		}
		key := store.RepoKey(r.Name)
		if key == "" {
			continue
		}
		if (was[key] == store.RepoWatchExclude && now[key] != store.RepoWatchExclude) ||
			(now[key] == store.RepoWatchInclude && was[key] != store.RepoWatchInclude) {
			return true
		}
		if owner, _, ok := strings.Cut(strings.TrimSpace(r.Name), "/"); ok &&
			next.Watch.HasOwner(owner) && !base.Watch.HasOwner(owner) {
			return true
		}
	}
	return false
}

func (m *Model) prepareAutoPostConfirmation() func(context.Context) error {
	cfg := m.cfgBase
	cfg.Repos = store.CloneRepos(m.cfgBase.Repos)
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
		if expected != scope.revision || !reflect.DeepEqual(next.preview, scope.preview) || !reflect.DeepEqual(next.current, scope.current) || !reflect.DeepEqual(next.after, scope.after) {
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
	settings, _ := store.ResolveWatch(cfg)
	who := map[string]string{"mine": "whoMine", "requested": "whoReq", "all": "discoveryAllAuthors"}
	count := func(names []string) string {
		if names == nil {
			return m.Text("impactUnknown")
		}
		return fmt.Sprint(len(names))
	}
	list := func(key string, names []string) {
		if names == nil && key != "cfgOwners" && key != "cfgAuthors" {
			ui.Text(c, m.Text(key)+" · "+m.Text("impactUnknown")).FillWidth().FontSize(13).TextColor(colors.Warning)
			return
		}
		ui.Text(c, fmt.Sprintf("%s (%d): %s", m.Text(key), len(names), orDefault(strings.Join(names, ", "), m.Text("cfgScopeNone")))).FillWidth().FontSize(13).TextColor(colors.Text)
	}

	var autoPostOn, autoPostOff []string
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
		ui.Text(c, m.Text("cfgWho")+": "+m.Text(who[settings.Who])).TextColor(colors.Text)
		list("cfgAuthors", settings.Authors)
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
