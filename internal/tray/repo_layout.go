package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

// Keep disclosure and shortcut callers on the same single selection.
func (m *Model) selectRepoLocked(key string) {
	if m.repoSelection == key {
		return
	}
	delete(m.expanded, "inventory:"+m.repoSelection)
	m.repoSelection = key
	m.repoDetailScroll = ui.ScrollState{}
	if key != "" {
		if m.expanded == nil {
			m.expanded = make(map[string]bool)
		}
		m.expanded["inventory:"+key] = true
	}
}

func (m *Model) repoListRows(c *ui.Context, pal palette, rows []repoRow) {
	for _, row := range rows {
		m.inventoryRowShell(c, pal, row.Name, func() {
			ui.Column(c).FillWidth().Gap(2).Children(func() {
				ui.Text(c, row.Name).FontSize(13).Bold().TextColor(pal.Text).MaxLines(1).Ellipsis("...")
				label := m.Text("repoUnconfirmed")
				switch {
				case row.Preview:
					label = m.Text("repoPreview")
				case row.Status == repoRowWatchedByOwner:
					label = fmt.Sprintf(m.Text("repoStatusOwner"), row.Owner)
				case row.Status == repoRowWatchedAlways:
					label = m.Text("repoStatusAlways")
				case row.Status == repoRowExcluded:
					label = m.Text("repoStatusExcluded")
				}
				ui.Text(c, label).FontSize(12).TextColor(pal.TextMuted)
				if row.Observed > 0 {
					ui.Text(c, fmt.Sprintf(m.Text("repoObserved"), row.Observed)).FontSize(12).TextColor(pal.TextMuted)
				} else if row.Watched {
					ui.Text(c, m.Text("repoUnconfirmed")).FontSize(12).TextColor(pal.TextMuted)
				}
			})
		})
	}
}

// Resolve against this frame's snapshot. A sorted or filtered position is
// never a config index, and a failed read cannot supply live scan facts.
func (m *Model) selectedRepoRow(d discoveryRead, legacy []repoRow) (repoRow, *api.WatchRepo) {
	key := m.repoSelection
	if key == "" || !strings.Contains(key, store.RepoKey(m.repoQuery)) {
		return repoRow{}, nil
	}
	if d.err == nil {
		for i := range d.inventory.Repos {
			r := &d.inventory.Repos[i]
			if store.RepoKey(r.Name) != key {
				continue
			}
			if selectInventory([]api.WatchRepo{*r}, m.inventoryFilter, "").filtered == 0 {
				return repoRow{}, nil
			}
			rows := repoRows(m.cfgForm, []string{r.Name})
			for _, row := range rows {
				if store.RepoKey(row.Name) == key {
					row.Inventory = true
					return row, r
				}
			}
		}
	}
	if !missingWatchRoute(d.err) {
		legacy = repoRows(m.cfgForm, nil)
	}
	for _, row := range legacy {
		if store.RepoKey(row.Name) == key && (d.err != nil || stagedMatches(row, m.inventoryFilter)) {
			row.Preview = row.Preview || d.err == nil
			return row, nil
		}
	}
	return repoRow{}, nil
}

