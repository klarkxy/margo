package tray

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type repoOverviewPolicy struct {
	mode, scope, destination             string
	roles                                string
	empty, excluded, autoPost, inherited bool
}

func (m *Model) overviewPolicy(name string, cfg store.Config) repoOverviewPolicy {
	mode := store.RepoWatchInherit
	repo := store.FindRepo(cfg, name)
	if repo != nil {
		mode = repo.EffectiveWatchMode()
	}
	destination := m.Text("overviewLocal")
	autoPost := cfg.EffectiveAutoPost(name)
	if autoPost {
		destination = m.Text("overviewGitHub")
	}
	roles := cfg.Watch.Authors
	if roles == nil {
		roles = store.DefaultWatchAuthors()
	}
	roleKeys := map[string]string{
		"OWNER": "roleOwner", "MEMBER": "roleMember", "COLLABORATOR": "roleCollab",
		"CONTRIBUTOR": "roleContrib", "FIRST_TIME_CONTRIBUTOR": "roleFirstContrib",
		"FIRST_TIMER": "roleFirstTimer", "NONE": "roleNone",
	}
	var labels []string
	for _, role := range roles {
		key := roleKeys[strings.ToUpper(strings.TrimSpace(role))]
		if key == "" {
			key = "overviewInvalidRole"
		}
		labels = append(labels, m.Text(key))
	}
	scope := m.Text("repoRolesEmpty")
	if len(labels) > 0 {
		who := []string{"whoMine", "whoReq", "whoAll"}[indexOfStr(whoValues, cfg.Watch.Who)]
		scope = m.Text(who) + " · " + fmt.Sprintf(m.Text("overviewRoles"), len(labels))
		if cfg.Watch.Authors == nil {
			scope = m.Text(who) + " · " + m.Text("overviewTeam")
		} else if len(labels) == 1 {
			scope = m.Text(who) + " · " + labels[0]
		}
	}
	return repoOverviewPolicy{
		empty: len(labels) == 0, excluded: mode == store.RepoWatchExclude,
		mode: m.modeLabel(mode), scope: scope, roles: strings.Join(labels, ", "),
		destination: destination, autoPost: autoPost, inherited: repo == nil || repo.AutoPost == nil,
	}
}

func (m *Model) legacyOverview(c *ui.Context, pal palette, row repoRow) {
	r := api.WatchRepo{Name: row.Name, InScope: row.Watched, Scan: "legacy", Sources: []string{"config"}}
	if row.Status == repoRowWatchedByOwner {
		r.Sources = []string{"owner"}
	}
	if row.Preview || !missingWatchRoute(m.discoverySnapshot().err) {
		r.Scan = "pending_discovery"
		r.InScope = false
	}
	m.repoOverview(c, pal, r, row, api.WatchInventory{}, false)
}

