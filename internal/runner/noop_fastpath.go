package runner

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

const (
	// GitHub's Compare Commits API caps the files array at 300 entries.
	// Any response at or above this threshold may be truncated and must fall back.
	fastNoOpMaxCompareFiles = 300
	// Mirror source.excludeFiles limits so oversized files always take the git path.
	fastNoOpMaxFileLines   = 3000
	fastNoOpMaxReviewLines = 20000
)

func isFullCommitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func hasGeneratedExclusion(d store.Draft) bool {
	for _, item := range d.Excluded {
		if item.Reason == diff.ExclusionGenerated {
			return true
		}
	}
	return false
}

func validFastNoOpStatus(status string) bool {
	switch status {
	case "added", "removed", "modified", "renamed", "copied":
		return true
	default:
		return false
	}
}

func isGitAttributesPath(p string) bool {
	if p == "" {
		return false
	}
	return strings.EqualFold(path.Base(p), ".gitattributes")
}

// CanTryFastNoOpSync reports whether local ledger facts allow attempting the
// zero-fetch GitHub Compare fast path for a watch-mode incremental sync.
// Any incomplete coverage, pending size exclusions, or open/unclear prior
// findings return false so callers fall back without extra API reads.
func CanTryFastNoOpSync(baseline store.Draft, baselineOK bool, rows []store.PRFinding) bool {
	if !baselineOK || !isFullCommitSHA(baseline.BaseSHA) || !isFullCommitSHA(baseline.HeadSHA) {
		return false
	}
	if skippedUnreviewedFiles(baseline) {
		return false
	}
	sinceSizeExcluded := postedSizeExclusions(baseline)
	if sinceSizeExcluded == nil || len(sinceSizeExcluded) > 0 {
		return false
	}
	for _, row := range rows {
		if row.Status == store.PRFindingOpen || row.Status == store.PRFindingUnclear {
			return false
		}
	}
	return true
}

// IsFastNoOpSync proves via GitHub's SHA-pinned Compare API that pr.HeadSHA
// introduces zero PR-file diff changes relative to baseline without running
// git clone, git fetch, worktree creation, or linked-issue discovery.
// On any uncertainty, truncation, conflict, zero-net-diff risk, or API failure
// it returns false so the caller falls back to the normal git pipeline.
func IsFastNoOpSync(ctx context.Context, client *gh.Client, owner, repo string, pr gh.PR, baseline store.Draft) bool {
	if client == nil || ctx.Err() != nil {
		return false
	}
	if pr.State != "open" || pr.Draft {
		return false
	}
	if !isFullCommitSHA(pr.BaseSHA) || !isFullCommitSHA(pr.HeadSHA) ||
		!isFullCommitSHA(baseline.BaseSHA) || !isFullCommitSHA(baseline.HeadSHA) {
		return false
	}
	if strings.EqualFold(pr.HeadSHA, baseline.HeadSHA) {
		return false
	}
	if (pr.Mergeable != nil && !*pr.Mergeable) || strings.EqualFold(pr.MergeableState, "dirty") {
		return false
	}

	curr, err := client.CompareCommits(ctx, owner, repo, pr.BaseSHA, pr.HeadSHA)
	if err != nil {
		return false
	}
	if !isFullCommitSHA(curr.MergeBaseSHA) ||
		curr.Status == "identical" || curr.Status == "behind" ||
		len(curr.Files) == 0 || len(curr.Files) >= fastNoOpMaxCompareFiles {
		return false
	}

	// If the target branch moved past the PR's merge base, require GitHub's
	// explicit mergeable=true and verify at least one PR file was untouched
	// upstream (proving a 3-way merge cannot collapse to zero net diff).
	if curr.BehindBy > 0 || !strings.EqualFold(curr.MergeBaseSHA, pr.BaseSHA) {
		if pr.Mergeable == nil || !*pr.Mergeable {
			return false
		}
		upstream, err := client.CompareCommits(ctx, owner, repo, curr.MergeBaseSHA, pr.BaseSHA)
		if err != nil || len(upstream.Files) >= fastNoOpMaxCompareFiles ||
			upstream.BehindBy != 0 || !strings.EqualFold(upstream.MergeBaseSHA, curr.MergeBaseSHA) {
			return false
		}
		if !hasFileUntouchedUpstream(curr.Files, upstream.Files) {
			return false
		}
	}

	prev, err := client.CompareCommits(ctx, owner, repo, baseline.BaseSHA, baseline.HeadSHA)
	if err != nil {
		return false
	}
	if prev.BehindBy != 0 || !strings.EqualFold(prev.MergeBaseSHA, baseline.BaseSHA) ||
		len(prev.Files) != len(curr.Files) || len(prev.Files) >= fastNoOpMaxCompareFiles {
		return false
	}
	if !compareFilesIdentical(prev.Files, curr.Files) {
		return false
	}

	delta, err := client.CompareCommits(ctx, owner, repo, baseline.HeadSHA, pr.HeadSHA)
	if err != nil || ctx.Err() != nil {
		return false
	}
	needAttrProof := baseline.Since != "" || hasGeneratedExclusion(baseline)
	if delta.Status == "ahead" && delta.BehindBy == 0 &&
		strings.EqualFold(delta.MergeBaseSHA, baseline.HeadSHA) &&
		len(delta.Files) < fastNoOpMaxCompareFiles {
		prPaths := make(map[string]bool, len(curr.Files)*2)
		for _, f := range curr.Files {
			prPaths[f.Filename] = true
			if f.PreviousFilename != "" {
				prPaths[f.PreviousFilename] = true
			}
		}
		for _, f := range delta.Files {
			if isGitAttributesPath(f.Filename) || isGitAttributesPath(f.PreviousFilename) {
				return false
			}
			// Any overlap in baseline.HeadSHA..pr.HeadSHA (including mode-only
			// changes on a PR file) falls back to the full git check.
			if prPaths[f.Filename] || (f.PreviousFilename != "" && prPaths[f.PreviousFilename]) {
				return false
			}
		}
		return true
	}
	if needAttrProof {
		return false
	}
	// Pure rebase (diverged) or a >300-file upstream merge sync after a full
	// baseline with no generated exclusions: prev and curr already proved
	// identical files, blob SHAs, and patches.
	return delta.Status == "diverged" || (delta.Status == "ahead" && delta.BehindBy == 0)
}

