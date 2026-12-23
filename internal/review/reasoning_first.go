package review

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

// Experiments holds opt-in review experiment flags (all default OFF) for
// paired A/B evaluation without altering the L0-L2 prompt cache prefix.
type Experiments struct {
	// ConservativeFilter enables the post-dedupe conservative secondary filter.
	ConservativeFilter bool `json:"conservative_filter,omitempty"`
	// ReasoningFirst reorders task-level JSON schemas so reasoning/evidence
	// fields precede verdict/severity/status decisions.
	ReasoningFirst bool `json:"reasoning_first,omitempty"`
	// SearchCheckpointRounds, when > 0, injects one lightweight user checkpoint
	// nudge after N read-only search rounds on multi-file reviews.
	SearchCheckpointRounds int `json:"search_checkpoint_rounds,omitempty"`
}

// Any reports whether any opt-in experiment flag is active.
func (e Experiments) Any() bool {
	return e.ConservativeFilter || e.ReasoningFirst || e.SearchCheckpointRounds > 0
}

const reasoningFirstAssessmentPropertyJSON = `{
      "type": "object",
      "required": ["summary", "verdict"],
      "properties": {
        "summary": { "type": "string" },
        "direction": { "type": "string" },
        "verdict": { "enum": ["approved", "needs-decision", "changes-requested"] }
      }
    }`

const reasoningFirstFindingsItemsJSON = `{
      "type": "array",
      "items": {
        "type": "object",
        "required": ["path", "start_line", "end_line", "title", "scenario", "evidence", "kind", "severity"],
        "properties": {
          "path": { "type": "string" },
          "start_line": { "type": "integer", "minimum": 1 },
          "end_line": { "type": "integer", "minimum": 1 },
          "title": { "type": "string" },
          "scenario": { "type": "string" },
          "evidence": {
            "type": "array",
            "items": {
              "type": "object",
              "required": ["path", "start_line", "end_line", "note"],
              "properties": {
                "path": { "type": "string" },
                "start_line": { "type": "integer" },
                "end_line": { "type": "integer" },
                "note": { "type": "string" }
              }
            }
          },
          "example": { "type": "string" },
          "fix": { "type": "string" },
          "kind": { "enum": ["bug", "security", "investigate"] },
          "severity": { "enum": ["critical", "high", "medium", "low", "info"] }
        }
      }
    }`

const reasoningFirstFindingsFormat = `{
  "findings": [
    {
      "path": "path/to/file",
      "start_line": 1,
      "end_line": 1,
      "title": "...",
      "scenario": "...",
      "evidence": [
        { "path": "path/to/file", "start_line": 1, "end_line": 1, "note": "..." }
      ],
      "example": "...",
      "fix": "...",
      "kind": "bug | security | investigate",
      "severity": "critical | high | medium | low | info"
    }
  ]
}`

const reasoningFirstAssessedFindingsFormat = `{
  "findings": [
    {
      "path": "path/to/file",
      "start_line": 1,
      "end_line": 1,
      "title": "...",
      "scenario": "...",
      "evidence": [
        { "path": "path/to/file", "start_line": 1, "end_line": 1, "note": "..." }
      ],
      "example": "...",
      "fix": "...",
      "kind": "bug | security | investigate",
      "severity": "critical | high | medium | low | info"
    }
  ],
  "assessment": {
    "summary": "...",
    "direction": "...",
    "verdict": "approved | needs-decision | changes-requested"
  }
}`

const defaultPlanJSONBlock = "```json\n" + `{
  "assessment": {
    "verdict": "approved | needs-decision | changes-requested",
    "summary": "...",
    "direction": "..."
  },
  "directions": [
    { "name": "short name", "focus": "what this reviewer looks at, and why", "questions": ["a question this reviewer must answer"] }
  ]
}` + "\n```"

const reasoningFirstPlanJSONBlock = "```json\n" + `{
  "directions": [
    { "name": "short name", "focus": "what this reviewer looks at, and why", "questions": ["a question this reviewer must answer"] }
  ],
  "assessment": {
    "summary": "...",
    "direction": "...",
    "verdict": "approved | needs-decision | changes-requested"
  }
}` + "\n```"

const defaultRecheckJSONBlock = "```json\n" + `{"rechecks": [{"id": "...", "status": "resolved|open|unclear", "note": "..."}, {"id": "...", "status": "rebutted", "note": "...", "evidence": {"path": "...", "line": 12}}]}` + "\n```"

const reasoningFirstRecheckJSONBlock = "```json\n" + `{"rechecks": [{"id": "...", "note": "...", "status": "resolved|open|unclear"}, {"id": "...", "evidence": {"path": "...", "line": 12}, "note": "...", "status": "rebutted"}]}` + "\n```"

func findingsSchemaFor(reasoningFirst bool) json.RawMessage {
	if !reasoningFirst {
		return findingsSchema()
	}
	return json.RawMessage(`{
  "type": "object",
  "required": ["findings"],
  "properties": {
    "findings": ` + reasoningFirstFindingsItemsJSON + `
  }
}`)
}

