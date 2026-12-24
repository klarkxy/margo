package structured

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ExtractTopLevelJSON scans s for the first balanced, valid top-level JSON
// object or array and returns the span it occupies. It tracks nested braces
// and brackets with a stack, ignores delimiters inside JSON string literals,
// and validates each balanced candidate with json.Valid so leading non-JSON
// tokens (like "{note}" or "[}") and trailing model control tokens (like
// "<|start|><|channel|>...") do not break an otherwise valid tool-call payload.
func ExtractTopLevelJSON(s string) (span string, ok bool) {
	const maxStarts = 64
	attempts := 0

	for start := 0; start < len(s); start++ {
		var closeByte byte
		switch s[start] {
		case '{':
			closeByte = '}'
		case '[':
			closeByte = ']'
		default:
			continue
		}
		attempts++
		if attempts > maxStarts {
			return "", false
		}
		if end, matched := scanBalancedJSON(s, start, closeByte); matched {
			cand := s[start : end+1]
			if json.Valid([]byte(cand)) {
				return cand, true
			}
		}
	}
	return "", false
}

func scanBalancedJSON(s string, start int, firstClose byte) (int, bool) {
	stack := make([]byte, 1, 16)
	stack[0] = firstClose
	inString := false
	escaped := false

	for i := start + 1; i < len(s); i++ {
		c := s[i]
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
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if stack[len(stack)-1] != c {
				return 0, false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return i, true
			}
		}
	}
	return 0, false
}

func decodeJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}

// NormalizeToolArgs recovers a top-level JSON value when trailing control
// tokens or prose are present, applies lightweight schema-guided coercion
// (stringified integers, stringified booleans, and single string or JSON string
// array to string arrays), and validates the result against schema.
//
// Numbers are decoded with UseNumber so untouched >2^53 integers round-trip
// losslessly when another field triggers coercion. Genuinely malformed JSON or
// non-coercible values still fail validation.
func NormalizeToolArgs(data json.RawMessage, schema json.RawMessage) (json.RawMessage, error) {
	var value any
	recovered := false
	var recoveredRaw json.RawMessage

	if err := decodeJSON(data, &value); err != nil {
		span, ok := ExtractTopLevelJSON(string(data))
		if !ok {
			return nil, fmt.Errorf("arguments are not valid JSON: %v", err)
		}
		if spanErr := decodeJSON([]byte(span), &value); spanErr != nil {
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
				var rawElems []any
				if err := decodeJSON([]byte(trimmed), &rawElems); err == nil {
					for _, elem := range rawElems {
						if _, ok := elem.(string); !ok {
							return value, false
						}
					}
					return rawElems, true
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
