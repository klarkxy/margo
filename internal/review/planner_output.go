package review

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/structured"
)

var errDecisionBasis = errors.New("re-read the earlier ## Diff section and survey. For needs-decision, supply a top-level decision_basis with the exact path and head_start from a relevant @@ head header. Ask about changed behavior, not how to conduct the review")

// Keep the citation internal. Only the assessment is published.
func validDecisionBasis(raw json.RawMessage, reviewed []*diff.File) bool {
	var reply struct {
		Basis struct {
			Path  string `json:"path"`
			Start *int   `json:"head_start"`
		} `json:"decision_basis"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return false
	}
	hasHunks := false
	for _, file := range reviewed {
		// Match diff.AppendNumberedFile: whole-file deletions show only a notice.
		if file.Status == diff.StatusDeleted {
			continue
		}
		for _, h := range file.Hunks {
			if h == nil {
				continue
			}
			hasHunks = true
			if file.Path == reply.Basis.Path && reply.Basis.Start != nil && h.HeadStart == *reply.Basis.Start {
				return true
			}
		}
	}
	return !hasHunks
}

// Record one outcome per tool-free reply. Never put model content or raw
// validator messages in the metrics artifact.
func (a *AgentMetricsCollector) plannerOutput(result string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.plannerOutputs = append(a.plannerOutputs, result)
}

func plannerValidator(reasoningFirst bool, budget reviewScaleBudget, reviewed []*diff.File, logger agent.Logger, obs *AgentMetricsCollector) func(string) (json.RawMessage, error) {
	schema := directionsSchemaFor(reasoningFirst)
	parse := jsonFinish(schema, logger)
	decisionPending := false
	return func(text string) (json.RawMessage, error) {
		raw, err := parse(text)
		outcome := "accepted"
		if err != nil && len(raw) > 0 {
			if normalized, changes := normalizePlannerReply(raw); len(changes) > 0 {
				raw = normalized
				err = structured.Validate(raw, schema)
				outcome = "normalized:" + strings.Join(changes, ",")
			}
		}
		if err != nil {
			reason := "invalid_json"
			var field *structured.ValidationError
			if errors.As(err, &field) {
				reason = "schema:" + field.Path
			}
			obs.plannerOutput(reason)
			return raw, err
		}
		directions, assessment, err := decodeDirectionsPlan(raw)
		if err != nil {
			obs.plannerOutput("decode")
			return raw, err
		}
		// A retry must resolve the decision, even if it changes the verdict.
		if assessment != nil && assessment.Verdict == finding.AssessmentNeedsDecision {
			decisionPending = true
			if !validDecisionBasis(raw, reviewed) {
				obs.plannerOutput("invalid_decision_basis")
				return raw, errDecisionBasis
			}
		} else if decisionPending && assessment == nil {
			obs.plannerOutput("invalid_decision_basis")
			return raw, errDecisionBasis
		}
		if _, err = checkedDirections(budget, directions, reviewed); err != nil {
			obs.plannerOutput("direction_scope")
			return raw, err
		}
		obs.plannerOutput(outcome)
		return raw, nil
	}
}

// Retry validation after lossless representation changes only. Do not infer
// a verdict, invent missing fields, or silently drop a malformed list item.
func normalizePlannerReply(raw json.RawMessage) (json.RawMessage, []string) {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return raw, nil
	}
	var changes []string
	assessment, _ := obj["assessment"].(map[string]any)
	for _, field := range []string{"summary", "direction"} {
		items, ok := assessment[field].([]any)
		if !ok || len(items) == 0 {
			continue
		}
		lines := make([]string, 0, len(items))
		for _, item := range items {
			line, ok := item.(string)
			if !ok || strings.TrimSpace(line) == "" {
				return raw, nil
			}
			lines = append(lines, line)
		}
		assessment[field] = strings.Join(lines, "\n")
		changes = append(changes, field)
	}
	dirs, _ := obj["directions"].([]any)
	omitted := false
	for _, item := range dirs {
		d, _ := item.(map[string]any)
		if files, exists := d["files"]; exists && files == nil {
			delete(d, "files")
			omitted = true
		}
	}
	if omitted {
		changes = append(changes, "files")
	}
	if len(changes) == 0 {
		return raw, nil
	}
	result, err := json.Marshal(obj)
	if err != nil {
		return raw, nil
	}
	return result, changes
}
