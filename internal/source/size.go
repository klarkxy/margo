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

// SizeExclusions tracks paths still awaiting a full review. A true value
// means the last review reported a size limit. A false value keeps the
// pending patch through another exclusion without hiding a new size blocker.
type SizeExclusions map[string]bool

func (s SizeExclusions) Pending(path string) bool {
	_, ok := s[path]
	return ok
}

// A file added in the PR and renamed on a later push still looks like an
// addition relative to the base. Use the previous-head diff for that edge.
func sizeRenames(ctx context.Context, dir, since, head string, delta *diff.Set) (map[rawKey]string, error) {
	if delta != nil {
		renames := make(map[rawKey]string)
		for _, f := range delta.Files {
			if f.OldPath != "" {
				renames[rawKey{path: f.Path, move: 'R'}] = f.OldPath
			}
		}
		return renames, nil
	}
	raw, err := gitRun(ctx, dir, "diff", "--raw", "-z", "--find-renames", "--diff-filter=R", "--no-relative", "--no-ext-diff", since, head)
	if err != nil {
		return nil, err
	}
	renames, _, err := rawReviewPaths(strings.TrimSuffix(raw, "\x00"))
	return renames, err
}

// Match prior size exclusions against the full PR. Keep an outstanding
// patch through a temporary change of exclusion reason. Only its current
// reason belongs in the public review. A vanished patch drops out naturally.
func (input *ReviewInput) trackSizeExclusions(ctx context.Context, since string, previous SizeExclusions, delta *diff.Set) bool {
	if len(previous) == 0 {
		return false
	}
	missing := len(previous)
	var candidates []*diff.File
	restored := false
	match := func(f *diff.File) {
		if f.ExcludedReason == "" {
			restored = true
		} else {
			input.DeferredSizePaths = append(input.DeferredSizePaths, f.Path)
		}
	}
	for _, f := range input.Diff.Files {
		// A rewrite followed by a rename can look like delete/add
		// against the base, but like a rename between the two heads.
		// Only a path still present at head rules out that rename.
		if previous.Pending(f.Path) && f.Status != diff.StatusDeleted {
			missing--
		}
		if f.ExcludedReason == diff.ExclusionSizeLimit {
			continue // Already recorded by the current review.
		}
		if previous.Pending(f.Path) || previous.Pending(f.OldPath) {
			match(f)
		} else {
			candidates = append(candidates, f)
		}
	}
	if missing > 0 && len(candidates) > 0 && since != "" && since != input.Head {
		renames, err := sizeRenames(ctx, input.MainDir, since, input.Head, delta)
		for _, f := range candidates {
			// An unavailable previous head cannot certify partial coverage.
			if err != nil || previous.Pending(renames[rawKey{path: f.Path, move: 'R'}]) {
				match(f)
			}
		}
	}
	return restored
}
