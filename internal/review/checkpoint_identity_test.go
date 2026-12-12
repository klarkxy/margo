package review

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

func checkpointInputDiff(content string) *diff.Set {
	return &diff.Set{Files: []*diff.File{{
		Path: "same.go", Status: diff.StatusModified, Added: 1, Deleted: 1,
		Hunks: []*diff.Hunk{{
			BaseStart: 1, BaseCount: 1, HeadStart: 1, HeadCount: 1,
			Lines: []diff.Line{
				{Kind: diff.LineRemoved, Text: "old", BaseLine: 1},
				{Kind: diff.LineAdded, Text: content, HeadLine: 1},
			},
		}},
	}}}
}

func checkpointInputKey(in *source.ReviewInput) string {
	opts := Options{Input: in, Language: "en", Plan: "groups", MaxGroups: 4}
	common := BuildCommon(in, opts.Language)
	groups, _ := plan.Capped(in.Diff.Reviewed(), plan.DefaultGroupDiffBudget, fullDiffCap, opts.MaxGroups)
	return ComputeInputFingerprint(common, opts, groups, false)
}

func TestCheckpointIdentityUsesUntruncatedDiff(t *testing.T) {
	original := &source.ReviewInput{Mode: source.ModeWorktree, MainDir: t.TempDir(),
		Diff: checkpointInputDiff(strings.Repeat("a", fullDiffCap+1))}
	changed := *original
	changed.Diff = checkpointInputDiff(strings.Repeat("b", fullDiffCap+1))
	a, b := BuildCommon(original, "en"), BuildCommon(&changed, "en")
	if a.FullDiff || b.FullDiff || a.Change != b.Change {
		t.Fatal("fixture must produce identical truncated change prompts")
	}
	if checkpointInputKey(original) == checkpointInputKey(&changed) {
		t.Fatal("different large diffs must not share checkpoints")
	}
}

func TestCheckpointIdentityDistinguishesReviewedSnapshot(t *testing.T) {
	original := &source.ReviewInput{
		Mode: source.ModePR, MainDir: t.TempDir(), RepoDir: t.TempDir(),
		Base: "base", Head: "head", MergeBase: "base", Since: "since",
		Diff:   checkpointInputDiff("incremental input"),
		Anchor: checkpointInputDiff("anchor input"),
		PR:     &source.PRRef{Owner: "owner", Repo: "repo", Number: 7},
	}
	base := checkpointInputKey(original)
	reattached := *original
	reattached.RepoDir = t.TempDir()
	reattached.MainDir += string(filepath.Separator)
	if got := checkpointInputKey(&reattached); got != base {
		t.Fatal("a new disposable worktree must not invalidate the same input")
	}
	for _, tc := range []struct {
		name string
		edit func(*source.ReviewInput)
	}{
		{"repository root", func(in *source.ReviewInput) { in.MainDir += "-other" }},
		{"base", func(in *source.ReviewInput) { in.Base += "-other" }},
		{"head", func(in *source.ReviewInput) { in.Head += "-other" }},
		{"PR number", func(in *source.ReviewInput) { in.PR = &source.PRRef{Owner: "owner", Repo: "repo", Number: 8} }},
		{"anchor contents", func(in *source.ReviewInput) { in.Anchor = checkpointInputDiff("different anchor") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := *original
			tc.edit(&changed)
			if checkpointInputKey(&changed) == base {
				t.Fatal("changed input retained the old checkpoint identity")
			}
		})
	}
}