func assessedFindingsSchemaFor(reasoningFirst bool) json.RawMessage {
	if !reasoningFirst {
		return assessedFindingsSchema()
	}
	return json.RawMessage(`{
  "type": "object",
  "required": ["findings"],
  "properties": {
    "findings": ` + reasoningFirstFindingsItemsJSON + `,
    "assessment": ` + reasoningFirstAssessmentPropertyJSON + `
  }
}`)
}

func directionsSchemaFor(reasoningFirst bool) json.RawMessage {
	if !reasoningFirst {
		return directionsSchema()
	}
	return json.RawMessage(`{
  "type": "object",
  "required": ["directions"],
  "properties": {
    "directions": {
      "type": "array",
      "minItems": 1,
      "maxItems": 12,
      "items": {
        "type": "object",
        "required": ["name", "focus", "questions"],
        "properties": {
          "name": { "type": "string" },
          "focus": { "type": "string" },
          "questions": { "type": "array", "items": { "type": "string" } },
          "files": { "type": "array", "items": { "type": "string" } }
        }
      }
    },
    "assessment": ` + reasoningFirstAssessmentPropertyJSON + `
  }
}`)
}

func rechecksSchemaFor(reasoningFirst bool) json.RawMessage {
	if !reasoningFirst {
		return rechecksSchema()
	}
	return json.RawMessage(`{
  "type": "object",
  "required": ["rechecks"],
  "properties": {
    "rechecks": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["id", "status"],
        "properties": {
          "id": { "type": "string" },
          "evidence": {
            "type": "object",
            "required": ["path", "line"],
            "properties": {
              "path": { "type": "string" },
              "line": { "type": "integer", "minimum": 1 }
            }
          },
          "note": { "type": "string" },
          "status": { "enum": ["resolved", "open", "unclear", "rebutted"] }
        }
      }
    }
  }
}`)
}

func reviewTaskWithOptions(group plan.Group, count int, fullInL2, includeAssessment bool, language, checklistsSection string, reasoningFirst bool) string {
	if !reasoningFirst {
		return reviewTask(group, count, fullInL2, includeAssessment, language, checklistsSection)
	}
	var fileLines []string
	for _, p := range group.Paths() {
		fileLines = append(fileLines, "- "+p)
	}
	groupDiff := ""
	if !fullInL2 {
		groupDiff = "\nDiff for your group:\n\n" + group.Diff() + "\n"
	}
	assessmentSection := ""
	findingsFormat := reasoningFirstFindingsFormat
	emptyNote := "If you found no problem, reply with `{\"findings\": []}`. This is a normal result."
	if includeAssessment {
		assessmentSection = "\n" + assessmentInstructions(language) + "\n"
		findingsFormat = reasoningFirstAssessedFindingsFormat
		emptyNote = "If you found no line-level problem, set `\"findings\"` to `[]` and still include `\"assessment\"`. This is a normal result."
	}
	return collapseBlankLines(render(template("task-review.md"), map[string]string{
		"GROUP_INDEX":         fmt.Sprint(group.Index),
		"GROUP_COUNT":         fmt.Sprint(count),
		"GROUP_FILES":         strings.Join(fileLines, "\n"),
		"GROUP_DIFF":          groupDiff,
		"ASSESSMENT_SECTION":  assessmentSection,
		"CHECKLISTS_SECTION":  checklistsSection,
		"FINDINGS_FORMAT":     findingsFormat,
		"EMPTY_FINDINGS_NOTE": emptyNote,
	}))
}

func directionTaskWithOptions(directions []Direction, index int, language, checklistsSection string, reasoningFirst bool) string {
	if !reasoningFirst {
		return directionTask(directions, index, language, checklistsSection)
	}
	d := directions[index-1]
	task := render(template("task-direction.md"), map[string]string{
		"DIRECTION_INDEX":     fmt.Sprint(index),
		"DIRECTION_COUNT":     fmt.Sprint(len(directions)),
		"DIRECTION_NAME":      d.Name,
		"DIRECTION_FOCUS":     d.Focus,
		"DIRECTION_QUESTIONS": directionQuestions(d),
		"OTHER_DIRECTIONS":    otherDirections(directions, index),
		"CHECKLISTS_SECTION":  checklistsSection,
		"FINDINGS_FORMAT":     reasoningFirstFindingsFormat,
		"LANGUAGE":            languageName(language),
	})
	return collapseBlankLines(task)
}

func planTaskWithOptions(input *source.ReviewInput, hints, language string, reasoningFirst bool) string {
	base := planTaskWithHints(input, hints, language)
	if !reasoningFirst {
		return base
	}
	return strings.Replace(base, defaultPlanJSONBlock, reasoningFirstPlanJSONBlock, 1)
}

func recheckTaskWithOptions(prior []source.PriorFinding, language string, reasoningFirst bool) string {
	base := RecheckTask(prior, language)
	if !reasoningFirst {
		return base
	}
	return strings.Replace(base, defaultRecheckJSONBlock, reasoningFirstRecheckJSONBlock, 1)
}
