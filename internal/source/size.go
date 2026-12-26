package source

import (
	"context"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
)

// Rank only eligible files, without changing the input or presentation order.
// Prefer live code over bulk removals and supplementary files. Within each
// class, smaller changes let more independent files fit the same line budget.
func limitReviewLines(set *diff.Set, remaining int) {
	type candidate struct {
		file      *diff.File
		secondary bool
	}
	files := make([]candidate, 0, len(set.Files))
	for _, f := range set.Files {
		if f.ExcludedReason == "" {
			// Keep ordinary deletions in live code at implementation priority.
			// A forwarding stub counts as a bulk removal only past the
			// medium change tier and with at most one addition per ten removals.
			removal := f.Status == diff.StatusDeleted || (f.Deleted > 400 && f.Added <= f.Deleted/10)
			files = append(files, candidate{file: f, secondary: removal || diff.IsSecondaryPath(f.Path)})
		}
	}
	sort.SliceStable(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if a.secondary != b.secondary {
			return !a.secondary
		}
		if a.file.ChangedLines() != b.file.ChangedLines() {
			return a.file.ChangedLines() < b.file.ChangedLines()
		}
		return a.file.Path < b.file.Path
	})
	for _, c := range files {
		if lines := c.file.ChangedLines(); lines <= remaining {
			remaining -= lines
		} else {
			c.file.ExcludedReason = diff.ExclusionSizeLimit
		}
	}
}

// A PR-added file renamed later still looks like an addition relative to
// the merge base. The previous-head diff supplies the missing rename edge.
func restoredSizePath(previous map[string]bool, full, delta *diff.Set) bool {
	if len(previous) == 0 {
		return false
	}
	renamed := make(map[string]bool)
	if delta != nil {
		for _, file := range delta.Files {
			if file.OldPath != "" && previous[file.OldPath] {
				renamed[file.Path] = true
			}
		}
	}
	for _, file := range full.Files {
		if file.ExcludedReason == "" && (previous[file.Path] || previous[file.OldPath] || renamed[file.Path]) {
			return true
		}
	}
	return false
}

// Both PR patches can describe a renamed file as an addition. Only ask Git
// for rename metadata when an earlier exclusion disappeared and a current
// file could take its place. No second copy of the patch is needed.
func restoredSizeAfterRebase(ctx context.Context, dir string, opts PROptions, full *diff.Set) (bool, error) {
	previous := opts.SinceSizeExcluded
	if len(previous) == 0 {
		return false, nil
	}
	if restoredSizePath(previous, full, nil) {
		return true, nil
	}
	missing := len(previous)
	eligible := false
	for _, f := range full.Files {
		if previous[f.Path] {
			missing--
		}
		if f.ExcludedReason == "" {
			eligible = true
		}
	}
	if missing == 0 || !eligible {
		return false, nil
	}
	raw, err := gitRun(ctx, dir, "diff", "--raw", "-z", "--find-renames", "--diff-filter=R", "--no-relative", "--no-ext-diff", opts.Since, opts.HeadSHA)
	if err != nil {
		return false, err
	}
	renames, _, err := rawReviewPaths(strings.TrimSuffix(raw, "\x00"))
	if err != nil {
		return false, err
	}
	for _, f := range full.Files {
		if f.ExcludedReason == "" && previous[renames[rawKey{path: f.Path, move: 'R'}]] {
			return true, nil
		}
	}
	return false, nil
}
