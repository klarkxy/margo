package runner

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

// GitHub's Compare Commits API caps the files array at 300 entries.
// Any response at or above this threshold may be truncated and must fall back.
const fastNoOpMaxCompareFiles = 300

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
// is a pure linear base-branch merge sync with zero PR-file diff, mode, or
// .gitattributes changes relative to baseline, without running git clone,
// git fetch, worktree creation, or linked-issue discovery.
//
// Scope is intentionally strict and fail-safe:
//   - pr.BaseSHA must be the unique merge base of (pr.BaseSHA, pr.HeadSHA)
//     (behind_by == 0), ruling out conflicts, criss-cross merge bases, and
//     zero-net-diff squash merges.
//   - baseline.HeadSHA..pr.HeadSHA and baseline.BaseSHA..pr.BaseSHA must be
//     linear, untruncated (< 300 files), and disjoint from every PR file
//     (proving both OldMode and NewMode are unchanged), with no .gitattributes
//     changes in baseline.HeadSHA..pr.HeadSHA.
//
// On any uncertainty, rebase/diverged history, truncation, behind-base target,
// or API failure it returns false so the caller falls back to the Git pipeline.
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
	// Require pr.BaseSHA to be an ancestor of pr.HeadSHA so pr.BaseSHA is the
	// unique best merge base (no conflict, no criss-cross virtual base, and
	// zero net diff iff len(curr.Files) == 0).
	if curr.BehindBy != 0 || !strings.EqualFold(curr.MergeBaseSHA, pr.BaseSHA) ||
		curr.Status == "identical" || curr.Status == "behind" ||
		len(curr.Files) == 0 || len(curr.Files) >= fastNoOpMaxCompareFiles {
		return false
	}

	// Run the remaining independent compares concurrently (1 RTT) so preflight
	// stays well inside the freshness window.
	needBaseDelta := !strings.EqualFold(baseline.BaseSHA, pr.BaseSHA)
	var (
		prev, delta, baseDelta          gh.CompareResult
		prevErr, deltaErr, baseDeltaErr error
		wg                              sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		prev, prevErr = client.CompareCommits(ctx, owner, repo, baseline.BaseSHA, baseline.HeadSHA)
	}()
	go func() {
		defer wg.Done()
		delta, deltaErr = client.CompareCommits(ctx, owner, repo, baseline.HeadSHA, pr.HeadSHA)
	}()
	if needBaseDelta {
		wg.Add(1)
		go func() {
			defer wg.Done()
			baseDelta, baseDeltaErr = client.CompareCommits(ctx, owner, repo, baseline.BaseSHA, pr.BaseSHA)
		}()
	}
	wg.Wait()
	if ctx.Err() != nil || prevErr != nil || deltaErr != nil || baseDeltaErr != nil {
		return false
	}

	if prev.BehindBy != 0 || !strings.EqualFold(prev.MergeBaseSHA, baseline.BaseSHA) ||
		len(prev.Files) != len(curr.Files) || len(prev.Files) >= fastNoOpMaxCompareFiles {
		return false
	}
	if !compareFilesIdentical(prev.Files, curr.Files) {
		return false
	}

	if delta.Status != "ahead" || delta.BehindBy != 0 ||
		!strings.EqualFold(delta.MergeBaseSHA, baseline.HeadSHA) ||
		len(delta.Files) >= fastNoOpMaxCompareFiles {
		return false
	}
	if needBaseDelta {
		if baseDelta.Status != "ahead" || baseDelta.BehindBy != 0 ||
			!strings.EqualFold(baseDelta.MergeBaseSHA, baseline.BaseSHA) ||
			len(baseDelta.Files) >= fastNoOpMaxCompareFiles {
			return false
		}
	}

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
		if prPaths[f.Filename] || (f.PreviousFilename != "" && prPaths[f.PreviousFilename]) {
			return false
		}
	}
	if needBaseDelta {
		for _, f := range baseDelta.Files {
			if prPaths[f.Filename] || (f.PreviousFilename != "" && prPaths[f.PreviousFilename]) {
				return false
			}
		}
	}
	return true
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
		if changed <= 0 || changed > source.MaxDiffFileLines {
			return false
		}
		totalLines += changed
		if totalLines > source.MaxDiffReviewLines {
			return false
		}
		if x.Patch == "" || x.Patch != y.Patch {
			return false
		}
	}
	return true
}
