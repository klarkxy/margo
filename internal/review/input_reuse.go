package review

import (
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
)

// Every downstream worker gets either the actual survey transcript or a
// compact one. Only abbreviate material in the inherited task itself. A
// coincidental match in the diff, tool output or model summary is insufficient.
func inheritedSurveyTask(history []llm.Message) string {
	if len(history) < 2 || history[0].Role != "user" || history[1].Role != "assistant" {
		return ""
	}
	parts := history[0].Parts
	if len(parts) != 3 || parts[2].Kind != llm.PartText {
		return ""
	}
	return parts[2].Text
}

const inheritedChecklistInstructions = "Apply the language and domain checklists in the survey task above to the matching files in your direction. Check for concrete bugs and security issues. Repository rules take precedence. Skip style, formatting, naming and test-coverage nits."

func (s *checklistSnapshot) directionChecklistForHistory(d Direction, reviewed []*diff.File, history []llm.Message) string {
	if s == nil {
		return ""
	}
	paths, priority := directionChecklistPlan(d, reviewed)
	body := renderChecklistsWithLookup(paths, s.lookup, s.byteCap, priority)
	if len(history) > 0 && len(body) > len(inheritedChecklistInstructions) {
		// Include the repository-to-file rule mapping and omission notices
		// in the comparison. Never drop a differently scoped checklist.
		section := collapseBlankLines(formatSurveyChecklistSection(body))
		if strings.Contains(inheritedSurveyTask(history), section) {
			return "\n\n" + inheritedChecklistInstructions + "\n"
		}
	}
	return formatReviewChecklistSection(body)
}

func plannerHints(hints string, history []llm.Message) string {
	const reference = "Use the automated change hints from the survey task above and verify them in the code."
	if len(hints) > len(reference) && strings.Contains(inheritedSurveyTask(history), collapseBlankLines(hints)) {
		return reference
	}
	return hints
}
