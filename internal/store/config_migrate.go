package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// ConfigModelChange reports a legacy model reference rewritten during migration.
type ConfigModelChange struct {
	Scope string `json:"scope"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// ConfigMigration describes only settings relevant to review selection and
// publication. Never print the whole config, provider secrets or FS arguments.
type ConfigMigration struct {
	Present      bool                `json:"present"`
	From         int                 `json:"from"`
	To           int                 `json:"to"`
	Revision     string              `json:"revision,omitempty"`
	Backup       string              `json:"backup,omitempty"`
	Applied      bool                `json:"applied"`
	Model        string              `json:"model,omitempty"`
	ModelChanges []ConfigModelChange `json:"model_changes,omitempty"`
	Rules        []RouteConfig       `json:"rules"`
	AddedRules   int                 `json:"legacy_fallbacks"`
	Excluded     []string            `json:"excluded,omitempty"`
	AutoPost     bool                `json:"any_auto_post"`
}

// MigrateConfig previews the effective configuration and pins the write to
// the revision it inspected. No-op for a new install or a current file.
func MigrateConfig(apply bool, expected string) (ConfigMigration, error) {
	out := ConfigMigration{To: ConfigVersion}
	path, err := ConfigPath()
	if err != nil {
		return out, err
	}
	data, rev, err := readConfigData(path)
	if err != nil {
		return out, err
	}
	if expected != "" && rev != expected {
		return out, ErrConfigConflict
	}
	if rev == MissingConfigRevision {
		return out, nil
	}
	out.Present, out.Revision = true, rev
	if out.From, err = ConfigFileVersion(data); err != nil {
		return out, err
	}
	if unknown, err := UnknownConfigKeys(data); err != nil {
		return out, err
	} else if len(unknown) > 0 {
		return out, fmt.Errorf("%w: unknown field %q, run margo config validate", ErrInvalidConfig, unknown[0].Path)
	}
	cfg, current, err := LoadConfigRevision()
	if err != nil {
		return out, err
	}
	if current != rev {
		return out, ErrConfigConflict
	}
	if issues := ValidateConfigDraft(cfg); len(issues) > 0 {
		return out, fmt.Errorf("%w: %s %s", ErrInvalidConfig, issues[0].Field, issues[0].Message)
	}
	out.Model, out.Rules, out.AutoPost = cfg.Model, EffectiveRoutes(cfg), cfg.AnyAutoPostEnabled()
	if out.From == ConfigVersion {
		return out, nil
	}
	var raw struct {
		Routes                  []json.RawMessage `json:"routes"`
		Providers               []ProviderConfig  `json:"providers"`
		ModelSelectionsMigrated bool              `json:"model_selections_migrated"`
	}
	if err := unmarshalConfigJSON(data, &raw); err != nil {
		return out, err
	}
	if !raw.ModelSelectionsMigrated {
		out.ModelChanges = previewLegacyModelChanges(data, raw.Providers)
	}
	if cfg.Watch.Who != "" || cfg.Watch.Authors != nil {
		if _, ok := LegacyWatchRule(cfg.Watch.Who, cfg.Watch.Authors); ok {
			out.AddedRules = 1
		}
	} else {
		out.AddedRules = max(0, len(out.Rules)-len(raw.Routes))
	}
	notices, err := LegacyConfigNotices(data)
	if err != nil {
		return out, err
	}
	repoModes := make(map[string]string, len(cfg.Repos))
	for _, repo := range cfg.Repos {
		if key := RepoKey(repo.Name); key != "" {
			repoModes[key] = repo.EffectiveWatchMode()
		}
	}
	for _, n := range notices {
		if n.Code == NoticeLegacyInheritExcluded && repoModes[RepoKey(n.Value)] == RepoWatchExclude {
			out.Excluded = append(out.Excluded, n.Value)
		}
	}
	out.Backup = ConfigBackupPath(path, rev)
	if apply {
		if _, err := SaveConfigAtRevision(cfg, rev); err != nil {
			return out, err
		}
		out.Applied = true
	}
	return out, nil
}

func previewLegacyModelChanges(data []byte, providers []ProviderConfig) []ConfigModelChange {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var file map[string]any
	if err := dec.Decode(&file); err != nil || file == nil {
		return nil
	}
	var changes []ConfigModelChange
	record := func(scope, model string) {
		if next, ok := resolveLegacyModelSelection(model, providers); ok && next != model {
			changes = append(changes, ConfigModelChange{Scope: scope, From: model, To: next})
		}
	}
	recordEntry := func(entry map[string]any, scope string) {
		if _, rawModel, ok := foldedMapKey(entry, "model"); ok {
			if model, ok := rawModel.(string); ok {
				record(scope, model)
			}
		}
	}
	recordEntry(file, "model")
	for _, section := range []string{"repos", "owners", "people", "routes"} {
		if _, rawVal, ok := foldedMapKey(file, section); ok {
			entries, _ := rawVal.([]any)
			for i, item := range entries {
				if obj, ok := item.(map[string]any); ok {
					recordEntry(obj, fmt.Sprintf("%s[%d].model", section, i))
				}
			}
		}
	}
	if _, rawModels, ok := foldedMapKey(file, "models"); ok {
		models, _ := rawModels.(map[string]any)
		keys := make([]string, 0, len(models))
		for key := range models {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, oldID := range keys {
			record(fmt.Sprintf("models[%q]", oldID), oldID)
		}
	}
	return changes
}