func (m *Model) repoOverview(c *ui.Context, pal palette, r api.WatchRepo, row repoRow, inv api.WatchInventory, accessBlocked bool) {
	current := m.overviewPolicy(r.Name, m.cfgBase)
	if r.WatchMode != "" {
		current.mode = m.modeLabel(r.WatchMode)
	}
	after := current
	if m.cfgDirty {
		f := m.cfgForm
		draft := store.Config{Repos: f.Repos, Watch: f.repoWatchConfig()}
		draft.Watch.Who = whoValues[f.WatchWhoIdx]
		if !f.usesDefaultAuthors() {
			draft.Watch.Authors = append([]string{}, splitCSV(f.WatchAuthors)...)
		}
		draft.Watch.AutoPost = f.WatchAutoPost
		after = m.overviewPolicy(r.Name, draft)
		if current.scope == after.scope && current.roles != after.roles {
			current.scope += " · " + current.roles
			after.scope += " · " + after.roles
		}
		if len(row.ConfigIndices) > 1 {
			after.mode = m.Text("discovery_config_conflict")
		}
	}
	if inv.Login == "" {
		r.ReadPulls, r.WriteReview = "", ""
	}
	writeDenied := r.WriteReview == "no_access" || r.WriteReview == "pending_invitation"
	blocked := accessBlocked || inv.Login == "" || scanDenied(r) || inv.Paused || inv.State == "paused" || r.AutoHoldReason != "" || writeDenied
	qualify := func(p *repoOverviewPolicy, excluded bool) {
		if current.inherited != after.inherited && p.inherited {
			p.destination = fmt.Sprintf(m.Text("repoPostGlobal"), p.destination)
		}
		if blocked || excluded || p.empty {
			p.destination = m.Text("overviewInactive") + " · " + p.destination
		}
	}
	qualify(&current, !r.InScope)
	qualify(&after, (m.cfgDirty && after.excluded) || (!r.InScope && after.mode == current.mode))
	state := m.Text("discoveryWatched")
	if !r.InScope {
		state = m.Text("discoveryExcluded")
		if r.ScopeReason != "" {
			state += " · " + m.discoveryLabel(r.ScopeReason)
		} else if r.Scan == "pending_discovery" || r.Scan == "legacy" && row.Mode != store.RepoWatchExclude {
			state = m.Text("overviewUnknown")
		}
	}
	ui.Text(c, r.Name).FillWidth().FontSize(16).Bold().TextColor(pal.Text).Tooltip(r.Name)
	ui.Text(c, state+" · "+m.inventorySourceLabel(r)).FontSize(12).TextColor(pal.TextMuted)
	warn := func(text string) { ui.Text(c, text).FontSize(12).TextColor(pal.Danger) }
	if inv.Paused || inv.State == "paused" {
		warn(m.Text("discoveryPaused"))
	}
	if scanDenied(r) {
		warn(m.Text("overviewReadDenied"))
	} else if r.AutoHoldReason != "" {
		warn(m.Text("discoveryHeld") + " · " + m.discoveryLabel(r.AutoHoldReason))
	}
	if writeDenied {
		warn(m.Text("overviewWriteDenied"))
	}
	if r.ErrorCode != nil {
		warn(m.discoveryReadError(*r.ErrorCode))
	}
	fact := func(key, live, draft string) {
		text := m.Text(key) + "   " + live
		if live != draft {
			text = m.Text(key) + "   " + m.Text("discoveryCurrent") + " · " + live + "\n" + m.Text("discoveryAfter") + " · " + draft
		}
		ui.Text(c, text).FillWidth().FontSize(13).TextColor(pal.Text)
	}
	fact("overviewMode", current.mode, after.mode)
	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Children(func() { fact("overviewScope", current.scope, after.scope) })
		if uiButtonSmall(c, m.Text("pickerEditScope"), btnSecondary).Clicked() {
			m.openRepoSettings(r.Name, reposScope)
		}
	})
	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Children(func() { fact("overviewDestination", current.destination, after.destination) })
		if uiButtonSmall(c, m.Text("pickerEditRoutes"), btnSecondary).Clicked() {
			m.openRepoSettings(r.Name, reposRoutes)
		}
	})
	if !r.InScope && r.Scan != "pending_discovery" {
		ui.Text(c, m.Text("repoPostRetained")).FontSize(12).TextColor(pal.TextMuted)
	}
	ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
		permission := m.Text("setupIdentityPending")
		if inv.Login != "" {
			permission = fmt.Sprintf(m.Text("repoAccessOperations"), m.Text("repoAccess_"+orDefault(r.ReadPulls, "undetermined")), m.Text("repoAccess_"+orDefault(r.WriteReview, "undetermined")))
			if current.autoPost && r.ReadPulls == "available" && !writeDenied && r.WriteReview != "available" {
				permission = m.Text("repoPostUnknown")
			}
			permission = "@" + inv.Login + " · " + permission
		}
		ui.Text(c, permission).FontSize(12).TextColor(pal.TextMuted)
		if inv.Login == "" || scanDenied(r) || writeDenied {
			if uiButtonSmall(c, m.Text("repoPostAccount"), btnSecondary).Clicked() {
				m.JumpToPublishSettings()
			}
		}
	})
	if r.Scan == "legacy" || r.Scan == "pending_discovery" {
		label := m.Text("repoUnconfirmed")
		if r.Scan == "pending_discovery" {
			label = m.Text("discovery_pending_discovery")
		}
		ui.Text(c, m.Text("discoveryColOpen")+" — · "+label).FontSize(12).TextColor(pal.TextMuted)
		return
	}
	status := m.scanStatusLabel(r)
	if scanDenied(r) || !r.InScope {
		status = m.discoveryLabel("not_attempted") + m.historicalOpenPRs(r)
		if scanDenied(r) {
			status = m.Text("discovery_blocked") + m.historicalOpenPRs(r)
		}
	}
	key := "scan:" + store.RepoKey(r.Name)
	open := m.IsExpanded(key)
	ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
		ui.Text(c, m.Text("discoveryColOpen")+" "+m.openPRCountLabel(r)+" · "+status).FontSize(12).TextColor(pal.TextMuted)
		if uiDisclosure(c, m.Text("overviewDiagnostics"), open).Clicked() {
			m.SetExpanded(key, !open)
		}
		if issueRepo(r) && uiButtonSmall(c, m.Text("discoveryRefresh"), btnSecondary).Clicked() {
			m.Run(m.rediscover)
		}
	})
	if open {
		m.inventoryDetails(c, pal, r)
	}
}
