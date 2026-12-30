package runner

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func sanitizeInlineText(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "`", "'").Replace(strings.TrimSpace(s))
	return strings.Join(strings.Fields(s), " ")
}

func targetBaseLabel(input *source.ReviewInput) string {
	ref := sanitizeInlineText(input.BaseRef)
	sha := shortSHA(sanitizeInlineText(input.BaseTip))
	switch {
	case ref != "" && sha != "":
		return fmt.Sprintf("`%s` (`%s`)", ref, sha)
	case ref != "":
		return fmt.Sprintf("`%s`", ref)
	case sha != "":
		return fmt.Sprintf("`%s`", sha)
	default:
		return "base"
	}
}

func zeroNetDiffWarning(input *source.ReviewInput) string {
	head := shortSHA(strings.TrimSpace(input.Head))
	base := targetBaseLabel(input)
	msg := fmt.Sprintf("Zero net diff detected: merging `%s` into current target branch %s produces no file changes", head, base)
	if input.BehindBase > 0 {
		noun := "commits"
		if input.BehindBase == 1 {
			noun = "commit"
		}
		msg += fmt.Sprintf(" (%d %s behind base)", input.BehindBase, noun)
	}
	msg += "; changes appear already applied or squash-merged on the target branch."
	return msg
}

func zeroNetDiffSummary(language string, input *source.ReviewInput) string {
	head := shortSHA(strings.TrimSpace(input.Head))
	base := targetBaseLabel(input)
	switch language {
	case "zh":
		return fmt.Sprintf("将当前提交 `%s` 合并到最新目标分支 %s 后净改动为空，变更可能已通过 squash merge 或其他提交合入目标分支，或本 PR 无实际变更；请确认是否关闭或重新 rebase。", head, base)
	case "ja":
		return fmt.Sprintf("現在のコミット `%s` を最新のターゲットブランチ %s にマージしても実質差分がありません。すでに squash merge 等で取り込み済みか、実質的な変更がない可能性があります。クローズまたはリベースが必要か確認してください。", head, base)
	default:
		return fmt.Sprintf("Merging `%s` into current target branch %s produces zero net changes. These changes appear to have already been applied or squash-merged into the target branch, or the PR contains no net diff; please confirm whether to close or rebase.", head, base)
	}
}

func zeroNetDiffExcluded(input *source.ReviewInput) []sink.ExcludedFile {
	if input == nil || input.Diff == nil {
		return nil
	}
	if input.Anchor == nil {
		return sink.ExcludedFiles(input.Diff)
	}
	byPath := make(map[string]diff.ExclusionReason)
	for _, f := range input.Diff.Excluded() {
		byPath[f.Path] = f.ExcludedReason
	}
	for _, f := range input.Anchor.Excluded() {
		if _, exists := byPath[f.Path]; !exists {
			byPath[f.Path] = f.ExcludedReason
		}
	}
	out := make([]sink.ExcludedFile, 0, len(byPath))
	for path, reason := range byPath {
		out = append(out, sink.ExcludedFile{Path: path, Reason: reason})
	}
	slices.SortFunc(out, func(a, b sink.ExcludedFile) int { return cmp.Compare(a.Path, b.Path) })
	return out
}

func zeroNetDiffReviewResult(input *source.ReviewInput, language, model, effort, modelSource string) review.Result {
	return review.Result{
		Model:       model,
		Effort:      effort,
		ModelSource: modelSource,
		Assessment: &finding.Assessment{
			Verdict: sink.VerdictNeedsDecision,
			Summary: zeroNetDiffSummary(language, input),
		},
		Findings: []finding.Finding{},
		Excluded: zeroNetDiffExcluded(input),
		Warnings: []string{zeroNetDiffWarning(input)},
	}
}

