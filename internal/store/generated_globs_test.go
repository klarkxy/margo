package store

import (
	"slices"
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
}
