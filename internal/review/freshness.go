package review

import (
	"fmt"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
)

// initialExcludedFiles selects the excluded files to report for a review.
// In full reviews this is input.Diff. In incremental reviews (input.Anchor != nil),
// all exclusions from the incremental diff are reported, plus non-blocking exclusions
// (e.g., lockfile, binary, generated, sensitive path) from the full PR anchor for
// files not present in the incremental diff. Untouched approval-blocking exclusions
// such as size limit on the full PR anchor are not carried over so they do not
// repeatedly force needs-decision on unrelated follow-up pushes.
func initialExcludedFiles(input *source.ReviewInput) []sink.ExcludedFile {
	if input == nil || input.Diff == nil {
		return nil
	}
	if input.Anchor == nil {
		return sink.ExcludedFiles(input.Diff)
	}
	inDiff := make(map[string]bool, len(input.Diff.Files))
	for _, f := range input.Diff.Files {
		inDiff[f.Path] = true
	}
	out := sink.ExcludedFiles(input.Diff)
	for _, f := range input.Anchor.Excluded() {
		if inDiff[f.Path] || f.ExcludedReason.BlocksApproval() {
			continue
		}
		out = append(out, sink.ExcludedFile{Path: f.Path, Reason: f.ExcludedReason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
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
	if len(input.ConflictFiles) > 0 {
		const maxShow = 10
		shown := input.ConflictFiles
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
	note := conflictSummaryNote(language, target, input.ConflictFiles)
	result.Assessment.Summary = strings.TrimSpace(result.Assessment.Summary + " " + note)
}

func conflictBaseLabel(input *source.ReviewInput) string {
	ref := strings.TrimSpace(input.BaseRef)
	sha := shortRev(strings.TrimSpace(input.BaseTip))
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
