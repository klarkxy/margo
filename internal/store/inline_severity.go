package store

import (
	"fmt"

	"github.com/klarkxy/margo/internal/finding"
)

const (
	InlineMinSeverityCritical = string(finding.SeverityCritical)
	InlineMinSeverityHigh     = string(finding.SeverityHigh)
	InlineMinSeverityMedium   = string(finding.SeverityMedium)
	InlineMinSeverityLow      = string(finding.SeverityLow)
	InlineMinSeverityInfo     = string(finding.SeverityInfo)
	DefaultInlineMinSeverity  = InlineMinSeverityLow
)

// ValidInlineMinSeverity reports whether value names a severity level.
func ValidInlineMinSeverity(value string) bool {
	return finding.Severity(value).Valid()
}

// inlineMinSeverityLayer is one candidate source for inline_min_severity, in
// precedence order. A layer that does not set the field is skipped.
type inlineMinSeverityLayer struct {
	value    string
	source   string
	explicit string
}

// inlineMinSeverityLayers lists the layers that can set inline_min_severity,
// most specific first. The rule layer for #226 plugs in at the front: the
// first matched rule that sets the field wins, like the other review fields.
func inlineMinSeverityLayers(cfg Config, repo *RepoConfig, repoExplainLabel string) []inlineMinSeverityLayer {
	var layers []inlineMinSeverityLayer
	if repo != nil && repo.InlineMinSeverity != "" {
		layers = append(layers, inlineMinSeverityLayer{repo.InlineMinSeverity, repoExplainLabel, repo.InlineMinSeverity})
	}
	if cfg.InlineMinSeverity != "" {
		layers = append(layers, inlineMinSeverityLayer{cfg.InlineMinSeverity, "config", cfg.InlineMinSeverity})
	}
	return layers
}

func resolveInlineMinSeverity(cfg Config, repo *RepoConfig, repoExplainLabel string) (string, string, string) {
	for _, layer := range inlineMinSeverityLayers(cfg, repo, repoExplainLabel) {
		if ValidInlineMinSeverity(layer.value) {
			return layer.value, layer.source, layer.explicit
		}
	}
	return DefaultInlineMinSeverity, "default", ""
}

// InlineMinSeverityFor returns the lowest severity that still earns an inline
// review comment for a repository.
func InlineMinSeverityFor(cfg Config, repo *RepoConfig) string {
	value, _, _ := resolveInlineMinSeverity(cfg, repo, "")
	return value
}

// DraftInlineMinSeverity returns the threshold applied when rendering and
// publishing a draft. A published or pending draft keeps its snapshot, with
// records written before the setting existed treated as info so historical
// reviews render the way they were posted. An open draft follows the live
// configuration.
func DraftInlineMinSeverity(d Draft, cfg Config) string {
	if d.Posted != nil || d.PublishIntent != nil {
		if value := snapshotInlineMinSeverity(d); value != "" {
			return value
		}
		return InlineMinSeverityInfo
	}
	if ValidInlineMinSeverity(d.InlineMinSeverity) {
		return d.InlineMinSeverity
	}
	return InlineMinSeverityFor(cfg, FindRepo(cfg, d.Owner+"/"+d.Repo))
}

// RenderedInlineMinSeverity is the threshold sink rendering uses for d. Open
// drafts carry their resolved threshold in Draft.InlineMinSeverity; direct
// callers without one keep the configured default.
func (d Draft) RenderedInlineMinSeverity() string {
	if d.Posted != nil || d.PublishIntent != nil {
		if value := snapshotInlineMinSeverity(d); value != "" {
			return value
		}
		return InlineMinSeverityInfo
	}
	if ValidInlineMinSeverity(d.InlineMinSeverity) {
		return d.InlineMinSeverity
	}
	return DefaultInlineMinSeverity
}

func snapshotInlineMinSeverity(d Draft) string {
	if d.Posted != nil && ValidInlineMinSeverity(d.Posted.InlineMinSeverity) {
		return d.Posted.InlineMinSeverity
	}
	if d.PublishIntent != nil && ValidInlineMinSeverity(d.PublishIntent.InlineMinSeverity) {
		return d.PublishIntent.InlineMinSeverity
	}
	return ""
}

func validateInlineMinSeverity(value, field string) error {
	if value != "" && !ValidInlineMinSeverity(value) {
		return fmt.Errorf("%s: invalid inline_min_severity %q (must be %s, %s, %s, %s, or %s)", field, value, InlineMinSeverityCritical, InlineMinSeverityHigh, InlineMinSeverityMedium, InlineMinSeverityLow, InlineMinSeverityInfo)
	}
	return nil
}
