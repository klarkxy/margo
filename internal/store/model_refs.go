package store

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

func ParseModelSelection(model string) (string, string, error) {
	if model == "" || strings.TrimSpace(model) != model {
		return "", "", fmt.Errorf("model ID must be nonempty with no surrounding whitespace")
	}
	if modelID, ok := strings.CutPrefix(model, "//"); ok {
		if modelID == "" || strings.TrimSpace(modelID) != modelID {
			return "", "", fmt.Errorf("model ID must be nonempty with no surrounding whitespace")
		}
		return "", modelID, nil
	}
	name, modelID, qualified := strings.Cut(model, "/")
	if !qualified {
		return "", model, nil
	}
	if name == "" || strings.TrimSpace(name) != name || modelID == "" || strings.TrimSpace(modelID) != modelID {
		return "", "", fmt.Errorf("expected model selection in provider/model format")
	}
	return name, modelID, nil
}

func UnknownModelProvider(name string) error {
	return fmt.Errorf("unknown model provider %q; use a configured provider name before the first slash", name)
}

func AllowsLocalMagpie(cfg Config) bool {
	if cfg.AllowLocalMagpie {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MARGO_ALLOW_LOCAL_MAGPIE"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func ValidateModelSelection(cfg Config, model string) error {
	if IsPoolSyntax(model) {
		members, _, _, err := ExpandModelCandidates(cfg, model)
		if err != nil {
			return err
		}
		for _, member := range members {
			if err := validateConcreteModelSelection(cfg, member); err != nil {
				return fmt.Errorf("pool %s member %q: %w", model, member, err)
			}
		}
		return nil
	}
	return validateConcreteModelSelection(cfg, model)
}

func validateConcreteModelSelection(cfg Config, model string) error {
	name, _, err := ParseModelSelection(model)
	if err != nil || name == "" {
		return err
	}
	if len(cfg.Providers) == 0 && name == LocalMagpieProviderName && AllowsLocalMagpie(cfg) {
		return nil
	}
	for _, provider := range cfg.Providers {
		if provider.Name == name {
			return nil
		}
	}
	if len(cfg.Providers) == 1 && cfg.Providers[0].Name == "" {
		return nil
	}
	return UnknownModelProvider(name)
}

func sameRepoConfigSlot(a, b RepoConfig) bool {
	return RepoKey(a.Name) != "" && RepoKey(a.Name) == RepoKey(b.Name)
}

// ValidateModelTransition rejects newly broken references while allowing repair of legacy configurations.
func ValidateModelTransition(previous, next Config) error {
	validate := func(slot, before, after string) error {
		if after == "" {
			return nil
		}
		if err := ValidateModelSelection(next, after); err != nil {
			if after == before && ValidateModelSelection(previous, before) != nil {
				return nil // Permit unrelated edits to a pre-existing invalid selection.
			}
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, slot, err)
		}
		return nil
	}
	if err := validate("model", previous.Model, next.Model); err != nil {
		return err
	}
	for i := range next.Repos {
		before := ""
		if i < len(previous.Repos) {
			before = previous.Repos[i].Model
		}
		if next.Repos[i].Model != before {
			for _, old := range previous.Repos {
				if sameRepoConfigSlot(old, next.Repos[i]) {
					before = old.Model
					break
				}
			}
		}
		if err := validate(fmt.Sprintf("repos[%d].model", i), before, next.Repos[i].Model); err != nil {
			return err
		}
	}
	for i := range next.People {
		before := ""
		if i < len(previous.People) {
			before = previous.People[i].Model
		}
		if next.People[i].Model != before {
			for _, old := range previous.People {
				if strings.EqualFold(old.Login, next.People[i].Login) {
					before = old.Model
					break
				}
			}
		}
		if err := validate(fmt.Sprintf("people[%d].model", i), before, next.People[i].Model); err != nil {
			return err
		}
	}
	poolNames := make([]string, 0, len(next.Pools))
	for name := range next.Pools {
		poolNames = append(poolNames, name)
	}
	slices.Sort(poolNames)
	for _, name := range poolNames {
		pool := next.Pools[name]
		prevPool, _, existed := LookupPool(previous.Pools, name)
		for j, member := range pool.Models {
			before := ""
			if existed && slices.Contains(prevPool.Models, member) {
				before = member
			}
			if err := validate(fmt.Sprintf("pools[%q].models[%d]", name, j), before, member); err != nil {
				return err
			}
		}
	}
	for i := range next.Routes {
		before := ""
		if i < len(previous.Routes) {
			before = previous.Routes[i].Model
		}
		if next.Routes[i].Model != before && next.Routes[i].Name != "" {
			for _, old := range previous.Routes {
				if strings.EqualFold(old.Name, next.Routes[i].Name) {
					before = old.Model
					break
				}
			}
		}
		if err := validate(fmt.Sprintf("routes[%d].model", i), before, next.Routes[i].Model); err != nil {
			return err
		}
	}
	return nil
}

func CanonicalModelEndpoint(cfg Config, selection string) string {
	trimmed := strings.TrimSpace(selection)
	if trimmed == "" || IsPoolSyntax(trimmed) {
		return trimmed
	}
	name, modelID, err := ParseModelSelection(trimmed)
	if err != nil {
		return trimmed
	}
	if name != "" {
		if len(cfg.Providers) == 1 && cfg.Providers[0].Name == "" {
			return trimmed
		}
		return name + "/" + modelID
	}
	if len(cfg.Providers) > 0 {
		if cfg.Providers[0].Name == "" {
			return modelID
		}
		return cfg.Providers[0].Name + "/" + modelID
	}
	if AllowsLocalMagpie(cfg) {
		return LocalMagpieProviderName + "/" + modelID
	}
	return modelID
}

func DefaultWorkerLimit(cfg Config) int {
	sel := strings.TrimSpace(cfg.Model)
	if sel == "" {
		return DefaultModelConcurrency
	}
	members, poolCfg, _, err := ExpandModelCandidates(cfg, sel)
	if err != nil || len(members) == 0 {
		return ModelConcurrency(cfg, sel)
	}
	if poolCfg != nil && !poolCfg.Overflow {
		return ModelConcurrency(cfg, members[0])
	}
	seen := make(map[string]bool, len(members))
	total := 0
	for _, member := range members {
		canon := CanonicalModelEndpoint(cfg, member)
		if !seen[canon] {
			seen[canon] = true
			total += ModelConcurrency(cfg, canon)
		}
	}
	if total <= 0 {
		return DefaultModelConcurrency
	}
	return total
}

// DefaultWorkerBuckets returns the canonical model buckets belonging to the
// configured default model pool when overflow is enabled.
func DefaultWorkerBuckets(cfg Config) []string {
	sel := strings.TrimSpace(cfg.Model)
	if sel == "" {
		return nil
	}
	members, poolCfg, _, err := ExpandModelCandidates(cfg, sel)
	if err != nil || len(members) <= 1 || poolCfg == nil || !poolCfg.Overflow {
		return nil
	}
	seen := make(map[string]bool, len(members))
	out := make([]string, 0, len(members))
	for _, member := range members {
		canon := CanonicalModelEndpoint(cfg, member)
		if canon == "" || seen[canon] {
			continue
		}
		seen[canon] = true
		out = append(out, canon)
	}
	return out
}
