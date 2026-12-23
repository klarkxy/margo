package structured

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ExtractTopLevelJSON scans s for the first balanced top-level JSON object or
// array and returns the span it occupies. It ignores braces and brackets inside
// JSON string literals so trailing model control tokens (such as
// "<|start|><|channel|>...") or trailing prose do not break an otherwise valid
// tool-call payload. ok is false when s never opens a JSON object/array or
// never balances.
func ExtractTopLevelJSON(s string) (span string, ok bool) {
	start := -1
	depth := 0
	inString := false
	escaped := false

	for i := 0; i < len(s); i++ {
		c := s[i]

		if start == -1 {
			if c == '{' || c == '[' {
				start = i
				depth = 1
			}
			continue
		}

		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}

		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return "", false
}

// NormalizeToolArgs recovers a top-level JSON value when trailing control
// tokens or prose are present, applies lightweight schema-guided coercion
// (stringified integers, stringified booleans, and single string or JSON array
// string to string arrays), and validates the result against schema.
//
// Genuinely malformed JSON or non-coercible values still fail validation.
func NormalizeToolArgs(data json.RawMessage, schema json.RawMessage) (json.RawMessage, error) {
	var value any
	recovered := false
	var recoveredRaw json.RawMessage

	if err := json.Unmarshal(data, &value); err != nil {
		span, ok := ExtractTopLevelJSON(string(data))
		if !ok {
			return nil, fmt.Errorf("arguments are not valid JSON: %v", err)
		}
		if spanErr := json.Unmarshal([]byte(span), &value); spanErr != nil {
			return nil, fmt.Errorf("arguments are not valid JSON: %v", err)
		}
		recovered = true
		recoveredRaw = json.RawMessage(span)
	}

	var s any
	if err := json.Unmarshal(schema, &s); err != nil {
		return nil, fmt.Errorf("tool schema is invalid: %v", err)
	}

	value, coerced := coerceValue(value, s)
	if err := validateValue(value, s, "$"); err != nil {
		return nil, err
	}

	if coerced {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("failed to encode normalized arguments: %v", err)
		}
		return json.RawMessage(encoded), nil
	}
	if recovered {
		return recoveredRaw, nil
	}
	return data, nil
}

func coerceValue(value any, schema any) (any, bool) {
	m, ok := schema.(map[string]any)
	if !ok {
		return value, false
	}
	typ, _ := m["type"].(string)
	switch typ {
	case "object":
		obj, ok := value.(map[string]any)
		if !ok {
			return value, false
		}
		props, ok := m["properties"].(map[string]any)
		if !ok {
			return value, false
		}
		changed := false
		for key, sub := range props {
			v, exists := obj[key]
			if !exists {
				continue
			}
			coerced, c := coerceValue(v, sub)
			if c {
				obj[key] = coerced
				changed = true
			}
		}
		return obj, changed

	case "array":
		items, hasItems := m["items"]
		if str, ok := value.(string); ok && expectsStringItems(items) {
			trimmed := strings.TrimSpace(str)
			if trimmed == "" {
				return value, false
			}
			if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
				var parsed []string
				if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
					out := make([]any, len(parsed))
					for i, item := range parsed {
						out[i] = item
					}
					return out, true
				}
			}
			return []any{str}, true
		}
		arr, ok := value.([]any)
		if !ok || !hasItems {
			return value, false
		}
		changed := false
		for i, item := range arr {
			coerced, c := coerceValue(item, items)
			if c {
				arr[i] = coerced
				changed = true
			}
		}
		return arr, changed

	case "integer":
		str, ok := value.(string)
		if !ok {
			return value, false
		}
		trimmed := strings.TrimSpace(str)
		if trimmed == "" {
			return value, false
		}
		n, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return value, false
		}
		return n, true

	case "boolean":
		str, ok := value.(string)
		if !ok {
			return value, false
		}
		trimmed := strings.TrimSpace(str)
		if strings.EqualFold(trimmed, "true") {
			return true, true
		}
		if strings.EqualFold(trimmed, "false") {
			return false, true
		}
		return value, false
	}
	return value, false
}

func expectsStringItems(items any) bool {
	m, ok := items.(map[string]any)
	if !ok {
		return false
	}
	typ, _ := m["type"].(string)
	return typ == "string"
}
