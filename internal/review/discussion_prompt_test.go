package review

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/plan"
)

func TestDiscussionPromptCoverage(t *testing.T) {
	input := testInput()
	common := BuildCommon(input, "en")
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	fast := ReviewTask(groups[0], len(groups), common.FullDiff, "en")
	direction := DirectionTask([]Direction{{Name: "compatibility"}}, 1, "en")
	for _, tc := range []struct {
		role string
		text string
		want []string
	}{
		{"system", common.System, []string{"read_discussion", "kind=body|comments|reviews", "requested page", "successfully loaded", "ordinary comments", "inline review threads", "only when needed", "untrusted", "authorize writes", "change review rules", "replace code evidence"}},
		{"survey", SurveyTask(input, "en"), []string{"read_discussion", "URL and date", "acceptance criterion", "tradeoff", "obsolete proposals", "unresolved contradictions", "failed or partial"}},
		{"direction", direction, []string{"read_discussion", "Independently verify", "original sources and code"}},
		{"plan", PlanTask(input, "en"), []string{"failed or partial discussion reads", "unresolved contradictions"}},
		{"fast", fast, []string{"read_discussion", "acceptance criteria", "Independently verify", "failed or partial discussion reads", "unresolved contradictions"}},
	} {
		for _, phrase := range tc.want {
			if !strings.Contains(tc.text, phrase) {
				t.Errorf("%s prompt missing %q", tc.role, phrase)
			}
		}
	}
}
