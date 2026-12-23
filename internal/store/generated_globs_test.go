package store

import (
	"slices"
	"strings"
	"testing"
)

func TestRepoConfigGeneratedGlobs(t *testing.T) {
	a := RepoConfig{Name: "o/r", GeneratedGlobs: []string{"ds-bot/client.js", "dist/**"}}
	if !a.HasReviewOverrides() {
		t.Fatal("HasReviewOverrides should be true when GeneratedGlobs is set")
	}
	cloned := CloneRepoConfig(a)
	if !EqualRepoConfig(a, cloned) {
		t.Fatal("EqualRepoConfig failed for identical clone")
	}
	cloned.GeneratedGlobs[0] = "changed"
	if EqualRepoConfig(a, cloned) {
		t.Fatal("CloneRepoConfig aliased GeneratedGlobs slice")
	}
	cfg := Config{GeneratedGlobs: []string{" *.min.js ", ""}}
	got := GeneratedGlobsFor(cfg, &a)
	want := []string{"*.min.js", "ds-bot/client.js", "dist/**"}
	if !slices.Equal(got, want) {
		t.Fatalf("GeneratedGlobsFor = %v, want %v", got, want)
	}

	valid := DefaultConfig()
	valid.GeneratedGlobs = []string{"**/*.min.js"}
	valid.Repos = []RepoConfig{{Name: "o/r", GeneratedGlobs: []string{"ds-bot/client.js"}}}
	if err := validateConfig(valid); err != nil {
		t.Fatalf("valid generated_globs rejected: %v", err)
	}

	explained, err := ExplainConfig(valid, ExplainScope{Repo: &valid.Repos[0], RepoIndex: 0, PersonIndex: -1, RepoName: "o/r"})
	if err != nil {
		t.Fatal(err)
	}
	foundExplain := false
	for _, s := range explained {
		if s.Key == "generated_globs" {
			foundExplain = true
			if s.Source != "config+repo" || s.Value != "**/*.min.js, ds-bot/client.js" {
				t.Fatalf("ExplainConfig generated_globs = %+v", s)
			}
		}
	}
	if !foundExplain {
		t.Fatal("ExplainConfig missing generated_globs entry")
	}

	emptyGlob := DefaultConfig()
	emptyGlob.GeneratedGlobs = []string{"   "}
	if err := validateConfig(emptyGlob); err == nil || !strings.Contains(err.Error(), "generated_globs[0]") {
		t.Fatalf("expected empty generated_globs error, got %v", err)
	}

	badGlob := DefaultConfig()
	badGlob.Repos = []RepoConfig{{Name: "o/r", GeneratedGlobs: []string{"[unclosed"}}}
	if err := validateConfig(badGlob); err == nil || !strings.Contains(err.Error(), "repos[0].generated_globs[0]") {
		t.Fatalf("expected malformed glob error, got %v", err)
	}
}
