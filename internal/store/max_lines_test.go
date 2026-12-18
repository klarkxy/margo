package store

import (
	"strings"
	"testing"
)

func TestMaxLinesLayers(t *testing.T) {
	cfg := Config{Model: "m", MaxLines: 5000}
	if got := MaxLinesFor(cfg, nil); got != 5000 {
		t.Fatalf("global max_lines = %d, want 5000", got)
	}
	inherit := RepoConfig{Name: "o/r"}
	if got := MaxLinesFor(cfg, &inherit); got != 5000 {
		t.Fatalf("inherited max_lines = %d, want 5000", got)
	}
	override := RepoConfig{Name: "o/r", MaxLines: 800}
	if got := MaxLinesFor(cfg, &override); got != 800 {
		t.Fatalf("repo max_lines = %d, want 800", got)
	}
	if got := MaxLinesFor(Config{Model: "m"}, &inherit); got != 0 {
		t.Fatalf("unset max_lines = %d, want 0 (no limit)", got)
	}
}

func TestMaxLinesExplainValueAndSource(t *testing.T) {
	cfg := Config{Model: "m", MaxLines: 5000}
	cfg.Repos = []RepoConfig{{Name: "o/r", MaxLines: 800}, {Name: "o/s"}}

	got := explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[0], RepoIndex: 0, RepoName: "o/r", PersonIndex: -1})
	if s := got["max_lines"]; s.Value != "800" || s.Source != "repos[0] (o/r)" || s.Explicit != "800" {
		t.Fatalf("repo max_lines = %#v", s)
	}

	got = explainMap(t, cfg, ExplainScope{Repo: &cfg.Repos[1], RepoIndex: 1, RepoName: "o/s", PersonIndex: -1})
	if s := got["max_lines"]; s.Value != "5000" || s.Source != "config" || s.Explicit != "5000" {
		t.Fatalf("inherited max_lines = %#v", s)
	}

	got = explainMap(t, Config{Model: "m"}, ExplainScope{RepoIndex: -1, PersonIndex: -1})
	if s := got["max_lines"]; s.Value != "unlimited" || s.Source != "default" || s.Explicit != "" {
		t.Fatalf("default max_lines = %#v", s)
	}
}

func TestMaxLinesValidation(t *testing.T) {
	if err := validateConfig(Config{Model: "m", MaxLines: -1}); err == nil || !strings.Contains(err.Error(), "max_lines") {
		t.Fatalf("negative global max_lines error = %v", err)
	}
	cfg := Config{Model: "m", Repos: []RepoConfig{{Name: "o/r", MaxLines: -5}}}
	if err := validateConfig(cfg); err == nil || !strings.Contains(err.Error(), "max_lines") {
		t.Fatalf("negative repo max_lines error = %v", err)
	}
	if err := validateConfig(Config{Model: "m", MaxLines: 0, Repos: []RepoConfig{{Name: "o/r"}}}); err != nil {
		t.Fatalf("zero max_lines must be allowed: %v", err)
	}
}

func TestRepoConfigHasReviewOverridesIncludesMaxLines(t *testing.T) {
	if (RepoConfig{Name: "o/r", MaxLines: 100}).HasReviewOverrides() != true {
		t.Fatal("max_lines must count as a review override")
	}
	if (RepoConfig{Name: "o/r"}).HasReviewOverrides() {
		t.Fatal("an unset max_lines must not count as an override")
	}
}
