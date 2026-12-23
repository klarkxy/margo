package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInlineMinSeverityLayers(t *testing.T) {
	cfg := Config{Model: "m"}
	if got := InlineMinSeverityFor(cfg, nil); got != InlineMinSeverityWarning {
		t.Fatalf("default inline_min_severity = %q, want warning", got)
	}
	override := RepoConfig{Name: "o/r", InlineMinSeverity: InlineMinSeverityError}
	if got := InlineMinSeverityFor(cfg, &override); got != InlineMinSeverityError {
		t.Fatalf("repo inline_min_severity = %q, want error", got)
	}
	inherit := RepoConfig{Name: "o/s"}
	if got := InlineMinSeverityFor(cfg, &inherit); got != InlineMinSeverityWarning {
		t.Fatalf("inherited inline_min_severity = %q, want warning", got)
	}
	cfg.InlineMinSeverity = InlineMinSeverityCritical
	if got := InlineMinSeverityFor(cfg, &inherit); got != InlineMinSeverityCritical {
		t.Fatalf("global inline_min_severity = %q, want critical", got)
	}
	if got := InlineMinSeverityFor(cfg, &override); got != InlineMinSeverityError {
		t.Fatalf("repo override lost to global: %q", got)
	}
	if got := DraftInlineMinSeverity(Draft{Owner: "o", Repo: "s"}, cfg); got != InlineMinSeverityCritical {
		t.Fatalf("open draft live inline_min_severity = %q, want critical", got)
	}
}

func TestInlineMinSeverityExplainValueAndSource(t *testing.T) {
	cfg := Config{Model: "m", InlineMinSeverity: InlineMinSeverityCritical}
	cfg.Repos = []RepoConfig{{Name: "o/r", InlineMinSeverity: InlineMinSeverityError}, {Name: "o/s"}}
	got := explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[0], RepoIndex: 0, PersonIndex: -1})
	if s := got["inline_min_severity"]; s.Value != "error" || s.Source != "repos[0] (o/r)" || s.Explicit != "error" {
		t.Fatalf("repo inline_min_severity = %#v", s)
	}
	got = explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[1], RepoIndex: 1, PersonIndex: -1})
	if s := got["inline_min_severity"]; s.Value != "critical" || s.Source != "config" || s.Explicit != "critical" {
		t.Fatalf("inherited inline_min_severity = %#v", s)
	}
	got = explainMap(t, Config{Model: "m"}, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if s := got["inline_min_severity"]; s.Value != "warning" || s.Source != "default" || s.Explicit != "" {
		t.Fatalf("default inline_min_severity = %#v", s)
	}
}

func TestInlineMinSeverityValidation(t *testing.T) {
	for _, invalid := range []string{"severe", "high", "medium", "low"} {
		if err := validateConfig(Config{Model: "m", InlineMinSeverity: invalid}); err == nil || !strings.Contains(err.Error(), "inline_min_severity") {
			t.Fatalf("invalid global inline_min_severity %q error = %v", invalid, err)
		}
		cfg := Config{Model: "m", Repos: []RepoConfig{{Name: "o/r", InlineMinSeverity: invalid}}}
		if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "inline_min_severity") {
			t.Fatalf("invalid repo inline_min_severity %q error = %v", invalid, err)
		}
	}
	for _, valid := range []string{"", InlineMinSeverityCritical, InlineMinSeverityError, InlineMinSeverityWarning, InlineMinSeverityInfo} {
		if err := validateConfig(Config{Model: "m", InlineMinSeverity: valid}); err != nil {
			t.Fatalf("valid inline_min_severity %q rejected: %v", valid, err)
		}
	}
}

func TestRepoConfigHasReviewOverridesIncludesInlineMinSeverity(t *testing.T) {
	if !(RepoConfig{Name: "o/r", InlineMinSeverity: InlineMinSeverityWarning}).HasReviewOverrides() {
		t.Fatal("inline_min_severity must count as a review override")
	}
	if (RepoConfig{Name: "o/r"}).HasReviewOverrides() {
		t.Fatal("an unset inline_min_severity must not count as an override")
	}
}

