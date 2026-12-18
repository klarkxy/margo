package store

import (
	"strings"
	"testing"
)

func TestInlineMinSeverityLayers(t *testing.T) {
	cfg := Config{Model: "m"}
	if got := InlineMinSeverityFor(cfg, nil); got != InlineMinSeverityLow {
		t.Fatalf("default inline_min_severity = %q, want low", got)
	}
	override := RepoConfig{Name: "o/r", InlineMinSeverity: InlineMinSeverityMedium}
	if got := InlineMinSeverityFor(cfg, &override); got != InlineMinSeverityMedium {
		t.Fatalf("repo inline_min_severity = %q, want medium", got)
	}
	inherit := RepoConfig{Name: "o/s"}
	if got := InlineMinSeverityFor(cfg, &inherit); got != InlineMinSeverityLow {
		t.Fatalf("inherited inline_min_severity = %q, want low", got)
	}
	cfg.InlineMinSeverity = InlineMinSeverityHigh
	if got := InlineMinSeverityFor(cfg, &inherit); got != InlineMinSeverityHigh {
		t.Fatalf("global inline_min_severity = %q, want high", got)
	}
	if got := InlineMinSeverityFor(cfg, &override); got != InlineMinSeverityMedium {
		t.Fatalf("repo override lost to global: %q", got)
	}
	if got := DraftInlineMinSeverity(Draft{Owner: "o", Repo: "s"}, cfg); got != InlineMinSeverityHigh {
		t.Fatalf("open draft live inline_min_severity = %q, want high", got)
	}
}

func TestInlineMinSeverityExplainValueAndSource(t *testing.T) {
	cfg := Config{Model: "m", InlineMinSeverity: InlineMinSeverityHigh}
	cfg.Repos = []RepoConfig{{Name: "o/r", InlineMinSeverity: InlineMinSeverityMedium}, {Name: "o/s"}}
	got := explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[0], RepoIndex: 0, PersonIndex: -1})
	if s := got["inline_min_severity"]; s.Value != "medium" || s.Source != "repos[0] (o/r)" || s.Explicit != "medium" {
		t.Fatalf("repo inline_min_severity = %#v", s)
	}
	got = explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[1], RepoIndex: 1, PersonIndex: -1})
	if s := got["inline_min_severity"]; s.Value != "high" || s.Source != "config" || s.Explicit != "high" {
		t.Fatalf("inherited inline_min_severity = %#v", s)
	}
	got = explainMap(t, Config{Model: "m"}, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if s := got["inline_min_severity"]; s.Value != "low" || s.Source != "default" || s.Explicit != "" {
		t.Fatalf("default inline_min_severity = %#v", s)
	}
}

func TestInlineMinSeverityValidation(t *testing.T) {
	if err := validateConfig(Config{Model: "m", InlineMinSeverity: "severe"}); err == nil || !strings.Contains(err.Error(), "inline_min_severity") {
		t.Fatalf("invalid global inline_min_severity error = %v", err)
	}
	cfg := Config{Model: "m", Repos: []RepoConfig{{Name: "o/r", InlineMinSeverity: "severe"}}}
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "inline_min_severity") {
		t.Fatalf("invalid repo inline_min_severity error = %v", err)
	}
	for _, valid := range []string{"", InlineMinSeverityCritical, InlineMinSeverityHigh, InlineMinSeverityMedium, InlineMinSeverityLow, InlineMinSeverityInfo} {
		if err := validateConfig(Config{Model: "m", InlineMinSeverity: valid}); err != nil {
			t.Fatalf("valid inline_min_severity %q rejected: %v", valid, err)
		}
	}
}

func TestRepoConfigHasReviewOverridesIncludesInlineMinSeverity(t *testing.T) {
	if !(RepoConfig{Name: "o/r", InlineMinSeverity: InlineMinSeverityLow}).HasReviewOverrides() {
		t.Fatal("inline_min_severity must count as a review override")
	}
	if (RepoConfig{Name: "o/r"}).HasReviewOverrides() {
		t.Fatal("an unset inline_min_severity must not count as an override")
	}
}

func TestDraftInlineMinSeveritySnapshots(t *testing.T) {
	cfg := Config{Repos: []RepoConfig{{Name: "o/r", InlineMinSeverity: InlineMinSeverityMedium}}}
	open := Draft{Owner: "o", Repo: "r"}
	if got := DraftInlineMinSeverity(open, cfg); got != InlineMinSeverityMedium {
		t.Fatalf("open draft = %q, want medium", got)
	}
	open.InlineMinSeverity = InlineMinSeverityHigh
	if got := DraftInlineMinSeverity(open, cfg); got != InlineMinSeverityHigh {
		t.Fatalf("resolved open draft = %q, want high", got)
	}
	posted := Draft{Owner: "o", Repo: "r", Posted: &PostRecord{InlineMinSeverity: InlineMinSeverityInfo}}
	if got := DraftInlineMinSeverity(posted, cfg); got != InlineMinSeverityInfo {
		t.Fatalf("posted snapshot = %q, want info", got)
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
	if got := (Draft{}).RenderedInlineMinSeverity(); got != InlineMinSeverityLow {
		t.Fatalf("direct rendering default = %q, want low", got)
	}
}
