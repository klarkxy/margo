package tray

import (
	"math"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func modelRef(provider, model string) string {
	return llm.FormatModelSelection(provider, model)
}

// A catalog may be partial or unavailable. Only an explicit negative from
// the current provider rules out a manually entered ID.
func (a *App) rejectedModels() map[string]bool {
	rejected := make(map[string]bool)
	for name, list := range a.models.catalog {
		if a.providerMatches(name) {
			for _, m := range list {
				if m.ProviderRejectsTools() {
					rejected[modelRef(name, m.ID)] = true
				}
			}
		}
	}
	return rejected
}

func concreteModelIssue(cfg store.Config, name string, rejected map[string]bool) string {
	if len(cfg.Providers) == 0 {
		return "model.needProvider"
	}
	if store.IsPoolSyntax(name) || store.ValidateModelSelection(cfg, name) != nil {
		return "model.badName"
	}
	if rejected[store.CanonicalModelEndpoint(cfg, name)] {
		return "model.noTools"
	}
	return ""
}

func poolMembersIssue(cfg store.Config, members []string, rejected map[string]bool) string {
	seen := make(map[string]bool, len(members))
	for _, member := range members {
		if issue := concreteModelIssue(cfg, member, rejected); issue != "" {
			return issue
		}
		endpoint := store.CanonicalModelEndpoint(cfg, member)
		if seen[endpoint] {
			return "model.duplicateMember"
		}
		seen[endpoint] = true
	}
	return ""
}

func modelSelectionIssue(cfg store.Config, name string, rejected map[string]bool) string {
	if !store.IsPoolSyntax(name) {
		return concreteModelIssue(cfg, name, rejected)
	}
	members, _, _, err := store.ExpandModelCandidates(cfg, name)
	if err != nil || poolMembersIssue(cfg, members, rejected) != "" {
		return "model.badPool"
	}
	return ""
}

func (a *App) modelOptions(pools bool) []string {
	return a.modelOptionsFor(a.cfg.work, pools)
}

func configuredModelNames(cfg store.Config) []string {
	names := []string{cfg.Model}
	for _, p := range cfg.Pools {
		names = append(names, p.Models...)
	}
	for key := range cfg.Models {
		names = append(names, key)
	}
	for _, r := range cfg.Repos {
		names = append(names, r.Model)
	}
	for _, r := range cfg.Routes {
		names = append(names, r.Model)
	}
	for _, p := range cfg.People {
		names = append(names, p.Model)
	}
	return names
}

func (a *App) modelOptionsFor(cfg store.Config, pools bool) []string {
	rejected := a.rejectedModels()
	var opts []string
	seen := map[string]bool{}
	add := func(name string) {
		if concreteModelIssue(cfg, name, rejected) != "" {
			return
		}
		// Collapse aliases in suggestions only. Never rewrite stored names.
		endpoint := store.CanonicalModelEndpoint(cfg, name)
		if !seen[endpoint] {
			seen[endpoint] = true
			opts = append(opts, endpoint)
		}
	}
	for name, list := range a.models.catalog {
		if a.providerMatches(name) {
			for _, m := range list {
				add(modelRef(name, m.ID))
			}
		}
	}
	if pools {
		for name := range cfg.Pools {
			if modelSelectionIssue(cfg, "@"+name, rejected) == "" {
				opts = append(opts, "@"+name)
			}
		}
	}
	for _, name := range configuredModelNames(cfg) {
		add(name)
	}
	slices.Sort(opts)
	return opts
}

func modelInput(sig *ui.Signal[string], options func() []string) *ui.TextInputElement {
	return ui.Autocomplete(sig, options, ui.AutocompleteOptions{OpenOnClick: true})
}

func (a *App) modelPicker(key string, value *string, inherited string) {
	hint := a.T("model.choosePlaceholder")
	if inherited != "" {
		hint = a.Tf("common.inherit", inherited)
	}
	config := func() store.Config {
		if key == "manual.model" {
			return a.cfg.base
		}
		return a.cfg.work
	}

	// Combobox filters without exposing the typed text. Autocomplete exposes
	// the text but has no choice event. The native parts give us both.
	text := bindSignal(a, value)
	box := ui.ComboboxBase(text)
	input := box.Input.Placeholder(hint).AutoComplete(ui.AutoCompleteList)
	input.Key(key).Label(a.T("field.model")).Tooltip(a.T("model.syntax")).Style(
		grow1, s.MaxWidth(380), s.MinHeight(28), s.Padding(6, 10), s.Radius(radius),
		s.Overflow(s.Clip), s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(s.Palette.Border),
		s.Hover(s.BorderColor(s.Palette.BorderStrong)), s.Focused(s.BorderColor(s.Palette.Accent)),
	).OnClick(func() {
		if !box.Open() {
			box.SetOpen(true)
			input.SetTextSelection(0, math.MaxInt)
		}
	})

	// The text may still be only a search prefix. A hidden window, a new
	// revision or a different session must never turn that into a write.
	type version struct {
		revision          string
		epoch, generation uint64
	}
	current := func() version {
		return version{a.cfg.revision, a.snap.accountEpoch, a.snap.generation}
	}
	var edit *version
	hidden := ui.Current().WindowHidden()
	stale := func() bool {
		return hidden.Get() || !a.WindowVisible() || a.exiting || !a.snap.Online ||
			!a.cfg.loaded || !a.snap.ConfigLoaded || a.snap.ConfigErr != nil || a.cfg.remoteRev != "" ||
			a.snap.Config.Revision != a.cfg.revision || edit != nil && *edit != current()
	}
	cancel := func() {
		edit = nil
		text.Set(*value)
		box.Close()
	}
	input.OnKey(func(k ui.KeyEvent) bool {
		if k.Key == ui.KeyEscape && edit != nil {
			cancel()
			return true
		}
		return false
	})
	ui.Watch(func() bool { a.watch(); return stale() }, func(invalid, _ bool) {
		if invalid {
			cancel()
		}
	})
	input.OnChange(func() {
		if edit == nil {
			v := current()
			edit = &v
		}
	})
	commit := func(name string) {
		if stale() || !a.currentAccount(a.snap.accountEpoch) || name == *value {
			cancel()
			return
		}
		if name != "" {
			if issue := modelSelectionIssue(config(), name, a.rejectedModels()); issue != "" {
				cancel()
				a.toast(a.T(issue))
				return
			}
		}
		edit = nil
		box.Close()
		a.changeSetting(func() { *value = name })
	}
	finish := func() {
		if edit != nil {
			commit(text.Peek())
		}
	}
	input.OnSubmit(finish).OnFocusLeave(finish)
	box.Popup(func(panel ui.Element) {
		panel.Style(s.Padding(sp1), s.MaxHeight(260), s.Overflow(s.Scroll), s.Radius(radius),
			s.Background(s.Palette.Background), s.BorderWidth(1), s.BorderColor(s.Palette.Border))
		matches := func() []string {
			a.watch()
			cfg := config()
			options := a.modelOptionsFor(cfg, true)
			if !box.Filtering() {
				return options
			}
			query := box.Filter()
			if query == "" {
				return nil
			}
			// Prefer a matching endpoint over another provider's same ID.
			exact := store.CanonicalModelEndpoint(cfg, query)
			q := strings.ToLower(query)
			filtered := slices.DeleteFunc(options, func(o string) bool {
				return !strings.Contains(strings.ToLower(o), q)
			})
			if i := slices.Index(filtered, exact); i > 0 {
				moveItem(filtered, i, 0)
			}
			return filtered
		}
		ui.For(matches, func(name string) string { return name }, func(name string) {
			box.Item(name).Label(name).Style(fillW, s.Padding(6, sp2), s.Radius(radius),
				s.Checked(s.Background(colAccentSoft), s.TextColor(colAccentInk)),
			).OnClick(func() { commit(name) }).Children(func() {
				ui.Text(name).Style(s.SingleLine(true))
			})
		})
	})
}
