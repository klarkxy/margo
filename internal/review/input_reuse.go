package review

import (
	"fmt"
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

func surveyChecklistSectionBody(surveyTask string) string {
	const header = "## Language and domain checklists"
	idx := strings.Index(surveyTask, header)
	if idx < 0 {
		return ""
	}
	section := surveyTask[idx:]
	if end := strings.Index(section, "\n\nDo not judge."); end >= 0 {
		section = section[:end]
	}
	return section
}

// extractChecklistRuleBodies extracts the individual unwrapped checklist bodies
// from a rendered checklist string (either one bare checklist or one or more
// <rules for="...">...</rules> blocks). Returns ok=false if the string contains
// truncation/omission notices so truncated blocks are not falsely treated as
// covered.
func extractChecklistRuleBodies(body string) (rules []string, ok bool) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, false
	}
	if strings.Contains(body, strings.TrimSpace(checklistTruncateNote)) ||
		strings.Contains(body, strings.TrimSpace(checklistOmittedNotice)) {
		return nil, false
	}
	if !strings.HasPrefix(body, "<rules for=\"") {
		return []string{body}, true
	}
	rest := body
	for len(rest) > 0 {
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, "<rules for=\"") {
			return nil, false
		}
		openEnd := strings.Index(rest, "\">\n")
		if openEnd < 0 {
			return nil, false
		}
		afterOpen := rest[openEnd+len("\">\n"):]
		closeIdx := strings.Index(afterOpen, "\n</rules>")
		if closeIdx < 0 {
			return nil, false
		}
		ruleBody := strings.TrimSpace(afterOpen[:closeIdx])
		if ruleBody == "" {
			return nil, false
		}
		rules = append(rules, ruleBody)
		rest = afterOpen[closeIdx+len("\n</rules>"):]
	}
	return rules, len(rules) > 0
}

func checklistHeadings(rules []string) []string {
	var headings []string
	for _, r := range rules {
		line, _, _ := strings.Cut(r, "\n")
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			headings = append(headings, line)
		}
	}
	return headings
}

func (s *checklistSnapshot) directionChecklistForHistory(d Direction, reviewed []*diff.File, history []llm.Message) string {
	if s == nil {
		return ""
	}
	paths, priority := directionChecklistPlan(d, reviewed)
	body := renderChecklistsWithLookup(paths, s.lookup, s.byteCap, priority)
	if len(history) > 0 && len(body) > len(inheritedChecklistInstructions) {
		surveyTask := inheritedSurveyTask(history)
		// Fast path: exact match on the entire survey checklist section.
		section := collapseBlankLines(formatSurveyChecklistSection(body))
		if strings.Contains(surveyTask, section) {
			return "\n\n" + inheritedChecklistInstructions + "\n"
		}
		// Multi-language path: Survey wraps each language in <rules for="...">
		// while a single-language direction renders bare text (or a subset of
		// blocks). Verify every individual unwrapped checklist body appears
		// verbatim inside the inherited survey's checklist section.
		if surveySection := surveyChecklistSectionBody(surveyTask); surveySection != "" {
			if rules, ok := extractChecklistRuleBodies(body); ok {
				allCovered := true
				for _, rule := range rules {
					if !strings.Contains(surveySection, rule) {
						allCovered = false
						break
					}
				}
				if allCovered {
					headings := checklistHeadings(rules)
					if len(headings) > 0 {
						short := fmt.Sprintf("Apply the matching checklist (%s) in the survey task above to the files in your direction. Check for concrete bugs and security issues. Repository rules take precedence. Skip style, formatting, naming and test-coverage nits.", strings.Join(headings, "; "))
						if len(short) < len(body) {
							return "\n\n" + short + "\n"
						}
					}
					return "\n\n" + inheritedChecklistInstructions + "\n"
				}
			}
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
