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
			// A small forwarding stub can survive a bulk deletion. Treat up
			// to one added line per ten removals like a deleted file.
			removal := f.Status == diff.StatusDeleted || (f.Deleted > 0 && f.Added <= f.Deleted/10)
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
