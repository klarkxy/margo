package tray

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type impactDomain int

const (
	impactRepos impactDomain = iota
	impactPR
	impactPublish
	impactOther
)

var impactTitles = [...]string{"impactRepos", "impactPR", "impactPublish", "impactOther"}

type impactRow struct {
	draftChange
	field, note string
}

type repoImpact [len(impactTitles)][]impactRow

func (m *Model) changeImpact(fields []string) repoImpact {
	base := newConfigForm(m.cfgBase)
	draft := &m.cfgForm
	var groups repoImpact
	for _, field := range fields {
		change := m.configChange(field, &base)
		domain, note := impactOther, ""
		switch field {
		case "watch.owners":
			domain = impactRepos
			owners, _, err := parseWatchOwners(draft.WatchOwners)
			if err == nil && slices.ContainsFunc(owners, func(owner string) bool { return !m.cfgBase.Watch.HasOwner(owner) }) {
				note = m.Text("impactDiscover")
			}
		case "routes":
			domain = impactPR
			change.object = m.Text("routesTab")
		case "watch.who", "watch.authors", "watch.wait_for_checks":
			domain = impactPR
			change.object = m.Text("repoScopeGlobal")
			if field == "watch.authors" {
				if draft.allAuthorsSelected() {
					change.to = m.Text("pickerAllRoles")
				}
				roles, invalid := parseAuthorRoles(draft.WatchAuthors)
				if invalid == "" && len(roles) == 0 {
					note = m.Text("impactNoAuthors")
				} else if invalid == "" {
					var added []string
					for _, role := range roles {
						if !hasCSVRole(base.WatchAuthors, role) {
							added = append(added, m.roleLabel(role))
						}
					}
					if len(added) > 0 {
						note = fmt.Sprintf(m.Text("impactMoreAuthors"), strings.Join(added, m.Text("pickerRoleSep")))
					}
				}
			}
		case "watch.auto_post", "inline_min_severity":
			domain = impactPublish
			change.object = m.Text("impactDefault")
		default:
			if strings.HasPrefix(field, "labels.") {
				domain = impactPublish
				change.object = m.Text("repoScopeGlobal")
			}
			if strings.HasPrefix(field, "repos.") && strings.Contains(change.object, "/") {
				name := store.RepoKey(change.object)
				part := strings.TrimPrefix(field, "repos."+name)
				if part == "." {
					part = ""
				}
				lookup := func(rows []store.RepoConfig) store.RepoConfig {
					for _, r := range rows {
						if store.RepoKey(r.Name) == name {
							return r
						}
					}
					return store.RepoConfig{}
				}
				old, next := lookup(base.Repos), lookup(draft.Repos)
				if part == ".watch" || part == "" && old.EffectiveWatchMode() != next.EffectiveWatchMode() {
					domain = impactRepos
					change.title = m.Text("repoWatchMode")
					change.from, change.to = m.modeLabel(old.EffectiveWatchMode()), m.modeLabel(next.EffectiveWatchMode())
				}
				if part == "" && old.InlineMinSeverity != next.InlineMinSeverity {
					if domain == impactRepos {
						groups[impactRepos] = append(groups[impactRepos], impactRow{change, field, ""})
						change.undo = nil
					}
					domain = impactPublish
					severity := func(value string, index int) string {
						if value != "" {
							return m.inlineMinSeverityLabel(value)
						}
						return m.Text("followDefault") + " · " + m.inlineMinSeverityLabel(draftChoice(m.cfgBase.InlineMinSeverity, inlineSeverityValues, index))
					}
					change.title = m.Text("inlineMinSeverityLabel")
					change.from = severity(old.InlineMinSeverity, base.InlineMinSeverityIdx)
					change.to = severity(next.InlineMinSeverity, draft.InlineMinSeverityIdx)
				}
				if part == ".inline_min_severity" {
					domain = impactPublish
				}
				if part == ".auto_post" || part == "" && (old.AutoPost != nil || next.AutoPost != nil) {
					if domain != impactOther {
						groups[domain] = append(groups[domain], impactRow{change, field, ""})
						change.undo = nil
					}
					domain = impactPublish
					change.title = m.Text("repoAutoPostLabel")
					change.from = m.impactPostValue(old.AutoPost, base.WatchAutoPost)
					change.to = m.impactPostValue(next.AutoPost, draft.WatchAutoPost)
				}
			}
		}
		groups[domain] = append(groups[domain], impactRow{change, field, note})
	}
	return groups
}

func (m *Model) impactPostValue(override *bool, enabled bool) string {
	prefix := m.Text("followDefault") + " · "
	if override != nil {
		prefix, enabled = "", *override
	}
	if enabled {
		return prefix + m.Text("cfgOn")
	}
	return prefix + m.Text("cfgOff")
}

func (m *Model) renderImpact(c *ui.Context, groups repoImpact, editable bool) {
	colors := pal(c)
	var undo func()
	var key string
	for _, domain := range []impactDomain{impactPublish, impactPR, impactRepos, impactOther} {
		rows := groups[domain]
		if len(rows) == 0 {
			continue
		}
		if domain != impactOther || len(groups[impactRepos])+len(groups[impactPR])+len(groups[impactPublish]) > 0 {
			ui.Text(c, m.Text(impactTitles[domain])).FillWidth().FontSize(13).Bold().TextColor(colors.Accent)
		}
		for _, row := range rows {
			ui.Row(c).Key(fmt.Sprintf("change:%d:%s:%s", domain, row.field, row.title)).FillWidth().Padding(6, 10).Gap(8).AlignItems(ui.Center).Background(colors.SurfaceMuted).Radius(6).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, row.label()).FillWidth().FontSize(12).Bold().TextColor(colors.Text)
					if row.note != "" {
						ui.Text(c, row.note).FillWidth().FontSize(13).Bold().TextColor(colors.Warning)
					}
					ui.Text(c, row.from+" → "+row.to).FillWidth().FontSize(12).TextColor(colors.TextMuted)
				})
				undoLabel := m.Text("cfgRevertOne")
				if row.field == repoRowChangeKey(store.RepoKey(row.object)) {
					undoLabel = m.Text("impactUndoRule")
				}
				if row.undo != nil && uiButtonSmall(c, undoLabel, btnSecondary).Label(undoLabel+" · "+row.label()).Disabled(!editable).Clicked() {
					undo, key = row.undo, row.field
				}
			})
		}
	}
	if undo != nil {
		undo()
		m.cfgForm.clearEmptyLimit(key)
		m.stageConfigEdit()
	}
}
