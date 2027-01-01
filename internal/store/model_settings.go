package store

import (
	"strings"
	"time"
)

// ResolvedModelSettings retains the winning key for each setting shown by ExplainConfig.
type ResolvedModelSettings struct {
	ModelSettings
	PRConcurrencyKey string
	ConcurrencyKey   string
	effortKey        string
	idleKey          string
}

// ResolveModelSettings reads overrides without changing the selection or the saved map.
// Each field prefers the canonical endpoint, then its default-provider spelling,
// then a legacy alias. Empty fields inherit. An explicit "0s" resets idle time.
func ResolveModelSettings(cfg Config, selection string) ResolvedModelSettings {
	var out ResolvedModelSettings
	if len(cfg.Models) == 0 {
		return out
	}
	for _, key := range modelSettingsKeys(cfg, selection) {
		ms, ok := cfg.Models[key]
		if !ok || key == "" {
			continue
		}
		if out.Protocol == "" {
			out.Protocol = ms.Protocol
		}
		if out.Effort == "" && ms.Effort != "" {
			out.Effort, out.effortKey = ms.Effort, key
		}
		if out.IdleTimeout == "" && ms.IdleTimeout != "" {
			out.IdleTimeout, out.idleKey = ms.IdleTimeout, key
		}
		if out.MaxPRConcurrency == 0 && ms.MaxPRConcurrency > 0 {
			out.MaxPRConcurrency = ms.MaxPRConcurrency
			out.PRConcurrencyKey = key
		}
		if out.MaxConcurrency == 0 && ms.MaxConcurrency > 0 {
			out.MaxConcurrency = ms.MaxConcurrency
			out.ConcurrencyKey = key
		}
		if out.ContextWindow == 0 && ms.ContextWindow > 0 {
			out.ContextWindow = ms.ContextWindow
		}
		if out.MaxOutput == 0 && ms.MaxOutput > 0 {
			out.MaxOutput = ms.MaxOutput
		}
	}
	return out
}

// modelSettingsKeys orders the provider-qualified, default-provider and
// legacy spellings independently of how the caller selected the endpoint.
func modelSettingsKeys(cfg Config, selection string) [3]string {
	if IsPoolSyntax(selection) {
		return [3]string{selection}
	}
	canon := CanonicalModelEndpoint(cfg, selection)
	if len(cfg.Providers) == 0 {
		return [3]string{selection, canon}
	}
	name, id, err := ParseModelSelection(canon)
	if err != nil {
		return [3]string{selection}
	}

	var qualified, escaped, bare string
	if name != "" {
		qualified = canon
	}
	if name == cfg.Providers[0].Name {
		escaped = "//" + id
	}
	// Keep legacy upstream IDs unless they refer to a pool or resolve to
	// another endpoint. In particular, //b/m on provider a cannot borrow b/m.
	if !IsPoolSyntax(id) && (ValidateModelSelection(cfg, id) != nil || CanonicalModelEndpoint(cfg, id) == canon) {
		bare = id
	}
	if strings.Contains(id, "/") {
		return [3]string{qualified, escaped, bare}
	}
	return [3]string{qualified, bare, escaped}
}

// ResolveIdleTimeout applies the same default to an omitted timeout and an explicit zero.
func ResolveIdleTimeout(value, field string) (time.Duration, error) {
	idle, err := parseRunDuration(value, field)
	if err == nil && idle == 0 {
		idle = 2 * time.Minute
	}
	return idle, err
}

// ModelPRConcurrency returns the per-model primary PR cap, or zero for no additional cap.
func ModelPRConcurrency(cfg Config, selection string) int {
	return ResolveModelSettings(cfg, selection).MaxPRConcurrency
}

// ModelPRConcurrencyFallback reports whether clearing selection's own
// max_pr_concurrency still leaves a positive runtime limit from another key.
func ModelPRConcurrencyFallback(cfg Config, selection string) (int, string) {
	if isBareModelSelection(cfg, selection) {
		return 0, ""
	}
	res := ResolveModelSettings(cfg, selection)
	if res.MaxPRConcurrency > 0 && res.PRConcurrencyKey != "" && res.PRConcurrencyKey != selection {
		return res.MaxPRConcurrency, res.PRConcurrencyKey
	}
	return 0, ""
}

// ModelConcurrency returns the per-model worker cap, or zero for no additional cap.
func ModelConcurrency(cfg Config, selection string) int {
	return ResolveModelSettings(cfg, selection).MaxConcurrency
}

// ModelConcurrencyFallback reports whether clearing selection's own
// max_concurrency still leaves a positive runtime limit from another key.
// Clearing a bare key itself is always allowed so callers can remove a shared
// cap independently of provider-specific overrides.
func ModelConcurrencyFallback(cfg Config, selection string) (int, string) {
	if isBareModelSelection(cfg, selection) {
		return 0, ""
	}
	res := ResolveModelSettings(cfg, selection)
	if res.MaxConcurrency > 0 && res.ConcurrencyKey != "" && res.ConcurrencyKey != selection {
		return res.MaxConcurrency, res.ConcurrencyKey
	}
	return 0, ""
}

func isBareModelSelection(cfg Config, selection string) bool {
	if strings.HasPrefix(selection, "//") {
		return false
	}
	provider, _, err := ParseModelSelection(selection)
	if err != nil || provider == "" {
		return true
	}
	for _, p := range cfg.Providers {
		if p.Name == provider {
			return false
		}
	}
	return true
}

// LookupModelLimits keeps the earlier signature. Derive aliases from the selection
// so a caller-supplied upstream ID cannot redirect lookups to another provider.
func LookupModelLimits(cfg Config, selection, _ string) (contextWindow, maxOutput int) {
	ms := ResolveModelSettings(cfg, selection)
	return ms.ContextWindow, ms.MaxOutput
}

// LookupModelSettings is a raw key lookup for callers without provider context.
// An exact entry, even an empty one, takes precedence over the supplied fallback.
// Runtime callers should use ResolveModelSettings.
func LookupModelSettings(models map[string]ModelSettings, selection, bareModelID string) (ModelSettings, string) {
	for _, key := range []string{selection, bareModelID} {
		if ms, ok := models[key]; ok && key != "" {
			return ms, key
		}
	}
	return ModelSettings{}, ""
}