// A selected delta can hide an excluded full patch. Keep that coverage
// separate from the exclusions shown to reviewers. A non-nil empty list
// distinguishes a checked incremental scope from an older draft.
func draftSizeExclusions(input *source.ReviewInput, excluded []store.DraftExcluded) []string {
	var paths []string
	if input.Anchor != nil {
		paths = []string{}
		for _, f := range input.Anchor.Files {
			if f.ExcludedReason == diff.ExclusionSizeLimit {
				paths = append(paths, f.Path)
			}
		}
	}
	paths = append(paths, input.DeferredSizePaths...)

	// JSON replaces invalid UTF-8 bytes. Encode only ambiguous names,
	// including literal replacement characters. Git paths cannot contain
	// NUL, so this prefix cannot collide with an existing path.
	encoded := make(map[string]bool)
	for i, path := range paths {
		if strings.ContainsRune(path, utf8.RuneError) {
			paths[i] = "\x00" + strconv.Quote(path)
			encoded[path] = true
		}
	}
	for _, item := range excluded {
		if item.Reason == diff.ExclusionSizeLimit && strings.ContainsRune(item.Path, utf8.RuneError) && !encoded[item.Path] {
			paths = append(paths, "\x00"+strconv.Quote(item.Path))
		}
	}
	return paths
}

func postedSizeExclusions(draft store.Draft) source.SizeExclusions {
	if draft.Since != "" && draft.AnchorSizeExcluded == nil {
		return nil
	}
	paths := make(source.SizeExclusions, len(draft.AnchorSizeExcluded))
	// Several distinct Git paths can have the same public JSON spelling.
	rendered := make(map[string][]string)
	for _, path := range draft.AnchorSizeExcluded {
		if raw, ok := strings.CutPrefix(path, "\x00"); ok {
			original, err := strconv.Unquote(raw)
			if err != nil {
				return nil
			}
			key := string([]rune(original))
			rendered[key] = append(rendered[key], original)
			path = original
		} else if strings.ContainsRune(path, utf8.RuneError) {
			return nil // A legacy path may have lost bytes on disk.
		}
		paths[path] = true
	}
	for _, item := range draft.Excluded {
		blocked := item.Reason == diff.ExclusionSizeLimit
		if strings.ContainsRune(item.Path, utf8.RuneError) {
			originals := rendered[string([]rune(item.Path))]
			if blocked && len(originals) == 0 {
				return nil
			}
			// When public names collide, conservatively recheck a new
			// blocker if any of those paths had a different reason.
			if !blocked {
				for _, original := range originals {
					paths[original] = false
				}
			}
		} else if blocked || paths.Pending(item.Path) {
			paths[item.Path] = blocked
		}
	}
	delete(paths, "")
	return paths
}

func hasBlockingExclusion(set *diff.Set) bool {
	if set == nil {
		return false
	}
	for _, f := range set.Excluded() {
		if f.ExcludedReason.BlocksApproval() {
			return true
		}
	}
	return false
}

func isNoOpIncremental(ctx context.Context, req PRRequest, input *source.ReviewInput, priors []source.PriorFinding, discussionReadFailed bool) bool {
	if req.Target != nil || !req.SkipNoOp || input == nil {
		return false
	}
	if input.MergeStatus == source.MergeStatusConflict {
		return false
	}
	if input.Since == "" || input.Anchor == nil || len(req.Pending) > 0 {
		return false
	}
	if len(input.Diff.Reviewed()) > 0 || hasBlockingExclusion(input.Diff) {
		return false
	}
	if len(priors) == 0 {
		return true
	}
	if discussionReadFailed {
		return false
	}
	return !priorsNeedRecheck(ctx, input, priors)
}

func priorsNeedRecheck(ctx context.Context, input *source.ReviewInput, priors []source.PriorFinding) bool {
	for _, p := range priors {
		if len(p.Replies) > 0 {
			return true
		}
	}
	changed, err := source.ChangedFilesBetween(ctx, input.MainDir, input.Since, input.Head)
	if err != nil {
		return true
	}
	changedSet := make(map[string]bool, len(changed))
	for _, p := range changed {
		changedSet[p] = true
	}
	for _, p := range priors {
		if changedSet[p.Finding.Path] {
			return true
		}
		for _, ev := range p.Finding.Evidence {
			if ev.Path != "" && changedSet[ev.Path] {
				return true
			}
		}
	}
	return false
}