func (m *Model) repoPanes(c *ui.Context, pal palette, d discoveryRead, legacy []repoRow, access []gh.RepoAccess, canSave bool, list func(bool), showConfigState func()) {
	row, live := m.selectedRepoRow(d, legacy)
	key := m.repoSelection
	if key != "" && row.Name == "" && (missingWatchRoute(d.err) || d.err == nil && !d.updating && d.inventory.State == "complete") {
		if found, _ := m.repoTarget(key, d, legacy); !found {
			m.SetExpanded("inventory:"+key, false)
		}
	}
	width, _ := c.Size()
	wide := width >= inventoryFullWidth
	ui.Row(c).Fill().Grow(1).MinHeight(0).Background(pal.Canvas).Children(func() {
		if row.Name == "" || wide {
			pane := ui.Scroll(c).Key("repos:list").FillHeight().MinHeight(0)
			pane.TrackScroll(&m.repoScroll)
			if row.Name == "" {
				pane.Grow(1).MinWidth(0)
			} else {
				pane.Width(380).Shrink(0).BorderWidth(0, 1, 0, 0).BorderColor(pal.Border)
			}
			pane.Children(func() { list(row.Name != "") })
		}
		if row.Name == "" || key != m.repoSelection {
			return
		}
		ui.Column(c).FillHeight().Grow(1).MinWidth(0).Children(func() {
			if !wide {
				ui.Row(c).FillWidth().Padding(6, 12, 0, 12).Shrink(0).Children(func() {
					if uiButtonSmall(c, m.Text("repoBackToList"), btnSecondary).Clicked() {
						m.SetExpanded("inventory:"+key, false)
					}
				})
			}
			scroll := ui.Scroll(c).Key("repos:detail:" + key).Fill().Grow(1).MinHeight(0)
			scroll.TrackScroll(&m.repoDetailScroll)
			scroll.Children(func() {
				if !wide {
					showConfigState()
					if d.err == nil && d.inventory.ConfigRevision != "" && d.inventory.ConfigRevision != m.cfgRevision {
						ui.Text(c, m.Text("discoverySync")).FontSize(13).TextColor(pal.Accent)
					}
				}
				ui.Column(c).FillWidth().Padding(14, 16, 24, 16).Gap(10).IgnoreInput(!canSave).AccessDisabled(!canSave).Children(func() {
					if !wide && d.err != nil {
						ui.Text(c, m.discoveryState(d)).FontSize(12).TextColor(pal.Warning)
					}
					i := slices.IndexFunc(access, func(a gh.RepoAccess) bool { return d.inventory.Login != "" && store.RepoKey(a.Repo) == key })
					accessBlocked := i >= 0 && access[i].Blocked
					if live == nil {
						fallback := fallbackOverviewRow(row, missingWatchRoute(d.err))
						if i >= 0 {
							fallback.ReadPulls = string(access[i].ReadPulls)
							fallback.WriteReview = string(access[i].WriteReview)
						}
						m.repoOverview(c, pal, fallback, row, d.inventory, accessBlocked)
					} else {
						r := *live
						if i >= 0 {
							if noAccessOrPending(access[i].ReadPulls) {
								r.ReadPulls = string(access[i].ReadPulls)
							}
							if noAccessOrPending(access[i].WriteReview) {
								r.WriteReview = string(access[i].WriteReview)
							}
						}
						m.repoOverview(c, pal, r, row, d.inventory, accessBlocked)
					}
					if i >= 0 && repoAccessActionable(access[i]) {
						m.repoAccessPanel(c, access[i:i+1])
					} else if live != nil && d.inventory.Login != "" && repoHasAccessIssue(*live) {
						kind := inviteHelperNoAccess
						if repoHasPendingInvite(*live) {
							kind = inviteHelperPending
						}
						m.repoInviteHelper(c, pal, live.Name, d.inventory.Login, kind)
					}
					if live != nil && len(row.ConfigIndices) < 2 {
						if !live.InScope && row.Mode == store.RepoWatchInherit && uiButtonSmall(c, m.Text("discoverySetAlways"), btnSecondary).Clicked() {
							m.applyRepoWatchMode(m.ensureRepoConfig(row), 1)
						}
						if m.cfgDirty && d.inventory.ConfigRevision == m.cfgRevision && row.Mode != live.WatchMode && live.WatchMode != "" && uiButtonSmall(c, m.Text("discoveryUndo"), btnSecondary).Clicked() {
							m.undoMode(row, live.WatchMode)
						}
					}
					row.Inventory = true
					if edit := m.repoEditor(c, pal, row); edit != nil {
						edit()
					}
				})
			})
		})
	})
}
