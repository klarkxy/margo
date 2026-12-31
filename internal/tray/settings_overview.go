package tray

import (
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (a *App) settingsOverview(groups []settingsSection, query, target string) {
	matches := func(keys string) bool {
		if query == "" {
			return true
		}
		for _, k := range strings.Fields(keys) {
			if strings.Contains(strings.ToLower(k), query) || strings.Contains(strings.ToLower(a.T(k)), query) {
				return true
			}
		}
		return false
	}
	ui.Show(func() bool {
		a.watch()
		d := &a.cfg
		return d.dirty() && d.saveErr == "" && d.remoteRev == "" && d.typing == nil && d.confirm == nil &&
			!a.isBusy("config.save") && !a.isBusy("config.preview")
	}, func() {
		banner(toneWarning, a.T("cfg.notApplied"), "", nil)
	})
	found := false
	group := ""
	list := ui.AccordionBase()
	list.Root.Style(fillW).Children(func() {
		for i, g := range groups {
			if g.id == "overview" {
				continue
			}
			title := fallback(g.title, "set."+g.id)
			fields := g.fields
			if !matches(title + " set." + g.id) {
				fields = g.matchingFields(matches)
			}
			if len(fields) == 0 {
				continue
			}
			if next := settingsGroup(g.id); next != group {
				group = next
				ui.Text(a.T(group)).Style(fillW, s.FontWeight(s.Semibold), s.TextColor(colAccentInk), s.Padding(sp3, 0, sp1, 0))
			}
			found = true
			section := ui.Column().Key("section-"+g.id).Style(fillW, s.NoShrink(true))
			section.Children(func() { a.settingsRow(list, section, i, g.id, a.T(title), fields, query != "", target == g.id) })
		}
	})
	if !found {
		emptyState(a.T("set.noResults"), a.T("set.searchHint"))
	}
}

// Keep matching fields under their original subheading. Matching a whole
// subheading (for example, label sync) reveals all of its controls.
func (g settingsSection) matchingFields(matches func(string) bool) []settingsField {
	var fields []settingsField
	var heading string
	var all bool
	for _, f := range g.fields {
		if f.view == nil {
			heading, all = f.keys, matches(f.keys)
			continue
		}
		if !all && !matches(f.keys) {
			continue
		}
		if heading != "" {
			fields = append(fields, settingsField{keys: heading})
			heading = ""
		}
		fields = append(fields, f)
	}
	return fields
}

func settingsLabelWidth() s.Attr {
	size := ui.Current().Size()
	return s.Width(func() s.Length { return s.Px(min(182, size.Get().Width*.18)) })
}

// Only the summary and chevron react to changes. Keep the editor subtree
// mounted while the user types, including when another row opens or closes.
func (a *App) settingsRow(list *ui.AccordionParts, section ui.Element, index int, id, title string, fields []settingsField, searching, jump bool) {
	state := &a.settings
	open := ui.NewSignal(searching || state.expanded[id])
	detail := ui.NewMemo(func() string {
		a.watch()
		return a.settingsSummary(id)
	})
	row := list.Item(open)
	row.Trigger.Key("settings-"+id).Label(title).Description(detail).FocusRingOffset(-2).
		Style(fillW, s.Gap(sp4), s.Padding(sp3, 0), s.Align(s.Center),
			s.Hover(s.Background(s.Palette.SurfaceHover)), s.Pressed(s.Background(colAccentSoft))).
		OnChange(func() {
			state.expanded[id] = open.Peek()
			if open.Peek() {
				state.section = index
			} else if state.section == index {
				state.section = 0
			}
			a.bump()
		}).Children(func() {
		ui.Text(title).Style(settingsLabelWidth(), s.NoShrink(true), s.FontWeight(s.Semibold),
			s.TextColor(func() s.Color {
				if open.Get() {
					return colAccentInk
				}
				return s.Palette.Text
			}))
		ui.Text(detail).Style(grow1, s.MaxLines(2), s.TextColor(s.Palette.TextMuted)).Tooltip(detail)
		ui.DynamicOn(open.Get, func(expanded bool) {
			name := "chevron-right"
			if expanded {
				name = "chevron-down"
			}
			ui.Icon(icon.Must(name)).Style(s.Width(14), s.Height(14), s.NoShrink(true), s.TextColor(colFaint))
		})
	})
	row.Panel(func(panel ui.Element) {
		panel.Style(fillW, s.Gap(sp1), s.Padding(0, 0, sp3, 0))
		if id == "limits" {
			muted(a.T("set.limitsDesc")).Style(fillW)
		}
		if id == "defaultModel" {
			a.scopeOverrides(false)
		}
		ui.Watch(panel.FocusWithin, func(active, _ bool) {
			if active {
				state.expanded[id] = true
				if state.section != index {
					state.section = index
					a.bump()
				}
			}
		})
		for _, field := range fields {
			if field.view == nil {
				sectionTitle(a.T(field.keys), nil)
				continue
			}
			ui.Column().Key(id + "-" + field.keys).Style(fillW).Children(field.view)
		}
	})
	// Only a user expansion should move the viewport. A deep link or a
	// search may mount multiple open rows, and only its target should scroll.
	initial := true
	ui.Watch(open.Get, func(expanded, _ bool) {
		if initial {
			initial = false
			return
		}
		if expanded {
			section.ScrollIntoView(ui.ScrollIntoViewOptions{NearestContainer: true})
		}
	})
	if jump {
		row.Trigger.ScrollIntoView(ui.ScrollIntoViewOptions{Align: s.Start})
	}
}

func (a *App) sampleChoice() string {
	if a.settings.example != "" {
		return a.settings.example
	}
	if len(a.snap.Items) > 0 {
		return a.snap.Items[0].Key
	}
	return ""
}

func (a *App) examplePicker() {
	ui.Show(func() bool { a.watch(); return a.snap.Status.RulePreviews && len(a.snap.Items) > 0 }, func() {
		ui.Row().Style(fillW, s.Gap(sp4), s.Align(s.Center), s.Padding(sp3, 0)).Children(func() {
			ui.Text(a.T("overview.try")).Style(settingsLabelWidth(), s.FontWeight(s.Semibold))
			ref := bindValue(a, a.sampleChoice)
			items := ui.NewMemoFunc(func() []string {
				a.watch()
				var options []string
				for _, it := range a.snap.Items {
					options = append(options, it.Key)
				}
				return options
			}, slices.Equal)
			ui.Combobox(ref, items).Key("settings-example").Label(a.T("rule.ref")).Placeholder(a.T("rule.ref")).Style(grow1).OnChange(func() {
				a.settings.example = ref.Peek()
				a.bump()
			})
			actionButton(a.T("trial.calculate"), func() {
				repo, num, ok := pastedPR(a.sampleChoice())
				if !ok {
					return
				}
				ex := PRItem{Key: prKey(repo, num), Repo: repo, Number: num}
				for _, it := range a.snap.Items {
					if it.Key == ex.Key {
						ex = it
						break
					}
				}
				a.openTrial(ex, false)
			}).Disabled(func() bool { a.watch(); _, _, ok := pastedPR(a.sampleChoice()); return !ok || !a.configReady() })
		})
	})
}
