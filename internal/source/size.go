package source

import (
	"sort"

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
