package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type discoverySource struct {
	name     string
	status   api.WatchOwner
	affected *int
}

func (m *Model) discoverySources(owners []string, d discoveryRead) []discoverySource {
	inv := d.inventory
	byName := make(map[string]api.WatchOwner)
	counts := make(map[string]int)
	current := d.err == nil && inv.Login != "" && inv.ConfigRevision == m.cfgRevision
	if current {
		for _, o := range inv.Owners {
			byName[strings.ToLower(o.Name)] = o
		}
	}
	known := current && inv.ConfigRevision != "" && inv.State == "complete" && slices.EqualFunc(m.cfgForm.Repos, m.cfgBase.Repos, store.EqualRepoConfig)
	if known {
		explicit := make(map[string]bool)
		for _, repo := range m.cfgBase.Repos {
			explicit[store.RepoKey(repo.Name)] = true
		}
		for _, r := range inv.Repos {
			if r.InScope && r.WatchMode == "" && !explicit[store.RepoKey(r.Name)] {
				owner, _, _ := strings.Cut(store.RepoKey(r.Name), "/")
				counts[owner]++
			}
		}
	}
	rows := make([]discoverySource, 0, len(owners))
	for _, name := range owners {
		key := strings.ToLower(name)
		row := discoverySource{name: name}
		if !m.cfgBase.Watch.HasOwner(name) {
			row.status.State = "draft"
		} else if o, ok := byName[key]; ok {
			row.status = o
			if known && o.State == "complete" && o.Persistence != "failed" && len(o.Errors) == 0 {
				n := counts[key]
				row.affected = &n
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func (m *Model) rulesOnlyMatchSelf() bool {
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		cfg = m.cfgBase
	}
	routes := store.EffectiveRoutes(cfg)
	hasReview := false
	for _, r := range routes {
		if r.Action != store.RouteActionReview {
			continue
		}
		hasReview = true
		if len(r.Who) == 0 {
			return false
		}
		hasMe := false
		for _, raw := range r.Who {
			if strings.HasPrefix(raw, "!") {
				continue
			}
			if raw != store.RouteWhoMe {
				return false
			}
			hasMe = true
		}
		if !hasMe {
			return false
		}
	}
	return hasReview
}

func (m *Model) ownerPanel(c *ui.Context, pal palette, d discoveryRead) {
	inv := d.inventory
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		if d.err == nil && inv.Login != "" {
			ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), "@"+inv.Login)).FontSize(14).Bold().TextColor(pal.Text)
			ui.Text(c, m.Text("sourceIdentity")).FontSize(12).TextColor(pal.TextMuted)
			if m.rulesOnlyMatchSelf() && strings.HasSuffix(strings.ToLower(inv.Login), "[bot]") {
				ui.Text(c, m.Text("discoveryBot")).TextColor(pal.Danger)
			}
		} else if d.err == nil && inv.State != "" && inv.State != "loading" {
			ui.Text(c, m.Text("sourceLogin")).FontSize(13).TextColor(pal.Danger)
		}
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			if !missingWatchRoute(d.err) && uiButtonSmall(c, m.Text("discoveryRefresh"), btnSecondary).Clicked() {
				m.Run(m.rediscover)
			}
			color := pal.TextMuted
			if d.err != nil || inv.State == "failed" || inv.State == "partial" {
				color = pal.Danger
			}
			ui.Text(c, m.discoveryState(d)).FontSize(12).TextColor(color)
			if progress := m.refreshProgress(); progress.RefreshID != "" {
				ui.Text(c, m.discoveryLabel(progress.State)).FontSize(12).TextColor(pal.Accent)
			}
		})
		if inv.ConfigRevision != "" && inv.ConfigRevision != m.cfgRevision {
			ui.Text(c, m.Text("discoverySync")).FontSize(12).TextColor(pal.Accent)
		}
		ui.Text(c, m.Text("sourceApply")).FontSize(12).TextColor(pal.TextMuted)
	})
}

func (m *Model) sourceList(c *ui.Context, pal palette, d discoveryRead) {
	owners, _, err := parseWatchOwners(m.cfgForm.WatchOwners)
	if len(owners) == 0 {
		if err == nil {
			ui.Text(c, m.Text("sourceEmpty")).FontSize(13).TextColor(pal.Text)
			if uiButtonSmall(c, m.Text("manualAddToggle"), btnSecondary).Clicked() {
				m.openRepositoryPicker()
			}
		}
		return
	}
	ui.Text(c, m.Text("sourceImpact")).FontSize(12).TextColor(pal.TextMuted)
	for i, row := range m.discoverySources(owners, d) {
		ui.Row(c).Key("source:"+strings.ToLower(row.name)).FillWidth().Gap(8).Padding(6, 0, 6, 0).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(3).Children(func() {
				o := row.status
				label := m.Text("discovery_pending_discovery")
				if o.State == "draft" {
					label = m.Text("sourceDraft")
				} else if o.State != "" {
					label = m.discoveryLabel(o.State)
				}
				ui.Text(c, row.name).FontSize(13).Bold().TextColor(pal.Text)
				ui.Text(c, label).FontSize(12).TextColor(pal.TextMuted)
				if o.LastCompleteAt != nil {
					ui.Text(c, fmt.Sprintf(m.Text("sourceLast"), watchTime(o.LastCompleteAt))).FontSize(12).TextColor(pal.TextMuted)
				}
				if row.affected != nil {
					ui.Text(c, fmt.Sprintf(m.Text("sourceCount"), *row.affected)).FontSize(12).TextColor(pal.TextMuted)
				}
				if o.Persistence == "failed" {
					ui.Text(c, m.Text("discovery_persistence_failed")).FontSize(12).TextColor(pal.Danger)
				}
				for _, code := range o.Errors {
					ui.Text(c, m.discoveryReadError(code)).FontSize(12).TextColor(pal.Danger)
				}
			})
			if uiButtonSmall(c, m.Text("sourceRemove"), btnSecondary).Disabled(err != nil).Clicked() {
				m.cfgForm.WatchOwners = strings.Join(slices.Delete(owners, i, i+1), ", ")
				m.cfgForm.ConfirmOwnerRepair = false
				m.stageConfigEdit()
			}
		})
	}
}