func TestDraftInlineMinSeveritySnapshots(t *testing.T) {
	cfg := Config{Repos: []RepoConfig{{Name: "o/r", InlineMinSeverity: InlineMinSeverityError}}}
	open := Draft{Owner: "o", Repo: "r"}
	if got := DraftInlineMinSeverity(open, cfg); got != InlineMinSeverityError {
		t.Fatalf("open draft = %q, want error", got)
	}
	open.InlineMinSeverity = InlineMinSeverityCritical
	if got := DraftInlineMinSeverity(open, cfg); got != InlineMinSeverityCritical {
		t.Fatalf("resolved open draft = %q, want critical", got)
	}
	posted := Draft{Owner: "o", Repo: "r", Posted: &PostRecord{InlineMinSeverity: InlineMinSeverityInfo}}
	if got := DraftInlineMinSeverity(posted, cfg); got != InlineMinSeverityInfo {
		t.Fatalf("posted snapshot = %q, want info", got)
	}
	legacyValuePosted := Draft{Owner: "o", Repo: "r", Posted: &PostRecord{InlineMinSeverity: "high"}}
	if got := DraftInlineMinSeverity(legacyValuePosted, cfg); got != InlineMinSeverityError {
		t.Fatalf("legacy posted value snapshot = %q, want error", got)
	}
	legacyMediumPosted := Draft{Owner: "o", Repo: "r", Posted: &PostRecord{InlineMinSeverity: "medium"}}
	if got := DraftInlineMinSeverity(legacyMediumPosted, cfg); got != "medium" {
		t.Fatalf("legacy posted medium snapshot = %q, want medium", got)
	}
	if got := legacyMediumPosted.RenderedInlineMinSeverity(); got != "medium" {
		t.Fatalf("legacy rendered medium snapshot = %q, want medium", got)
	}
	legacyPosted := Draft{Owner: "o", Repo: "r", Posted: &PostRecord{}}
	if got := DraftInlineMinSeverity(legacyPosted, cfg); got != InlineMinSeverityInfo {
		t.Fatalf("legacy posted record = %q, want info", got)
	}
	if got := legacyPosted.RenderedInlineMinSeverity(); got != InlineMinSeverityInfo {
		t.Fatalf("legacy rendered = %q, want info", got)
	}
	pending := Draft{Owner: "o", Repo: "r", PublishIntent: &PublishIntent{InlineMinSeverity: InlineMinSeverityCritical}}
	if got := DraftInlineMinSeverity(pending, cfg); got != InlineMinSeverityCritical {
		t.Fatalf("pending intent snapshot = %q, want critical", got)
	}
	legacyPending := Draft{Owner: "o", Repo: "r", PublishIntent: &PublishIntent{}}
	if got := DraftInlineMinSeverity(legacyPending, cfg); got != InlineMinSeverityInfo {
		t.Fatalf("legacy pending intent = %q, want info", got)
	}
	if got := (Draft{}).RenderedInlineMinSeverity(); got != InlineMinSeverityWarning {
		t.Fatalf("direct rendering default = %q, want warning", got)
	}
}

func TestLoadConfigNormalizesLegacyInlineMinSeverity(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(SetConfigDirForTest(dir))
	data := []byte(`{"model":"model","inline_min_severity":"high","repos":[{"name":"o/r","inline_min_severity":"medium"},{"name":"o/s","inline_min_severity":"low"}]}` + "\n")
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() failed on legacy inline_min_severity: %v", err)
	}
	if cfg.InlineMinSeverity != InlineMinSeverityError {
		t.Fatalf("global inline_min_severity = %q, want error", cfg.InlineMinSeverity)
	}
	if len(cfg.Repos) != 2 || cfg.Repos[0].InlineMinSeverity != InlineMinSeverityWarning || cfg.Repos[1].InlineMinSeverity != InlineMinSeverityWarning {
		t.Fatalf("repo inline_min_severity not normalized: %#v", cfg.Repos)
	}
}
