package store

import (
	"encoding/json"
	"fmt"
)

// ConfigMigration describes only settings relevant to review selection and
// publication. Never print the whole config, provider secrets or FS arguments.
type ConfigMigration struct {
	Present    bool          `json:"present"`
	From       int           `json:"from"`
	To         int           `json:"to"`
	Revision   string        `json:"revision,omitempty"`
	Backup     string        `json:"backup,omitempty"`
	Applied    bool          `json:"applied"`
	Model      string        `json:"model,omitempty"`
	Rules      []RouteConfig `json:"rules"`
	AddedRules int           `json:"legacy_fallbacks"`
	Excluded   []string      `json:"excluded,omitempty"`
	AutoPost   bool          `json:"any_auto_post"`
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
		Routes []json.RawMessage `json:"routes"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return out, err
	}
	out.AddedRules = max(0, len(out.Rules)-len(raw.Routes))
	notices, err := LegacyConfigNotices(data)
	if err != nil {
		return out, err
	}
	for _, n := range notices {
		if n.Code == NoticeLegacyInheritExcluded {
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
