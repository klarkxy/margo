package review

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/structured"
)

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
		directions, _, err := decodeDirectionsPlan(raw)
		if err != nil {
			obs.plannerOutput("decode")
			return raw, err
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
