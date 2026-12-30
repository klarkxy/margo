package tray

import (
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
					rejected[store.CanonicalModelEndpoint(a.cfg.work, modelRef(name, m.ID))] = true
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

func modelInput(sig *ui.Signal[string], options func() []string) *ui.TextInputElement {
	return ui.Autocomplete(sig, options, ui.AutocompleteOptions{OpenOnClick: true})
}
