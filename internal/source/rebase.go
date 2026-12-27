package source

import (
	"context"
	"slices"

	"github.com/klarkxy/margo/internal/diff"
)

// Compare the patch without copying large deletions. Identical lines at
// different offsets can still refer to different occurrences of a block.
func (input *ReviewInput) sameRebasedPatch(ctx context.Context, oldBase string, a, b *diff.File) bool {
	if a.Status != b.Status || a.OldPath != b.OldPath || a.Path != b.Path ||
		a.OldMode != b.OldMode || a.NewMode != b.NewMode || a.Added != b.Added || a.Deleted != b.Deleted ||
		len(a.Hunks) != len(b.Hunks) {
		return false
	}
	shifted := false
	for i, x := range a.Hunks {
		y := b.Hunks[i]
		if !slices.EqualFunc(x.Lines, y.Lines, func(l, r diff.Line) bool {
			return l.Kind == r.Kind && l.Text == r.Text && l.NoEOL == r.NoEOL
		}) {
			return false
		}
		if x.BaseStart != y.BaseStart || x.HeadStart != y.HeadStart {
			// A shifted hunk may gain a label from upstream lines.
			// Verify the offset against the base edits below.
			shifted = true
		} else if x.Section != y.Section {
			// Another function can now occupy the original coordinates.
			return false
		}
	}
	if !shifted {
		return true
	}
	if oldBase == input.MergeBase {
		return false
	}

	// Only read the upstream edits for an otherwise identical, shifted
	// patch. A rename in the PR still refers to the original base path.
	path := a.OldPath
	if path == "" {
		path = a.Path
	}
	upstream, err := readDiff(ctx, input.MainDir, "-U0", "--no-renames", oldBase, input.MergeBase, "--", ":(literal)"+path)
	if err != nil || len(upstream.Files) != 1 {
		return false
	}
	edits := upstream.Files[0].Hunks
	offset := 0
	for i, x := range a.Hunks {
		// A zero-context insertion starts after the indicated base line.
		for len(edits) > 0 && edits[0].BaseStart+max(1, edits[0].BaseCount) <= x.BaseStart {
			offset += edits[0].HeadCount - edits[0].BaseCount
			edits = edits[1:]
		}
		y := b.Hunks[i]
		if x.BaseStart+offset != y.BaseStart || x.HeadStart+offset != y.HeadStart {
			return false
		}
	}
	return true
}
