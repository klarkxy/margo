package review

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
)

// initialExcludedFiles selects the excluded files to report for a review.
// In full reviews this is input.Diff. In incremental reviews (input.Anchor != nil),
// all exclusions from input.Diff are included together with exclusions from the
// full PR anchor that were not already excluded in input.Diff. Keeping
// approval-blocking exclusions (such as size limit on unreviewed handwritten
// files) from input.Anchor prevents incremental pushes from bypassing approval
// gates; generated/minified bundles are classified as ExclusionGenerated
// (non-blocking) on both Diff and Anchor.
func initialExcludedFiles(input *source.ReviewInput) []sink.ExcludedFile {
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

func sanitizeInlineLabel(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "`", "'").Replace(strings.TrimSpace(s))
	return strings.Join(strings.Fields(s), " ")
}

func applyMergeConflictOutcome(result *Result, input *source.ReviewInput, language string) {
	if result == nil || input == nil || input.MergeStatus != source.MergeStatusConflict {
		return
	}
	target := conflictBaseLabel(input)
	warn := fmt.Sprintf("Merge conflict detected against current target branch %s", target)
	if input.BehindBase > 0 {
		noun := "commits"
		if input.BehindBase == 1 {
			noun = "commit"
		}
		warn += fmt.Sprintf(" (%d %s behind)", input.BehindBase, noun)
	}
	sanitizedFiles := make([]string, 0, len(input.ConflictFiles))
	for _, f := range input.ConflictFiles {
		if clean := sanitizeInlineLabel(f); clean != "" {
			sanitizedFiles = append(sanitizedFiles, clean)
		}
	}
	if len(sanitizedFiles) > 0 {
		const maxShow = 10
		shown := sanitizedFiles
		suffix := ""
		if len(shown) > maxShow {
			suffix = fmt.Sprintf(" (+%d more)", len(shown)-maxShow)
			shown = shown[:maxShow]
		}
		warn += fmt.Sprintf(": %s%s", strings.Join(shown, ", "), suffix)
	}
	warn += ". Rebase or merge the target branch before merging."
	result.Warnings = append(result.Warnings, warn)

	result.Assessment = finding.CloneAssessment(result.Assessment)
	if result.Assessment == nil {
		result.Assessment = &finding.Assessment{}
	}
	if strings.ToLower(strings.TrimSpace(result.Assessment.Verdict)) != sink.VerdictChangesRequested {
		result.Assessment.Verdict = sink.VerdictNeedsDecision
	}
	note := conflictSummaryNote(language, target, sanitizedFiles)
	result.Assessment.Summary = strings.TrimSpace(result.Assessment.Summary + " " + note)
}

func conflictBaseLabel(input *source.ReviewInput) string {
	ref := sanitizeInlineLabel(input.BaseRef)
	sha := shortRev(sanitizeInlineLabel(input.BaseTip))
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

func conflictSummaryNote(language, target string, files []string) string {
	fileList := ""
	if len(files) > 0 {
		const maxShow = 5
		shown := files
		suffix := ""
		if len(shown) > maxShow {
			suffix = fmt.Sprintf(" (+%d)", len(shown)-maxShow)
			shown = shown[:maxShow]
		}
		fileList = strings.Join(shown, ", ") + suffix
	}
	switch language {
	case "zh":
		if fileList != "" {
			return fmt.Sprintf("当前分支与目标分支 %s 存在合并冲突（%s），合并前需要先解决冲突。", target, fileList)
		}
		return fmt.Sprintf("当前分支与目标分支 %s 存在合并冲突，合并前需要先解决冲突。", target)
	case "ja":
		if fileList != "" {
			return fmt.Sprintf("現在のブランチはターゲットブランチ %s とマージ競合しています（%s）。マージ前に競合を解消してください。", target, fileList)
		}
		return fmt.Sprintf("現在のブランチはターゲットブランチ %s とマージ競合しています。マージ前に競合を解消してください。", target)
	default:
		if fileList != "" {
			return fmt.Sprintf("Merge conflict detected against %s (%s); resolve conflicts before merging.", target, fileList)
		}
		return fmt.Sprintf("Merge conflict detected against %s; resolve conflicts before merging.", target)
	}
}
