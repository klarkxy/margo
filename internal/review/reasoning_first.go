package review

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/source"
)

// Experiments holds review experiment and verification flags for paired A/B
// evaluation and runtime configuration without altering the L0-L2 prompt cache prefix.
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

// Any reports whether any experiment flag is active.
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
          "existing_code": { "type": "string" },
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
          "severity": { "enum": ["critical", "error", "warning", "info"] }
        }
      }
    }`

const reasoningFirstFindingsFormat = `{
  "findings": [
    {
      "path": "path/to/file",
      "start_line": 1,
      "end_line": 1,
      "existing_code": "optional verbatim head-side code line(s) at start_line..end_line",
      "title": "...",
      "scenario": "...",
      "evidence": [
        { "path": "path/to/file", "start_line": 1, "end_line": 1, "note": "..." }
      ],
      "example": "...",
      "fix": "...",
      "kind": "bug | security | investigate",
      "severity": "critical | error | warning | info"
    }
  ]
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

func directionsSchemaFor(reasoningFirst bool) json.RawMessage {
	return directionsSchemaForMax(reasoningFirst, maxDirections)
}

func directionsSchemaForMax(reasoningFirst bool, maxDirs int) json.RawMessage {
	if maxDirs <= 0 {
		maxDirs = maxDirections
	}
	if !reasoningFirst {
		return directionsSchemaWithMax(maxDirs)
	}
	return json.RawMessage(fmt.Sprintf(`{
  "type": "object",
  "required": ["directions"],
  "properties": {
    "directions": {
      "type": "array",
      "minItems": 1,
      "maxItems": %d,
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
    "assessment": %s
  }
}`, maxDirs, reasoningFirstAssessmentPropertyJSON))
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

func directionTaskWithOptions(directions []Direction, index int, language, checklistsSection string, reasoningFirst bool) string {
	return directionTaskWithBudget(directions, index, language, checklistsSection, reasoningFirst, defaultDirectionMaxTurns)
}

func directionTaskWithBudget(directions []Direction, index int, language, checklistsSection string, reasoningFirst bool, maxTurns int) string {
	if maxTurns <= 0 {
		maxTurns = defaultDirectionMaxTurns
	}
	if !reasoningFirst {
		return directionTask(directions, index, language, checklistsSection, maxTurns)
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
		"DIRECTION_MAX_TURNS": fmt.Sprint(maxTurns),
		"FINDINGS_FORMAT":     reasoningFirstFindingsFormat,
		"LANGUAGE":            languageName(language),
	})
	return collapseBlankLines(task)
}

func planTaskWithOptions(input *source.ReviewInput, hints, language string, reasoningFirst bool) string {
	return planTaskWithOptionsAndMax(input, hints, language, reasoningFirst, reviewScaleBudgetFor(input, "").MaxDirections)
}

func planTaskWithOptionsAndMax(input *source.ReviewInput, hints, language string, reasoningFirst bool, maxDirs int) string {
	base := planTaskWithHintsAndMax(input, hints, language, maxDirs)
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