func hasFileUntouchedUpstream(prFiles, upstreamFiles []gh.CompareFile) bool {
	touched := make(map[string]bool, len(upstreamFiles)*2)
	for _, f := range upstreamFiles {
		if f.Filename != "" {
			touched[f.Filename] = true
		}
		if f.PreviousFilename != "" {
			touched[f.PreviousFilename] = true
		}
	}
	for _, f := range prFiles {
		if f.Filename == "" || f.Patch == "" {
			continue
		}
		if !touched[f.Filename] && (f.PreviousFilename == "" || !touched[f.PreviousFilename]) {
			return true
		}
	}
	return false
}

func compareFilesIdentical(prevFiles, currFiles []gh.CompareFile) bool {
	if len(prevFiles) == 0 || len(prevFiles) != len(currFiles) {
		return false
	}
	a := slices.Clone(prevFiles)
	b := slices.Clone(currFiles)
	sortCompare := func(x, y gh.CompareFile) int {
		if c := cmp.Compare(x.Filename, y.Filename); c != 0 {
			return c
		}
		if c := cmp.Compare(x.PreviousFilename, y.PreviousFilename); c != 0 {
			return c
		}
		return cmp.Compare(x.Status, y.Status)
	}
	slices.SortFunc(a, sortCompare)
	slices.SortFunc(b, sortCompare)

	totalLines := 0
	for i := range a {
		x, y := a[i], b[i]
		if x.Filename == "" || x.Filename != y.Filename || x.PreviousFilename != y.PreviousFilename {
			return false
		}
		if i > 0 && a[i-1].Filename == x.Filename {
			return false
		}
		if !validFastNoOpStatus(x.Status) || x.Status != y.Status {
			return false
		}
		if x.SHA == "" || x.SHA != y.SHA {
			return false
		}
		if x.Additions < 0 || x.Deletions < 0 || x.Changes < 0 ||
			x.Additions != y.Additions || x.Deletions != y.Deletions || x.Changes != y.Changes {
			return false
		}
		changed := x.Additions + x.Deletions
		if changed <= 0 || changed > fastNoOpMaxFileLines {
			return false
		}
		totalLines += changed
		if totalLines > fastNoOpMaxReviewLines {
			return false
		}
		if x.Patch == "" || x.Patch != y.Patch {
			return false
		}
	}
	return true
}
